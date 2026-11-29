package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"

	"golang.org/x/sys/unix"
)

// A pod on a tab gets a real network namespace on the node, with an
// address from the cluster's own pod network. tabc runs inside it, so
// every port the guest opens listens on the pod's address and every
// connection it makes leaves from it. Nothing else in the cluster can
// tell such a pod from any other.
const (
	namespaceDir   = "/run/netns"
	netnsEtcDir    = "/etc/netns"
	podInterface   = "eth0"
	resolvTemplate = "nameserver %s\nsearch %s\noptions ndots:5\n"

	cniAdd        = "ADD"
	cniDelete     = "DEL"
	cniEnvCommand = "CNI_COMMAND"
	cniEnvID      = "CNI_CONTAINERID"
	cniEnvNetns   = "CNI_NETNS"
	cniEnvIfName  = "CNI_IFNAME"
	cniEnvPath    = "CNI_PATH"
)

// PodNetwork is the CNI configuration pods on tabs are put on: one
// plugin, the node's own, so that a pod in a tab is on the same bridge,
// the same address range, and the same routes as every other pod.
type PodNetwork struct {
	PluginDir string          // where the CNI plugin binaries are
	Config    json.RawMessage // one plugin's configuration
	DNS       string          // the cluster DNS service's address
	Domain    string          // the cluster's domain, "cluster.local"
}

// LoadNetwork reads a CNI configuration file. A list of plugins, as the
// node's own network usually is, is reduced to its first plugin: the
// one that makes the interface and gives it an address. The rest
// (portmap, bandwidth) are the ones a kubelet runs and a tab does not
// need.
func LoadNetwork(path, pluginDir, dns, domain string) (*PodNetwork, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("cni config %s: %w", path, err)
	}

	var conflist struct {
		CNIVersion string            `json:"cniVersion"`
		Name       string            `json:"name"`
		Plugins    []json.RawMessage `json:"plugins"`
	}
	if err := json.Unmarshal(raw, &conflist); err != nil {
		return nil, fmt.Errorf("cni config %s: %w", path, err)
	}

	config := raw
	if len(conflist.Plugins) > 0 {
		var plugin map[string]any
		if err := json.Unmarshal(conflist.Plugins[0], &plugin); err != nil {
			return nil, fmt.Errorf("cni config %s: %w", path, err)
		}
		// A plugin read on its own needs the list's name and version.
		if _, ok := plugin["name"]; !ok {
			plugin["name"] = conflist.Name
		}
		if _, ok := plugin["cniVersion"]; !ok {
			plugin["cniVersion"] = conflist.CNIVersion
		}
		if config, err = json.Marshal(plugin); err != nil {
			return nil, err
		}
	}

	return &PodNetwork{PluginDir: pluginDir, Config: config, DNS: dns, Domain: domain}, nil
}

// Sandbox is one pod's namespace, with the pod's address in it.
type Sandbox struct {
	Name string // the namespace's name, and the pod's id to the plugin
	IP   string // the pod's address

	network *PodNetwork
}

// Create makes the namespace for a pod in a Kubernetes namespace, gives
// it an address, and arranges for programs run inside it to resolve
// names the way a pod there would.
func (n *PodNetwork) Create(ctx context.Context, name, podNamespace string) (*Sandbox, error) {
	sandbox := &Sandbox{Name: name, network: n}
	if out, err := exec.CommandContext(ctx, "ip", "netns", "add", name).CombinedOutput(); err != nil {
		return nil, fmt.Errorf("netns %s: %v: %s", name, err, bytes.TrimSpace(out))
	}

	out, err := n.plugin(ctx, cniAdd, name)
	if err != nil {
		sandbox.Destroy(context.WithoutCancel(ctx))
		return nil, err
	}
	var result struct {
		IPs []struct {
			Address string `json:"address"`
		} `json:"ips"`
	}
	if err := json.Unmarshal(out, &result); err != nil || len(result.IPs) == 0 {
		sandbox.Destroy(context.WithoutCancel(ctx))
		return nil, fmt.Errorf("netns %s: the plugin gave no address: %s", name, bytes.TrimSpace(out))
	}
	sandbox.IP, _, _ = strings.Cut(result.IPs[0].Address, "/")

	// ip-netns(8): `ip netns exec` puts this over /etc/resolv.conf for
	// the program it runs.
	etc := filepath.Join(netnsEtcDir, name)
	if err := os.MkdirAll(etc, 0o755); err != nil {
		sandbox.Destroy(context.WithoutCancel(ctx))
		return nil, err
	}
	search := strings.Join([]string{
		podNamespace + ".svc." + n.Domain,
		"svc." + n.Domain,
		n.Domain,
	}, " ")
	resolv := fmt.Sprintf(resolvTemplate, n.DNS, search)
	if err := os.WriteFile(filepath.Join(etc, "resolv.conf"), []byte(resolv), 0o644); err != nil {
		sandbox.Destroy(context.WithoutCancel(ctx))
		return nil, err
	}
	return sandbox, nil
}

// Destroy gives the address back and removes the namespace. Every step
// is tried; the first failure is returned.
func (s *Sandbox) Destroy(ctx context.Context) error {
	_, pluginErr := s.network.plugin(ctx, cniDelete, s.Name)
	out, err := exec.CommandContext(ctx, "ip", "netns", "delete", s.Name).CombinedOutput()
	if err != nil {
		err = fmt.Errorf("netns %s: %v: %s", s.Name, err, bytes.TrimSpace(out))
	}
	return errors.Join(pluginErr, err, os.RemoveAll(filepath.Join(netnsEtcDir, s.Name)))
}

// Command runs a program inside the namespace.
func (s *Sandbox) Command(ctx context.Context, program string, args ...string) *exec.Cmd {
	return exec.CommandContext(ctx, "ip", append([]string{"netns", "exec", s.Name, program}, args...)...)
}

// Transport is an HTTP transport whose connections are made from inside
// the namespace, which is how the agent reaches tabc's page server: it
// listens on the namespace's loopback, and nothing else can get there.
func (s *Sandbox) Transport() *http.Transport {
	return &http.Transport{
		DialContext: func(ctx context.Context, _, address string) (net.Conn, error) {
			return s.dial(ctx, address)
		},
	}
}

// dial connects to an address from inside the namespace. A socket
// belongs to the namespace its thread was in when the socket was made,
// so a pinned thread moves in, connects, and moves back out. A thread
// that cannot move back is left pinned: Go would otherwise hand it, in
// the pod's namespace, to other goroutines.
func (s *Sandbox) dial(ctx context.Context, address string) (net.Conn, error) {
	type dialed struct {
		conn net.Conn
		err  error
	}
	result := make(chan dialed, 1)

	go func() {
		goruntime.LockOSThread()

		home, err := os.Open("/proc/thread-self/ns/net")
		if err != nil {
			goruntime.UnlockOSThread()
			result <- dialed{nil, err}
			return
		}
		defer home.Close()

		target, err := os.Open(filepath.Join(namespaceDir, s.Name))
		if err != nil {
			goruntime.UnlockOSThread()
			result <- dialed{nil, err}
			return
		}
		defer target.Close()

		if err := unix.Setns(int(target.Fd()), unix.CLONE_NEWNET); err != nil {
			goruntime.UnlockOSThread()
			result <- dialed{nil, fmt.Errorf("entering %s: %w", s.Name, err)}
			return
		}

		var dialer net.Dialer
		conn, dialErr := dialer.DialContext(ctx, "tcp4", address)

		if err := unix.Setns(int(home.Fd()), unix.CLONE_NEWNET); err != nil {
			if conn != nil {
				conn.Close()
			}
			result <- dialed{nil, fmt.Errorf("leaving %s: %w", s.Name, err)}
			return
		}
		goruntime.UnlockOSThread()
		result <- dialed{conn, dialErr}
	}()

	outcome := <-result
	return outcome.conn, outcome.err
}

// plugin runs the network's CNI plugin for a namespace.
func (n *PodNetwork) plugin(ctx context.Context, command, name string) ([]byte, error) {
	var kind struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(n.Config, &kind); err != nil || kind.Type == "" {
		return nil, errors.New("the pod network's configuration names no plugin")
	}

	plugin := exec.CommandContext(ctx, filepath.Join(n.PluginDir, kind.Type))
	plugin.Env = append(os.Environ(),
		cniEnvCommand+"="+command,
		cniEnvID+"="+name,
		cniEnvNetns+"="+filepath.Join(namespaceDir, name),
		cniEnvIfName+"="+podInterface,
		cniEnvPath+"="+n.PluginDir,
	)
	plugin.Stdin = bytes.NewReader(n.Config)
	var stderr bytes.Buffer
	plugin.Stderr = &stderr
	out, err := plugin.Output()
	if err != nil {
		return nil, fmt.Errorf("plugin %s %s for %s: %v: %s %s",
			kind.Type, command, name, err, bytes.TrimSpace(out), bytes.TrimSpace(stderr.Bytes()))
	}
	return out, nil
}

// Adopt is a namespace that already exists, for destroying it.
func (n *PodNetwork) Adopt(name string) *Sandbox {
	return &Sandbox{Name: name, network: n}
}

// Leftovers are the namespaces an agent that was killed left behind.
func Leftovers(prefix string) ([]string, error) {
	entries, err := os.ReadDir(namespaceDir)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var names []string
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), prefix) {
			names = append(names, entry.Name())
		}
	}
	return names, nil
}
