package main

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

const (
	// defaultMemoryMiB is what a container that asks for no memory
	// gets: the least tabc gives a guest.
	defaultMemoryMiB = 128
	// guestCPUs is what a guest gets when its pod asks for no CPU. One
	// tab runs one browser thread, so extra vCPUs mostly contend: more
	// throughput comes from more tabs, not from a bigger one.
	guestCPUs = "1"
	// publishAddress is where a container's ports listen: every address
	// of the pod's namespace, so on the pod's own address.
	publishAddress = "0.0.0.0"
	// restartBase and restartMax bound how long a container waits before
	// it is started again under restartPolicy Always.
	restartBase = 2 * time.Second
	restartMax  = 60 * time.Second
	// pageTimeout is how long tabc gets to print its page's address.
	pageTimeout = 4 * time.Minute
)

// pageAddress is the line tabc prints once its page can be opened.
var pageAddress = regexp.MustCompile(`http://127\.0\.0\.1:\d+/t/[0-9a-f]+/`)

// container is one pod's program in a tab: the tabc process, the
// address of its page, and how it ended.
type container struct {
	id   string // the pod's UID: its name to tabc and to the page
	node string

	mu      sync.Mutex
	command *exec.Cmd
	exit    int
	stopped bool
}

func newContainer(id, node string) *container {
	return &container{id: id, node: node}
}

func (c *container) stop() {
	c.mu.Lock()
	c.stopped = true
	cmd := c.command
	c.mu.Unlock()

	if cmd != nil && cmd.Process != nil {
		_ = cmd.Process.Kill()
	}
}

func (c *container) isStopped() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.stopped
}

// box is one pod's place on the node: the namespace it got, the tabc
// process running in it, and where its page is.
type box struct {
	namespace string
	sandbox   *Sandbox
	container *container
	page      string // tabc's page address, inside the sandbox
}

// stop ends a pod's container and gives its namespace back.
func (b *box) stop(ctx context.Context) {
	if b.container != nil {
		b.container.stop()
	}
	if b.sandbox != nil {
		_ = b.sandbox.Destroy(context.WithoutCancel(ctx))
	}
}

// sandboxName is the namespace name of a pod: short, and unique.
func sandboxName(uid string) string {
	id := strings.ReplaceAll(uid, "-", "")
	if len(id) > 12 {
		id = id[:12]
	}
	return "tab-" + id
}

// runPod runs a pod's container in its tab, and again for as long as
// the pod's restartPolicy asks for it.
func (a *agent) runPod(ctx context.Context, pod *corev1.Pod) {
	name := sandboxName(string(pod.UID))

	logFile, err := a.openLog(pod)
	if err != nil {
		a.log.Printf("pod %s/%s: %v", pod.Namespace, pod.Name, err)
		a.setPhase(ctx, pod, corev1.PodFailed, "TabNoLog", err.Error())
		return
	}
	defer logFile.Close()

	container := newContainer(string(pod.UID), pod.Spec.NodeName)
	b := &box{namespace: name, container: container}

	a.mu.Lock()
	if _, known := a.running[pod.UID]; known || a.shutdown {
		a.mu.Unlock()
		return
	}
	a.running[pod.UID] = b
	a.mu.Unlock()

	defer func() {
		a.forget(pod.UID)
		b.stop(ctx)
		a.notifyPage(pod.Spec.NodeName)
	}()

	if err := a.start(ctx, pod, b, logFile); err != nil {
		a.log.Printf("pod %s/%s: %v", pod.Namespace, pod.Name, err)
		a.setPhase(ctx, pod, corev1.PodFailed, "TabStartFailed", err.Error())
		return
	}
}

// start is the pod's life: pull once, a namespace for the pod, and the
// container as many times as its restartPolicy wants it.
func (a *agent) start(ctx context.Context, pod *corev1.Pod, b *box, logFile *os.File) error {
	if len(pod.Spec.Containers) != 1 {
		return fmt.Errorf("a tab runs one container, and the pod has %d", len(pod.Spec.Containers))
	}
	if len(pod.Spec.InitContainers) > 0 {
		return fmt.Errorf("a tab runs no init containers, and the pod has %d", len(pod.Spec.InitContainers))
	}
	container := pod.Spec.Containers[0]
	args, err := a.args(pod, b.namespace)
	if err != nil {
		return err
	}

	a.setPhase(ctx, pod, corev1.PodPending, "TabPulling", "fetching "+container.Image)
	if err := a.pull(ctx, container.Image); err != nil {
		return fmt.Errorf("pulling %s: %w", container.Image, err)
	}

	sandbox, err := a.network.Create(ctx, b.namespace, pod.Namespace)
	if err != nil {
		return err
	}
	b.sandbox = sandbox

	backoff := restartBase
	restarts := 0
	for {
		address, served, exited, err := a.runContainer(ctx, sandbox, b.container, args, logFile)
		if err != nil {
			if ctx.Err() != nil || b.container.isStopped() {
				return nil
			}
			a.log.Printf("pod %s/%s: %v", pod.Namespace, pod.Name, err)
			a.setPhase(ctx, pod, corev1.PodPending, "TabRetrying", err.Error())
		} else {
			b.page = address
			a.notifyPage(pod.Spec.NodeName)
			// tabc is waiting for a browser: nothing of the program is
			// running until someone opens the page and the guest boots.
			a.setPhase(ctx, pod, corev1.PodPending, "TabBoot", "waiting for a browser to open the page")
			select {
			case <-served:
				a.setRunning(ctx, pod, sandbox.IP, b.container, restarts)
			case <-exited:
				// The page can be opened much later than the pod: the
				// pod waits in TabBoot meanwhile, and is not a backend.
			case <-ctx.Done():
				return nil
			}
			backoff = restartBase
			restarts++
		}

		select {
		case <-exited:
		case <-ctx.Done():
			b.container.stop()
			return nil
		}

		// A tab is not asked to run a program that ended, unless the
		// pod's policy says to.
		switch pod.Spec.RestartPolicy {
		case corev1.RestartPolicyAlways:
		case corev1.RestartPolicyOnFailure:
			if b.container.exitCode() == 0 {
				a.setPhase(ctx, pod, corev1.PodSucceeded, "", "")
				return nil
			}
		default:
			a.setPhase(ctx, pod, corev1.PodSucceeded, "", "")
			return nil
		}

		b.page = ""
		a.notifyPage(pod.Spec.NodeName)
		a.log.Printf("pod %s/%s: exited %d, restarting in %s", pod.Namespace, pod.Name, b.container.exitCode(), backoff)
		select {
		case <-time.After(backoff):
		case <-ctx.Done():
			return nil
		}
		if backoff *= 2; backoff > restartMax {
			backoff = restartMax
		}
	}
}

// runContainer starts tabc in the pod's namespace and waits for its
// page's address.
func (a *agent) runContainer(ctx context.Context, sandbox *Sandbox, container *container, args []string, logFile *os.File) (string, <-chan struct{}, <-chan struct{}, error) {
	runCtx, cancel := context.WithCancel(ctx)
	cmd := sandbox.Command(runCtx, a.tabc, args...)
	cmd.Env = append(os.Environ(), a.tabcEnv()...)
	if a.share != "" {
		cmd.Env = append(cmd.Env, "TABC_SHARE="+a.share)
	}

	// One reader feeds the pod's log and watches for the page's address.
	reader, writer, err := os.Pipe()
	if err != nil {
		cancel()
		return "", nil, nil, err
	}
	cmd.Stdout = writer
	cmd.Stderr = writer

	if err := cmd.Start(); err != nil {
		cancel()
		writer.Close()
		reader.Close()
		return "", nil, nil, fmt.Errorf("starting tabc: %w", err)
	}
	writer.Close()

	container.mu.Lock()
	container.command = cmd
	container.mu.Unlock()

	found := make(chan string, 1)
	served := make(chan struct{}, 1)
	scanned := make(chan struct{})
	go func() {
		defer close(scanned)
		defer reader.Close()
		lines := bufio.NewScanner(reader)
		lines.Buffer(make([]byte, 0, 64<<10), 1<<20)
		pageKnown := false
		for lines.Scan() {
			line := lines.Text()
			_, _ = io.WriteString(logFile, line+"\n")
			if address := pageAddress.FindString(line); address != "" {
				select {
				case found <- address:
				default:
				}
				pageKnown = true
				continue
			}
			// Anything the guest prints after the page notice is the
			// program itself: tabc prints nothing of its own on stdout
			// while it waits, and a port with no guest behind it
			// accepts a connection and then closes it.
			if pageKnown && strings.TrimSpace(line) != "" {
				select {
				case served <- struct{}{}:
				default:
				}
			}
		}
	}()

	exited := make(chan struct{})
	go func() {
		waitErr := cmd.Wait()
		cancel()
		container.mu.Lock()
		container.exit = exitStatus(waitErr)
		container.mu.Unlock()
		close(exited)
		<-scanned
	}()

	timeout := time.After(pageTimeout)
	select {
	case address := <-found:
		return address, served, exited, nil
	case <-exited:
		return "", nil, exited, fmt.Errorf("tabc exited before the page was open (exit %d)", container.exitCode())
	case <-timeout:
		return "", nil, exited, fmt.Errorf("tabc did not print a page address in %s", pageTimeout)
	case <-ctx.Done():
		return "", nil, exited, ctx.Err()
	}
}

func (c *container) exitCode() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.exit
}

// openLog opens the file a pod's output goes to.
func (a *agent) openLog(pod *corev1.Pod) (*os.File, error) {
	path := filepath.Join(a.stateDir, "logs", pod.Namespace+"_"+pod.Name+".log")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	return os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
}

// pull fetches the image once into tabc's cache.
func (a *agent) pull(ctx context.Context, image string) error {
	cmd := exec.CommandContext(ctx, a.tabc, "pull", image)
	cmd.Env = append(os.Environ(), a.tabcEnv()...)
	out, err := cmd.CombinedOutput()
	if err != nil {
		return fmt.Errorf("%w: %s", err, lastLine(out))
	}
	return nil
}

// tabcEnv is where tabc keeps what it keeps, under the agent's state.
func (a *agent) tabcEnv() []string {
	return []string{
		"HOME=" + filepath.Join(a.stateDir, "home"),
		"XDG_CACHE_HOME=" + filepath.Join(a.stateDir, "cache"),
		"XDG_RUNTIME_DIR=" + filepath.Join(a.stateDir, "run"),
	}
}

// args turns a pod into the words after `tabc`.
func (a *agent) args(pod *corev1.Pod, name string) ([]string, error) {
	container := pod.Spec.Containers[0]
	if len(container.Command) == 0 {
		return nil, fmt.Errorf("a pod in a tab names its command: the image's entrypoint is not run")
	}

	args := []string{"run", "--link", "--name", name, "--cpus", cpus(container), "-m", memoryMiB(container) + "m"}
	for _, env := range container.Env {
		if env.ValueFrom != nil {
			continue
		}
		args = append(args, "-e", env.Name+"="+env.Value)
	}
	for _, port := range container.Ports {
		if port.Protocol != "" && port.Protocol != corev1.ProtocolTCP {
			continue
		}
		args = append(args, "-p", fmt.Sprintf("%s:%d:%d", publishAddress, port.ContainerPort, port.ContainerPort))
	}
	args = append(args, "--entrypoint", "", container.Image)
	args = append(args, container.Command...)
	return append(args, container.Args...), nil
}

// cpus is how many CPUs the guest is given: what the pod asks for, so a
// pod that asks for two gets two vCPUs, and the scheduler's accounting and
// the guest's own view of itself agree.
func cpus(container corev1.Container) string {
	for _, list := range []corev1.ResourceList{container.Resources.Limits, container.Resources.Requests} {
		if quantity, ok := list[corev1.ResourceCPU]; ok && quantity.MilliValue() > 0 {
			return strconv.FormatInt((quantity.MilliValue()+999)/1000, 10)
		}
	}
	return guestCPUs
}

// memoryMiB is the guest's memory: the pod's limit, or the default.
func memoryMiB(container corev1.Container) string {
	if limit, ok := container.Resources.Limits[corev1.ResourceMemory]; ok {
		return strconv.FormatInt(limit.Value()>>20, 10)
	}
	if request, ok := container.Resources.Requests[corev1.ResourceMemory]; ok {
		return strconv.FormatInt(request.Value()>>20, 10)
	}
	return strconv.Itoa(defaultMemoryMiB)
}

// setRunning says the pod's container is up, with the address it got.
func (a *agent) setRunning(ctx context.Context, pod *corev1.Pod, ip string, container *container, restarts int) {
	now := metav1.Now()
	a.mutateStatus(ctx, pod, func(status *corev1.PodStatus) {
		status.Phase = corev1.PodRunning
		status.Reason = ""
		status.Message = ""
		status.PodIP = ip
		status.PodIPs = []corev1.PodIP{{IP: ip}}
		status.HostIP = a.config.Address
		status.HostIPs = []corev1.HostIP{{IP: a.config.Address}}
		if status.StartTime == nil {
			status.StartTime = &now
		}
		status.ContainerStatuses = []corev1.ContainerStatus{{
			Name:         pod.Spec.Containers[0].Name,
			Image:        pod.Spec.Containers[0].Image,
			ImageID:      pod.Spec.Containers[0].Image,
			ContainerID:  "tabc://" + container.id,
			Ready:        true,
			Started:      ptr(true),
			RestartCount: int32(restarts),
			State:        corev1.ContainerState{Running: &corev1.ContainerStateRunning{StartedAt: now}},
		}}
		// The EndpointSlice a Service makes of the pods reads this: a
		// pod without it is in the slice but never ready to be sent
		// traffic.
		setCondition(status, corev1.PodReady, corev1.ConditionTrue, "TabOpen", "the container is running in the tab", now)
	})
}

// setPhase says what the pod's container is waiting for.
func (a *agent) setPhase(ctx context.Context, pod *corev1.Pod, phase corev1.PodPhase, reason, message string) {
	a.mutateStatus(ctx, pod, func(status *corev1.PodStatus) {
		status.Phase = phase
		status.Reason = reason
		status.Message = message
		if phase != corev1.PodRunning {
			setCondition(status, corev1.PodReady, corev1.ConditionFalse, reason, message, metav1.Now())
		}
	})
}

// setCondition sets a condition, keeping when it last changed.
func setCondition(status *corev1.PodStatus, kind corev1.PodConditionType, value corev1.ConditionStatus, reason, message string, now metav1.Time) {
	for i := range status.Conditions {
		if status.Conditions[i].Type != kind {
			continue
		}
		if status.Conditions[i].Status != value {
			status.Conditions[i].LastTransitionTime = now
		}
		status.Conditions[i].Status = value
		status.Conditions[i].Reason = reason
		status.Conditions[i].Message = message
		return
	}
	status.Conditions = append(status.Conditions, corev1.PodCondition{
		Type:               kind,
		Status:             value,
		Reason:             reason,
		Message:            message,
		LastTransitionTime: now,
	})
}

// mutateStatus changes the pod's status, on the pod as the API server
// has it: the scheduler and the controllers write to the same object,
// and a status built from a copy that is a moment old is a conflict.
func (a *agent) mutateStatus(ctx context.Context, pod *corev1.Pod, change func(*corev1.PodStatus)) {
	for attempt := 0; attempt < 5; attempt++ {
		latest, err := a.client.CoreV1().Pods(pod.Namespace).Get(ctx, pod.Name, metav1.GetOptions{})
		if err != nil {
			a.log.Printf("status of %s/%s: %v", pod.Namespace, pod.Name, err)
			return
		}
		change(&latest.Status)
		if _, err := a.client.CoreV1().Pods(pod.Namespace).UpdateStatus(ctx, latest, metav1.UpdateOptions{}); err == nil {
			return
		} else if !apierrors.IsConflict(err) {
			a.log.Printf("status of %s/%s: %v", pod.Namespace, pod.Name, err)
			return
		}
		select {
		case <-time.After(200 * time.Millisecond):
		case <-ctx.Done():
			return
		}
	}
	a.log.Printf("status of %s/%s: gave up after a conflict", pod.Namespace, pod.Name)
}

func ptr[T any](v T) *T { return &v }

// exitStatus reads a command's exit code.
func exitStatus(err error) int {
	if err == nil {
		return 0
	}
	if exit, ok := err.(*exec.ExitError); ok {
		return exit.ExitCode()
	}
	return -1
}

// lastLine is the last line of a command's output, for a message.
func lastLine(out []byte) string {
	lines := strings.Split(strings.TrimSpace(string(out)), "\n")
	if len(lines) == 0 {
		return ""
	}
	line := lines[len(lines)-1]
	if len(line) > 200 {
		line = line[:200]
	}
	return line
}
