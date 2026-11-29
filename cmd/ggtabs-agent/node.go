package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// What every node of an agent has in common, and what one tab offers.
const (
	labelTab   = "ggtabs.dev/tab"
	labelValue = "true"
	taintTab   = "ggtabs.dev/tab"

	guestArch   = "arm64"
	guestOS     = "linux"
	guestKernel = "7.3.4-unkernel"

	leaseDuration = 40 * time.Second
)

// nodeConfig is the story every node tells the cluster about itself.
type nodeConfig struct {
	// Version is what the node gives as its kubelet's version: the API
	// server's own, since other components read the field as a
	// Kubernetes version.
	Version string
	// Memory is what one tab offers.
	Memory resource.Quantity
	// CPU is what one tab offers.
	CPU resource.Quantity
	// Pods is how many pods one tab runs, one page each.
	Pods int
	// RuntimeVersion names the container runtime, as "tabc://1.1.0".
	RuntimeVersion string
	// Address is this machine's, where the API server reaches logs.
	Address string
	// RuntimeClass is the class whose pods run in tabs.
	RuntimeClass string
	// GuestKernel is the kernel version the guest in a tab runs.
	GuestKernel string
}

// hello is what a browser says about itself when it joins. Everything
// in it is a stranger's text and is only ever used as a label value,
// which labelValueText keeps legal.
type hello struct {
	Platform string `json:"platform"`
	Browser  string `json:"browser"`
	Model    string `json:"model"`
}

func (h hello) describe() string {
	parts := []string{}
	for _, part := range []string{h.Browser, h.Platform} {
		if part = strings.TrimSpace(part); part != "" {
			parts = append(parts, part)
		}
	}
	if len(parts) == 0 {
		return "browser"
	}
	return strings.Join(parts, " on ")
}

// labelValueText makes a stranger's text a legal label value: at most 63
// characters of [A-Za-z0-9._-], with a character at each end.
func labelValueText(text string) string {
	var kept []rune
	for _, r := range strings.ToLower(text) {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9', r == '.', r == '-', r == '_':
			kept = append(kept, r)
		default:
			kept = append(kept, '-')
		}
	}
	value := strings.Trim(string(kept), ".-_")
	if len(value) > 63 {
		value = strings.Trim(value[:63], ".-_")
	}
	return value
}

// node returns the Node a tab becomes: named, labelled with what the
// browser said, and tainted so that only pods asking for a tab land on
// it. Capacity is one pod because one tab runs one container.
func (a *agent) node(name string, h hello, now metav1.Time) *corev1.Node {
	resources := corev1.ResourceList{
		corev1.ResourceCPU:    a.config.CPU,
		corev1.ResourceMemory: a.config.Memory,
		corev1.ResourcePods:   *resource.NewQuantity(int64(a.config.Pods), resource.DecimalSI),
	}

	condition := func(kind corev1.NodeConditionType, status corev1.ConditionStatus, reason, message string) corev1.NodeCondition {
		return corev1.NodeCondition{
			Type:               kind,
			Status:             status,
			Reason:             reason,
			Message:            message,
			LastHeartbeatTime:  now,
			LastTransitionTime: now,
		}
	}

	labels := map[string]string{
		corev1.LabelHostname:   name,
		corev1.LabelOSStable:   guestOS,
		corev1.LabelArchStable: guestArch,
		labelTab:               labelValue,
	}
	if value := labelValueText(h.Platform); value != "" {
		labels["ggtabs.dev/platform"] = value
	}
	if value := labelValueText(h.Browser); value != "" {
		labels["ggtabs.dev/browser"] = value
	}
	if value := labelValueText(h.Model); value != "" {
		labels["ggtabs.dev/model"] = value
	}

	return &corev1.Node{
		ObjectMeta: metav1.ObjectMeta{Name: name, Labels: labels},
		Spec: corev1.NodeSpec{
			Taints: []corev1.Taint{{
				Key:    taintTab,
				Value:  labelValue,
				Effect: corev1.TaintEffectNoSchedule,
			}},
		},
		Status: corev1.NodeStatus{
			Capacity:    resources,
			Allocatable: resources,
			Conditions: []corev1.NodeCondition{
				condition(corev1.NodeReady, corev1.ConditionTrue, "TabOpen", "the tab is open and answering"),
				condition(corev1.NodeMemoryPressure, corev1.ConditionFalse, "TabHasNoPressure", "a tab reports no pressure"),
				condition(corev1.NodeDiskPressure, corev1.ConditionFalse, "TabHasNoPressure", "a tab reports no pressure"),
				condition(corev1.NodePIDPressure, corev1.ConditionFalse, "TabHasNoPressure", "a tab reports no pressure"),
			},
			Addresses: []corev1.NodeAddress{
				{Type: corev1.NodeInternalIP, Address: a.config.Address},
				{Type: corev1.NodeHostName, Address: name},
			},
			NodeInfo: corev1.NodeSystemInfo{
				Architecture:            guestArch,
				OperatingSystem:         guestOS,
				OSImage:                 h.describe(),
				KernelVersion:           a.config.GuestKernel,
				ContainerRuntimeVersion: a.config.RuntimeVersion,
				KubeletVersion:          a.config.Version,
				KubeProxyVersion:        a.config.Version,
			},
		},
	}
}

// registerNode makes the tab a node of the cluster and starts its lease.
func (a *agent) registerNode(ctx context.Context, name string, h hello) error {
	node := a.node(name, h, metav1.Now())
	created, err := a.client.CoreV1().Nodes().Create(ctx, node, metav1.CreateOptions{})
	switch {
	case err == nil:
		node = created
	case errors.IsAlreadyExists(err):
		// A name that is already a node is a tab that came back, or a
		// leftover of an agent that was killed: take it over.
		existing, getErr := a.client.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
		if getErr != nil {
			return getErr
		}
		existing.Labels = node.Labels
		existing.Spec.Taints = node.Spec.Taints
		if _, err = a.client.CoreV1().Nodes().Update(ctx, existing, metav1.UpdateOptions{}); err != nil {
			return err
		}
		node = existing
	default:
		return err
	}

	// The status is a subresource, so it is written on its own - on the
	// node as the API server has it, since the node controller writes to
	// it as well.
	for attempt := 0; ; attempt++ {
		err := a.writeNodeStatus(ctx, name)
		if err == nil || !errors.IsConflict(err) || attempt == 5 {
			if err != nil {
				return err
			}
			break
		}
	}
	return a.renewLease(ctx, name)
}

// renewLease says the tab is still here: the lease in kube-node-lease
// and the node's own heartbeat, which are the two places the node
// controller looks before it decides a node has gone.
func (a *agent) renewLease(ctx context.Context, name string) error {
	if err := a.heartbeat(ctx, name); err != nil {
		return err
	}
	now := metav1.MicroTime{Time: time.Now()}
	duration := int32(leaseDuration.Seconds())
	lease := &coordinationv1.Lease{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: a.leaseNamespace},
		Spec: coordinationv1.LeaseSpec{
			HolderIdentity:       &name,
			LeaseDurationSeconds: &duration,
			RenewTime:            &now,
		},
	}

	existing, err := a.client.CoordinationV1().Leases(a.leaseNamespace).Get(ctx, name, metav1.GetOptions{})
	switch {
	case errors.IsNotFound(err):
		_, err = a.client.CoordinationV1().Leases(a.leaseNamespace).Create(ctx, lease, metav1.CreateOptions{})
		if errors.IsAlreadyExists(err) {
			// Renewed by an earlier agent, or by this one a moment ago.
			return a.renewLease(ctx, name)
		}
		return err
	case err != nil:
		return err
	}
	existing.Spec = lease.Spec
	if _, err = a.client.CoordinationV1().Leases(a.leaseNamespace).Update(ctx, existing, metav1.UpdateOptions{}); err != nil {
		if errors.IsConflict(err) {
			return a.renewLease(ctx, name)
		}
		return err
	}
	return nil
}

// writeNodeStatus replaces a node's status with what this agent knows:
// the tab's capacity, and that it is ready.
func (a *agent) writeNodeStatus(ctx context.Context, name string) error {
	latest, err := a.client.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	current := a.node(name, hello{Model: latest.Labels["ggtabs.dev/model"]}, metav1.Now())
	latest.Status = current.Status
	_, err = a.client.CoreV1().Nodes().UpdateStatus(ctx, latest, metav1.UpdateOptions{})
	return err
}

// forgetNodes removes the nodes this machine advertised before it
// restarted: the tabs behind them were closed with the old agent, and a
// node nobody can join is only a place pods cannot run.
func (a *agent) forgetNodes(ctx context.Context) {
	nodes, err := a.client.CoreV1().Nodes().List(ctx, metav1.ListOptions{
		LabelSelector: "ggtabs.dev/tab=true",
	})
	if err != nil {
		a.log.Printf("listing tab nodes: %v", err)
		return
	}
	for _, node := range nodes.Items {
		if !advertisedBy(node, a.config.Address) {
			continue
		}
		if err := a.client.CoreV1().Nodes().Delete(ctx, node.Name, metav1.DeleteOptions{}); err != nil {
			a.log.Printf("forgetting the node %s: %v", node.Name, err)
			continue
		}
		a.client.CoordinationV1().Leases(a.leaseNamespace).Delete(ctx, node.Name, metav1.DeleteOptions{})
		a.log.Printf("forgot the node %s of an earlier agent", node.Name)
	}
}

// advertisedBy says whether a node's address is this machine's.
func advertisedBy(node corev1.Node, address string) bool {
	for _, found := range node.Status.Addresses {
		if found.Address == address {
			return true
		}
	}
	return false
}

// heartbeat says the node is still ready: a kubelet has to keep the
// node's own condition fresh, or the node controller marks it not ready
// after forty seconds and takes its pods with it.
func (a *agent) heartbeat(ctx context.Context, name string) error {
	for attempt := 0; ; attempt++ {
		err := a.beat(ctx, name)
		if err == nil || !errors.IsConflict(err) || attempt == 5 {
			return err
		}
	}
}

func (a *agent) beat(ctx context.Context, name string) error {
	node, err := a.client.CoreV1().Nodes().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	now := metav1.Now()
	condition := &corev1.NodeCondition{
		Type:              corev1.NodeReady,
		Status:            corev1.ConditionTrue,
		Reason:            "TabOpen",
		Message:           "the tab is open and answering",
		LastHeartbeatTime: now,
	}
	replaced := false
	for i := range node.Status.Conditions {
		if node.Status.Conditions[i].Type != corev1.NodeReady {
			continue
		}
		condition.LastTransitionTime = node.Status.Conditions[i].LastTransitionTime
		if node.Status.Conditions[i].Status != corev1.ConditionTrue {
			condition.LastTransitionTime = now
		}
		node.Status.Conditions[i] = *condition
		replaced = true
		break
	}
	if !replaced {
		condition.LastTransitionTime = now
		node.Status.Conditions = append(node.Status.Conditions, *condition)
	}
	_, err = a.client.CoreV1().Nodes().UpdateStatus(ctx, node, metav1.UpdateOptions{})
	return err
}

// removeNode takes the node out of the cluster before its pods, so that
// nothing the pods' controllers make can be bound to a tab that is
// leaving: the replacements then land on another tab.
func (a *agent) removeNode(ctx context.Context, name string) error {
	err := a.client.CoreV1().Nodes().Delete(ctx, name, metav1.DeleteOptions{})
	if err != nil && !errors.IsNotFound(err) {
		return err
	}

	pods, err := a.client.CoreV1().Pods("").List(ctx, metav1.ListOptions{FieldSelector: "spec.nodeName=" + name})
	if err != nil {
		return err
	}
	for _, pod := range pods.Items {
		grace := int64(0)
		if pod.DeletionGracePeriodSeconds != nil {
			grace = *pod.DeletionGracePeriodSeconds
		}
		deleteErr := a.client.CoreV1().Pods(pod.Namespace).Delete(ctx, pod.Name, metav1.DeleteOptions{GracePeriodSeconds: &grace})
		if deleteErr != nil && !errors.IsNotFound(deleteErr) {
			return deleteErr
		}
	}
	return a.client.CoordinationV1().Leases(a.leaseNamespace).Delete(ctx, name, metav1.DeleteOptions{})
}

// nodeName is the name a tab gets: the device where the browser gives
// one, and a number that keeps two of them apart.
func nodeName(h hello, suffix string) string {
	base := labelValueText(h.Model)
	if len(base) < 3 {
		base = "tab"
	}
	if len(base) > 50 {
		base = base[:50]
	}
	return fmt.Sprintf("%s-%s", base, suffix)
}
