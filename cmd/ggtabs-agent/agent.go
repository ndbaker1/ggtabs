package main

import (
	"context"
	"log"
	"sync"

	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
)

// agent is the kubelet of every tab at once: the nodes, the pages that
// make them, and the containers running in them.
type agent struct {
	client         kubernetes.Interface
	namespace      string // the namespace the agent runs in
	leaseNamespace string // where a node's lease lives: kube-node-lease
	config         nodeConfig
	network        *PodNetwork
	tabc           string // the tabc command
	share          string // TABC_SHARE, when tabc has no embedded assets
	stateDir       string // pods' logs and volumes
	log            *log.Logger

	mu       sync.Mutex
	pages    map[string]*page   // node name -> the node's page
	running  map[types.UID]*box // pod UID -> its container
	shutdown bool
}

// boxOf is the container a pod's page belongs to.
func (a *agent) boxOf(uid string) *box {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.running[types.UID(uid)]
}

// forget takes a pod's container out of the agent's book.
func (a *agent) forget(uid types.UID) *box {
	a.mu.Lock()
	defer a.mu.Unlock()
	b := a.running[uid]
	delete(a.running, uid)
	return b
}

// runningPods is what a node's page should show: the containers that
// have a page to show.
func (a *agent) runningPods(node string) []containerView {
	a.mu.Lock()
	defer a.mu.Unlock()

	views := []containerView{}
	for uid, b := range a.running {
		if b.page == "" || b.container == nil || b.container.node != node {
			continue
		}
		views = append(views, containerView{ID: string(uid), URL: "/c/" + string(uid) + "/"})
	}
	return views
}

// containerView is one container as the node's page sees it.
type containerView struct {
	ID  string `json:"id"`
	URL string `json:"url"`
}

// isTabPod says whether a pod is one this agent runs: a pod of the tab
// RuntimeClass, bound to a node that is a tab.
func (a *agent) isTabPod(pod *corev1.Pod) bool {
	if pod.Spec.RuntimeClassName == nil || *pod.Spec.RuntimeClassName != a.config.RuntimeClass {
		return false
	}
	return a.hasNode(pod.Spec.NodeName)
}

// hasNode says whether an agent's page is behind a node name.
func (a *agent) hasNode(name string) bool {
	if name == "" {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	_, ok := a.pages[name]
	return ok
}

// nodeFor returns the page of a node.
func (a *agent) nodeFor(name string) *page {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.pages[name]
}

// stopAll stops every container the agent runs: an agent that is going
// leaves no tabc process behind.
func (a *agent) stopAll(ctx context.Context) {
	a.mu.Lock()
	a.shutdown = true
	pages := make([]*page, 0, len(a.pages))
	for _, p := range a.pages {
		pages = append(pages, p)
	}
	boxes := make([]*box, 0, len(a.running))
	for _, b := range a.running {
		boxes = append(boxes, b)
	}
	a.running = map[types.UID]*box{}
	a.pages = map[string]*page{}
	a.mu.Unlock()

	for _, p := range pages {
		p.close()
	}
	for _, b := range boxes {
		b.stop(ctx)
	}
}
