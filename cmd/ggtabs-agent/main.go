// Command ggtabs-agent is the kubelet of a cluster whose nodes are
// browser tabs. It serves the page a browser opens to become a node,
// registers that node, and runs each pod bound to it with tabc inside a
// network namespace on this machine, so that the pod has an address of
// its own on the cluster's pod network.
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/rest"
	"k8s.io/client-go/tools/cache"
	"k8s.io/client-go/tools/clientcmd"
)

// sandboxPrefix is what the agent's network namespaces are named with,
// so that an agent that was killed can be told what it left behind.
const sandboxPrefix = "tab-"

func main() {
	if err := run(); err != nil {
		fmt.Fprintf(os.Stderr, "ggtabs-agent: %v\n", err)
		os.Exit(1)
	}
}

func run() error {
	var (
		listen         = flag.String("listen", ":8090", "where the node's page listens")
		kubeconfig     = flag.String("kubeconfig", "", "a kubeconfig, instead of the pod's service account")
		namespace      = flag.String("namespace", "", "the namespace the agent runs in (default: its own)")
		leaseNamespace = flag.String("lease-namespace", "kube-node-lease", "where a node's lease is kept: the node controller reads it there")
		address        = flag.String("address", "", "the address the API server reaches this agent on (default: this machine's)")
		tabc           = flag.String("tabc", "tabc", "the tabc command")
		share          = flag.String("share", "", "tabc's share directory, when tabc has no embedded assets")
		stateDir       = flag.String("state", "/var/lib/ggtabs-agent", "where pods' logs and tabc's caches are kept")
		networkConfig  = flag.String("cni-config", "/etc/cni/net.d/10-kindnet.conflist", "the node's CNI configuration: pods in tabs go on the node's own pod network")
		pluginDir      = flag.String("cni-plugins", "/opt/cni/bin", "where the CNI plugins are")
		clusterDNS     = flag.String("cluster-dns", "10.96.0.10", "the cluster DNS service's address")
		clusterDomain  = flag.String("cluster-domain", "cluster.local", "the cluster's domain")
		nodeMemory     = flag.String("node-memory", "256Mi", "the memory one tab offers the scheduler")
		nodeCPU        = flag.String("node-cpu", "1", "the CPU one tab offers the scheduler")
		nodePods       = flag.Int("node-pods", 1, "how many pods one tab runs: each is its own page in the tab")
		guestKernel    = flag.String("guest-kernel", "7.3.4-unkernel", "the kernel version a node reports: the guest's")
		runtimeClass   = flag.String("runtime-class", "tab", "the RuntimeClass whose pods run in tabs")
		tabcVersion    = flag.String("tabc-version", "1.1.0", "the tabc version a node reports as its runtime")
		showVersion    = flag.Bool("version", false, "print the guest kernel this agent runs and exit")
	)
	flag.Parse()
	if *showVersion {
		fmt.Println(*guestKernel)
		return nil
	}
	logger := log.New(os.Stderr, "", log.LstdFlags)

	config, err := kubeConfig(*kubeconfig)
	if err != nil {
		return err
	}
	client, err := kubernetes.NewForConfig(config)
	if err != nil {
		return err
	}

	serverVersion, err := client.Discovery().ServerVersion()
	if err != nil {
		return fmt.Errorf("the API server: %w", err)
	}
	if *namespace == "" {
		*namespace, err = podNamespace()
		if err != nil {
			return err
		}
	}
	if *address == "" {
		*address, err = ownAddress()
		if err != nil {
			return fmt.Errorf("--address: %w", err)
		}
	}
	memory, err := resource.ParseQuantity(*nodeMemory)
	if err != nil {
		return fmt.Errorf("--node-memory: %w", err)
	}
	cpu, err := resource.ParseQuantity(*nodeCPU)
	if err != nil {
		return fmt.Errorf("--node-cpu: %w", err)
	}
	network, err := LoadNetwork(*networkConfig, *pluginDir, *clusterDNS, *clusterDomain)
	if err != nil {
		return err
	}
	for _, dir := range []string{"logs", "home", "cache", "run"} {
		if err := os.MkdirAll(*stateDir+"/"+dir, 0o755); err != nil {
			return err
		}
	}

	a := &agent{
		client:         client,
		namespace:      *namespace,
		leaseNamespace: *leaseNamespace,
		network:        network,
		tabc:           *tabc,
		share:          *share,
		stateDir:       *stateDir,
		log:            logger,
		pages:          map[string]*page{},
		running:        map[types.UID]*box{},
		config: nodeConfig{
			Version:        serverVersion.GitVersion,
			Memory:         memory,
			CPU:            cpu,
			Pods:           *nodePods,
			RuntimeVersion: "tabc://" + *tabcVersion,
			Address:        *address,
			RuntimeClass:   *runtimeClass,
			GuestKernel:    *guestKernel,
		},
	}
	logger.Printf("ggtabs-agent: API server %s, reachable at %s, node memory %s",
		serverVersion.GitVersion, *address, memory.String())

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	// What an agent that was killed left behind is given back.
	if leftovers, err := Leftovers(sandboxPrefix); err == nil {
		for _, name := range leftovers {
			if err := network.Adopt(name).Destroy(ctx); err == nil {
				logger.Printf("removed the namespace %s of an earlier agent", name)
			}
		}
	}

	// Nodes of an earlier agent are given back too: their pages are gone,
	// so nothing can run on them again.
	a.forgetNodes(ctx)

	if err := a.watch(ctx); err != nil {
		return err
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", a.index)
	mux.HandleFunc("/join", a.join)
	mux.HandleFunc("/c/", a.container)
	mux.HandleFunc("/logs", a.logs)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	server := &http.Server{Addr: *listen, Handler: mux}

	serving := make(chan error, 1)
	go func() { serving <- server.ListenAndServe() }()
	logger.Printf("the node's page is on %s", *listen)

	select {
	case err := <-serving:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
	}

	// The nodes go first, so that nothing is scheduled onto a tab that
	// is leaving; then the containers, and their namespaces.
	names := a.nodeNames()
	shutdown, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	server.Shutdown(shutdown)
	a.stopAll(shutdown)
	for _, name := range names {
		if err := a.removeNode(shutdown, name); err != nil {
			logger.Printf("removing node %s: %v", name, err)
		}
	}
	return nil
}

// watch starts the agent on the pods of the tabs it runs: one is
// started when it is scheduled, and stopped when it is deleted.
func (a *agent) watch(ctx context.Context) error {
	factory := informers.NewSharedInformerFactory(a.client, 0)
	pods := factory.Core().V1().Pods().Informer()

	_, err := pods.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(object any) { a.podChanged(ctx, object) },
		UpdateFunc: func(_, object any) { a.podChanged(ctx, object) },
		DeleteFunc: func(object any) {
			pod, ok := object.(*corev1.Pod)
			if !ok {
				if tombstone, isTombstone := object.(cache.DeletedFinalStateUnknown); isTombstone {
					pod, ok = tombstone.Obj.(*corev1.Pod)
				}
				if !ok || pod == nil {
					return
				}
			}
			a.stopPod(pod.UID)
		},
	})
	if err != nil {
		return err
	}

	factory.Start(ctx.Done())
	if !cache.WaitForCacheSync(ctx.Done(), pods.HasSynced) {
		return errors.New("the pods' watch did not start")
	}
	return nil
}

// podChanged takes a pod that came or changed: it is started once it is
// bound to one of the agent's nodes, and stopped when it is going.
func (a *agent) podChanged(ctx context.Context, object any) {
	pod, ok := object.(*corev1.Pod)
	if !ok || !a.hasNode(pod.Spec.NodeName) {
		return
	}
	// A tab runs one container of its own kind. Anything else that lands
	// on the node - a system DaemonSet's pod - has no kubelet to run it
	// and would hold the tab's one place forever, so it is taken away.
	if !a.isTabPod(pod) {
		go a.evict(pod)
		return
	}
	if pod.DeletionTimestamp != nil {
		a.stopPod(pod.UID)
		return
	}
	if pod.Status.Phase == corev1.PodSucceeded || pod.Status.Phase == corev1.PodFailed {
		return
	}
	go a.runPod(ctx, pod.DeepCopy())
}

// evict removes a pod that landed on a tab and cannot be run there.
func (a *agent) evict(pod *corev1.Pod) {
	if pod.DeletionTimestamp != nil {
		return
	}
	a.log.Printf("evicting %s/%s from %s: a tab runs only pods of the tab runtime class",
		pod.Namespace, pod.Name, pod.Spec.NodeName)
	grace := int64(0)
	err := a.client.CoreV1().Pods(pod.Namespace).Delete(context.Background(), pod.Name,
		metav1.DeleteOptions{GracePeriodSeconds: &grace})
	if err != nil && !apierrors.IsNotFound(err) {
		a.log.Printf("evicting %s/%s: %v", pod.Namespace, pod.Name, err)
	}
}

// stopPod stops the container of a pod that is going.
func (a *agent) stopPod(uid types.UID) {
	if b := a.forget(uid); b != nil {
		b.stop(context.Background())
		a.notifyPage(b.container.node)
	}
}

// nodeNames is the nodes this agent made, before they are forgotten.
func (a *agent) nodeNames() []string {
	a.mu.Lock()
	defer a.mu.Unlock()
	names := make([]string, 0, len(a.pages))
	for name := range a.pages {
		names = append(names, name)
	}
	return names
}

// kubeConfig is the cluster's, from a file or from the pod's service
// account.
func kubeConfig(path string) (*rest.Config, error) {
	if path != "" {
		return clientcmd.BuildConfigFromFlags("", path)
	}
	return rest.InClusterConfig()
}

// podNamespace is the namespace the agent runs in, from its service
// account.
func podNamespace() (string, error) {
	raw, err := os.ReadFile("/var/run/secrets/kubernetes.io/serviceaccount/namespace")
	if err != nil {
		return metav1.NamespaceDefault, nil
	}
	return strings.TrimSpace(string(raw)), nil
}

// ownAddress is the address the API server reaches this machine on.
func ownAddress() (string, error) {
	if fromEnv := os.Getenv("NODE_IP"); fromEnv != "" {
		return fromEnv, nil
	}
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		return "", err
	}
	for _, address := range addresses {
		ip, _, err := net.ParseCIDR(address.String())
		if err != nil || ip.IsLoopback() || ip.To4() == nil {
			continue
		}
		return ip.String(), nil
	}
	return "", errors.New("no address to be reachable at")
}
