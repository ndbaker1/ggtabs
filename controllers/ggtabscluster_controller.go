package controllers

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/intstr"
	"k8s.io/client-go/kubernetes"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/log"

	ggtabsv1alpha1 "github.com/example/ggtabs/api/v1alpha1"
)

// GgtabsClusterReconciler reconciles a GgtabsCluster object
type GgtabsClusterReconciler struct {
	client.Client
	Clientset     kubernetes.Interface // only to read cloudflared's logs
	Scheme        *runtime.Scheme
	Log           logr.Logger
	TabcNodeImage string // Injected via env var or flag
}

//+kubebuilder:rbac:groups=ggtabs.example.com,resources=ggtabsclusters,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=ggtabs.example.com,resources=ggtabsclusters/status,verbs=get;update;patch
//+kubebuilder:rbac:groups=ggtabs.example.com,resources=ggtabsclusters/finalizers,verbs=update
//+kubebuilder:rbac:groups=apps,resources=deployments,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=core,resources=services,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=core,resources=configmaps,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=core,resources=secrets,verbs=get;list;watch;create;update;patch;delete
//+kubebuilder:rbac:groups=core,resources=leases,verbs=get;list;watch;create;update;patch
//+kubebuilder:rbac:groups=core,resources=events,verbs=create;patch
//+kubebuilder:rbac:groups="",resources=pods,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=pods/log,verbs=get
//+kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;watch;create;update;patch

func (r *GgtabsClusterReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	logger := log.FromContext(ctx).WithValues("ggtabscluster", req.NamespacedName)

	var cluster ggtabsv1alpha1.GgtabsCluster
	if err := r.Get(ctx, req.NamespacedName, &cluster); err != nil {
		if errors.IsNotFound(err) {
			return ctrl.Result{}, nil
		}
		logger.Error(err, "Failed to get GgtabsCluster")
		return ctrl.Result{}, err
	}

	// Set defaults
	r.setDefaults(&cluster)

	// Reconcile tabc node
	tabcNodeSvcName, rpcEndpoint, err := r.reconcileTabcNode(ctx, &cluster, logger)
	if err != nil {
		logger.Error(err, "Failed to reconcile tabc node")
		return ctrl.Result{}, err
	}

	// Reconcile Inference Gateway
	inferenceGatewaySvcName, err := r.reconcileInferenceGateway(ctx, &cluster, rpcEndpoint, logger)
	if err != nil {
		logger.Error(err, "Failed to reconcile Inference Gateway")
		return ctrl.Result{}, err
	}

	// Reconcile Cloudflare tunnel
	tunnelSvcName, tunnelURL, err := r.reconcileTunnel(ctx, &cluster, tabcNodeSvcName, logger)
	if err != nil {
		logger.Error(err, "Failed to reconcile tunnel")
		return ctrl.Result{}, err
	}

	// Update status. A merge patch, not an Update: the quick-tunnel hostname is
	// discovered out of band, and writing back a whole status object built from
	// a stale cache read would erase it.
	base := cluster.DeepCopy()
	cluster.Status.InferenceGatewayServiceName = inferenceGatewaySvcName
	cluster.Status.TabcNodeServiceName = tabcNodeSvcName
	cluster.Status.TunnelServiceName = tunnelSvcName
	cluster.Status.ObservedGeneration = cluster.Generation
	if tunnelURL != "" {
		cluster.Status.TunnelURL = tunnelURL
	}

	if err := r.Status().Patch(ctx, &cluster, client.MergeFrom(base)); err != nil {
		logger.Error(err, "Failed to update status")
		return ctrl.Result{}, err
	}

	// A quick tunnel prints its hostname to cloudflared's log once connected;
	// poll until it appears, then occasionally, since a new pod gets a new one.
	if cluster.Spec.Tunnel.Enabled && cluster.Spec.Tunnel.QuickTunnel {
		if cluster.Status.TunnelURL == "" {
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
		return ctrl.Result{RequeueAfter: 30 * time.Minute}, nil
	}

	return ctrl.Result{}, nil
}

func (r *GgtabsClusterReconciler) setDefaults(cluster *ggtabsv1alpha1.GgtabsCluster) {
	node := &cluster.Spec.TabcNode
	if node.Image == "" {
		node.Image = "evilfreelancer/llama.cpp-rpc:b12631"
	}
	if node.Replicas == 0 {
		node.Replicas = 1
	}
	if node.RPCPort == 0 {
		node.RPCPort = 50052
	}
	if node.ProxyPort == 0 {
		node.ProxyPort = 8080
	}
	if node.Memory == 0 {
		node.Memory = 2048
	}
	if node.Threads == 0 {
		node.Threads = 16
	}
	if node.GPULayers == 0 {
		node.GPULayers = 99
	}

	gw := &cluster.Spec.InferenceGateway
	if gw.Image == "" {
		gw.Image = "evilfreelancer/llama.cpp-rpc:b12631"
	}
	if gw.Replicas == 0 {
		gw.Replicas = 1
	}
	if gw.Port == 0 {
		gw.Port = 8080
	}

	// Model defaults: downloaded by a sidecar into an emptyDir shared with the gateway
	if gw.Model.Repo == "" {
		gw.Model.Repo = "unsloth/Qwen3-0.6B-GGUF"
	}
	if gw.Model.File == "" {
		gw.Model.File = "Qwen3-0.6B-Q4_K_M.gguf"
	}

	if cluster.Spec.Tunnel.Image == "" {
		cluster.Spec.Tunnel.Image = "cloudflare/cloudflared:latest"
	}
}

func (r *GgtabsClusterReconciler) reconcileTabcNode(ctx context.Context, cluster *ggtabsv1alpha1.GgtabsCluster, logger logr.Logger) (string, string, error) {
	node := &cluster.Spec.TabcNode
	svcName := fmt.Sprintf("%s-tabc-node", cluster.Name)
	deployName := fmt.Sprintf("%s-tabc-node", cluster.Name)

	// Create Service for tabc node (HTTP + WebSocket proxy)
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      svcName,
			Namespace: cluster.Namespace,
			Labels:    r.labels(cluster, "tabc-node"),
		},
	}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, svc, func() error {
		svc.Spec.Selector = r.labels(cluster, "tabc-node")
		svc.Spec.Ports = []corev1.ServicePort{
			{Name: "http", Port: int32(node.ProxyPort), TargetPort: intstr.FromInt(node.ProxyPort)},
			{Name: "rpc", Port: int32(node.RPCPort), TargetPort: intstr.FromInt(node.RPCPort)},
		}
		return controllerutil.SetControllerReference(cluster, svc, r.Scheme)
	})
	if err != nil {
		return "", "", fmt.Errorf("failed to reconcile tabc node service: %w", err)
	}

	// Create Deployment
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      deployName,
			Namespace: cluster.Namespace,
			Labels:    r.labels(cluster, "tabc-node"),
		},
	}
	_, err = controllerutil.CreateOrUpdate(ctx, r.Client, deploy, func() error {
		deploy.Spec.Replicas = &node.Replicas
		deploy.Spec.Selector = &metav1.LabelSelector{MatchLabels: r.labels(cluster, "tabc-node")}
		deploy.Spec.Template.ObjectMeta.Labels = r.labels(cluster, "tabc-node")
		deploy.Spec.Template.Spec = r.tabcNodePodSpec(cluster, node)
		return controllerutil.SetControllerReference(cluster, deploy, r.Scheme)
	})
	if err != nil {
		return "", "", fmt.Errorf("failed to reconcile tabc node deployment: %w", err)
	}

	// RPC endpoint for Inference Gateway: use service DNS + port
	rpcEndpoint := fmt.Sprintf("%s.%s.svc.cluster.local:%d", svcName, cluster.Namespace, node.RPCPort)

	logger.Info("Reconciled tabc node", "service", svcName, "deployment", deployName, "rpcEndpoint", rpcEndpoint)
	return svcName, rpcEndpoint, nil
}

const (
	tabcStateRoot = "/var/lib/tabc-node"
	tabcRunDir    = tabcStateRoot + "/run"
	tabcStateDir  = tabcRunDir + "/tabc"
)

func (r *GgtabsClusterReconciler) tabcNodePodSpec(cluster *ggtabsv1alpha1.GgtabsCluster, node *ggtabsv1alpha1.TabcNodeSpec) corev1.PodSpec {
	tabcNodeImage := r.TabcNodeImage
	if tabcNodeImage == "" {
		// Single-artifact setup: fall back to the controller's own image.
		tabcNodeImage = os.Getenv("POD_IMAGE")
	}

	env := []corev1.EnvVar{
		{Name: "IMAGE", Value: node.Image},
		{Name: "MEMORY", Value: strconv.Itoa(node.Memory)},
		{Name: "CPUS", Value: strconv.Itoa(node.Threads)},
		{Name: "RPC_PORT", Value: strconv.Itoa(node.RPCPort)},
		{Name: "CONTAINER_ID", Value: fmt.Sprintf("%s-tabc-node", cluster.Name)},
		// tabc keeps container state under $XDG_RUNTIME_DIR/tabc; the front
		// door reads the page address from there, so it is a shared volume.
		{Name: "XDG_RUNTIME_DIR", Value: tabcRunDir},
	}
	env = append(env, node.Env...)

	tabcNode := corev1.Container{
		Name:  "tabc-node",
		Image: tabcNodeImage,
		Env:   env,
		Ports: []corev1.ContainerPort{
			{ContainerPort: int32(node.RPCPort), Name: "rpc"},
		},
		Resources: node.Resources,
		VolumeMounts: []corev1.VolumeMount{
			{Name: "tabc-state", MountPath: tabcRunDir},
		},
	}

	// One HTTP origin for the pod: tabc's page on loopback, the Inference
	// Gateway (and so its Web UI) for everything else.
	frontDoor := corev1.Container{
		Name:    "frontdoor",
		Image:   tabcNodeImage,
		Command: []string{"/frontdoor"},
		Args: []string{
			"--listen", fmt.Sprintf(":%d", node.ProxyPort),
			"--gateway", fmt.Sprintf("http://%s-%s:%d", cluster.Name, "inference-gateway", cluster.Spec.InferenceGateway.Port),
			"--state-dir", tabcStateDir,
		},
		Ports: []corev1.ContainerPort{
			{ContainerPort: int32(node.ProxyPort), Name: "http"},
		},
		Resources: node.Resources,
		VolumeMounts: []corev1.VolumeMount{
			{Name: "tabc-state", MountPath: tabcRunDir, ReadOnly: true},
		},
	}

	return corev1.PodSpec{
		Containers: []corev1.Container{tabcNode, frontDoor},
		Volumes: []corev1.Volume{
			{Name: "tabc-state", VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}}},
		},
	}
}

func (r *GgtabsClusterReconciler) reconcileInferenceGateway(ctx context.Context, cluster *ggtabsv1alpha1.GgtabsCluster, rpcEndpoint string, logger logr.Logger) (string, error) {
	gw := &cluster.Spec.InferenceGateway
	svcName := fmt.Sprintf("%s-inference-gateway", cluster.Name)
	deployName := fmt.Sprintf("%s-inference-gateway", cluster.Name)

	// Create Service
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      svcName,
			Namespace: cluster.Namespace,
			Labels:    r.labels(cluster, "inference-gateway"),
		},
	}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, svc, func() error {
		svc.Spec.Selector = r.labels(cluster, "inference-gateway")
		svc.Spec.Ports = []corev1.ServicePort{
			{Name: "http", Port: int32(gw.Port), TargetPort: intstr.FromInt(gw.Port)},
		}
		return controllerutil.SetControllerReference(cluster, svc, r.Scheme)
	})
	if err != nil {
		return "", fmt.Errorf("failed to reconcile Inference Gateway service: %w", err)
	}

	// Create Deployment
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      deployName,
			Namespace: cluster.Namespace,
			Labels:    r.labels(cluster, "inference-gateway"),
		},
	}
	_, err = controllerutil.CreateOrUpdate(ctx, r.Client, deploy, func() error {
		deploy.Spec.Replicas = &gw.Replicas
		deploy.Spec.Selector = &metav1.LabelSelector{MatchLabels: r.labels(cluster, "inference-gateway")}
		deploy.Spec.Template.ObjectMeta.Labels = r.labels(cluster, "inference-gateway")
		deploy.Spec.Template.Spec = r.inferenceGatewayPodSpec(cluster, gw, rpcEndpoint)
		return controllerutil.SetControllerReference(cluster, deploy, r.Scheme)
	})
	if err != nil {
		return "", fmt.Errorf("failed to reconcile Inference Gateway deployment: %w", err)
	}

	logger.Info("Reconciled Inference Gateway", "service", svcName, "deployment", deployName, "rpcEndpoint", rpcEndpoint)
	return svcName, nil
}

// rpcDevices maps "host1:port,host2:port" to the llama.cpp device list
// ("RPC0,RPC1"), i.e. one device per RPC backend.
func rpcDevices(rpcEndpoints string) string {
	endpoints := strings.Split(rpcEndpoints, ",")
	devices := make([]string, 0, len(endpoints))
	for i := range endpoints {
		devices = append(devices, fmt.Sprintf("RPC%d", i))
	}
	return strings.Join(devices, ",")
}

// Fixed container-level settings for the model downloader. Kept out of the CRD
// on purpose: anything tunable lives in spec.args / spec.env instead.
const (
	modelDownloaderImage = "python:3.12-slim"
	modelDownloadWorkers = "8"
	modelDir             = "/models"
)

func (r *GgtabsClusterReconciler) inferenceGatewayPodSpec(cluster *ggtabsv1alpha1.GgtabsCluster, gw *ggtabsv1alpha1.InferenceGatewaySpec, rpcEndpoint string) corev1.PodSpec {
	modelPath := modelDir + "/" + gw.Model.File

	// The gateway is only a client that fans tensors out to the RPC backends.
	// Pin it to the RPC devices (RPC0..RPCh-1) and offload every layer, so it
	// never falls back to allocating the model on its own CPU device.
	llamaArgs := []string{
		"/app/llama-server",
		"-m", modelPath,
		"--host", "0.0.0.0",
		"--port", strconv.Itoa(gw.Port),
		"--rpc", rpcEndpoint,
		"--device", rpcDevices(rpcEndpoint),
		"--gpu-layers", "99",
	}
	llamaArgs = append(llamaArgs, gw.Args...)

	// Init container runs to completion before llama-server starts, so the
	// server never has to wait for the model.
	// Values come from env so they can be tweaked without rebuilding this code.
	downloader := `set -eu
if ! command -v hf >/dev/null 2>&1; then
  python -m pip install --no-cache-dir --quiet huggingface_hub
fi
mkdir -p "$MODEL_DIR/.tmp"
export HF_XET_HIGH_PERFORMANCE=1
export HF_HOME="$MODEL_DIR/.hf"
hf download "$HF_REPO" "$HF_FILE" --local-dir "$MODEL_DIR/.tmp" --max-workers "$HF_MAX_WORKERS"
mv "$MODEL_DIR/.tmp/$HF_FILE" "$MODEL_DIR/$HF_FILE"
rm -rf "$MODEL_DIR/.tmp" "$MODEL_DIR/.hf"
echo "model ready: $MODEL_DIR/$HF_FILE"`

	downloaderEnv := []corev1.EnvVar{
		{Name: "MODEL_DIR", Value: modelDir},
		{Name: "HF_REPO", Value: gw.Model.Repo},
		{Name: "HF_FILE", Value: gw.Model.File},
		{Name: "HF_MAX_WORKERS", Value: modelDownloadWorkers},
	}

	env := []corev1.EnvVar{
		{Name: "APP_MODE", Value: "server"},
		{Name: "APP_PORT", Value: strconv.Itoa(gw.Port)},
		{Name: "APP_RPC_BACKENDS", Value: rpcEndpoint},
		{Name: "APP_EMBEDDING", Value: strconv.FormatBool(gw.Embedding)},
	}
	env = append(env, gw.Env...)

	models := corev1.Volume{
		Name:         "models",
		VolumeSource: corev1.VolumeSource{EmptyDir: &corev1.EmptyDirVolumeSource{}},
	}
	modelsMount := corev1.VolumeMount{Name: "models", MountPath: modelDir}

	return corev1.PodSpec{
		InitContainers: []corev1.Container{
			{
				Name:         "model-download",
				Image:        modelDownloaderImage,
				Command:      []string{"sh", "-c", downloader},
				Env:          downloaderEnv,
				VolumeMounts: []corev1.VolumeMount{modelsMount},
			},
		},
		Containers: []corev1.Container{
			{
				Name:         "inference-gateway",
				Image:        gw.Image,
				Command:      llamaArgs,
				Env:          env,
				Ports:        []corev1.ContainerPort{{ContainerPort: int32(gw.Port), Name: "http"}},
				Resources:    gw.Resources,
				VolumeMounts: []corev1.VolumeMount{modelsMount},
			},
		},
		Volumes: []corev1.Volume{models},
	}
}

func (r *GgtabsClusterReconciler) reconcileTunnel(ctx context.Context, cluster *ggtabsv1alpha1.GgtabsCluster, tabcNodeSvcName string, logger logr.Logger) (string, string, error) {
	if !cluster.Spec.Tunnel.Enabled {
		return "", "", nil
	}

	svcName := fmt.Sprintf("%s-tunnel", cluster.Name)
	deployName := fmt.Sprintf("%s-tunnel", cluster.Name)

	// One origin: the tabc node pod's front door does the path routing,
	// because a quick tunnel takes a single --url and ignores ingress rules.
	frontDoor := fmt.Sprintf("http://%s:%d", tabcNodeSvcName, cluster.Spec.TabcNode.ProxyPort)
	var cmd []string
	if cluster.Spec.Tunnel.QuickTunnel {
		cmd = []string{"cloudflared", "tunnel", "--no-autoupdate", "--url", frontDoor}
	} else {
		cmd = []string{
			"cloudflared",
			"tunnel",
			"run",
			"--token", cluster.Spec.Tunnel.Token,
		}
	}

	// Create Deployment
	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      deployName,
			Namespace: cluster.Namespace,
			Labels:    r.labels(cluster, "tunnel"),
		},
	}
	_, err := controllerutil.CreateOrUpdate(ctx, r.Client, deploy, func() error {
		deploy.Spec.Replicas = ptr(int32(1))
		deploy.Spec.Selector = &metav1.LabelSelector{MatchLabels: r.labels(cluster, "tunnel")}
		deploy.Spec.Template.ObjectMeta.Labels = r.labels(cluster, "tunnel")
		deploy.Spec.Template.Spec = corev1.PodSpec{
			Containers: []corev1.Container{
				{
					Name:      "cloudflared",
					Image:     cluster.Spec.Tunnel.Image,
					Command:   cmd,
					Ports:     []corev1.ContainerPort{{ContainerPort: 8080, Name: "http"}},
					Resources: cluster.Spec.Tunnel.Resources,
				},
			},
		}
		return controllerutil.SetControllerReference(cluster, deploy, r.Scheme)
	})
	if err != nil {
		return "", "", fmt.Errorf("failed to reconcile tunnel deployment: %w", err)
	}

	// Create Service
	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      svcName,
			Namespace: cluster.Namespace,
			Labels:    r.labels(cluster, "tunnel"),
		},
	}
	_, err = controllerutil.CreateOrUpdate(ctx, r.Client, svc, func() error {
		svc.Spec.Selector = r.labels(cluster, "tunnel")
		svc.Spec.Ports = []corev1.ServicePort{
			{Name: "http", Port: 80, TargetPort: intstr.FromInt(8080)},
		}
		return controllerutil.SetControllerReference(cluster, svc, r.Scheme)
	})
	if err != nil {
		return "", "", fmt.Errorf("failed to reconcile tunnel service: %w", err)
	}

	// Keep the last known hostname when it cannot be read: cloudflared only
	// prints it once, early in its life.
	tunnelURL := cluster.Status.TunnelURL
	if cluster.Spec.Tunnel.QuickTunnel {
		if found, err := r.quickTunnelURL(ctx, cluster); err != nil {
			logger.V(1).Info("Quick tunnel hostname not known yet", "reason", err.Error())
		} else if found != "" {
			tunnelURL = found
		}
	}

	logger.Info("Reconciled Cloudflare tunnel", "service", svcName, "deployment", deployName, "quickTunnel", cluster.Spec.Tunnel.QuickTunnel, "url", tunnelURL)
	return svcName, tunnelURL, nil
}

// quickTunnelHost matches the hostname cloudflared prints for a quick tunnel.
var quickTunnelHost = regexp.MustCompile(`https://[a-z0-9-]+\.trycloudflare\.com`)

// quickTunnelURL reads the hostname cloudflared was given. A quick tunnel
// exists only in its process, so its log is the only place it is written down.
func (r *GgtabsClusterReconciler) quickTunnelURL(ctx context.Context, cluster *ggtabsv1alpha1.GgtabsCluster) (string, error) {
	if r.Clientset == nil {
		return "", fmt.Errorf("no clientset to read cloudflared's log")
	}

	pods, err := r.Clientset.CoreV1().Pods(cluster.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: labels.SelectorFromSet(r.labels(cluster, "tunnel")).String(),
	})
	if err != nil {
		return "", err
	}

	// Newest first: a restarted tunnel prints a new hostname.
	sort.Slice(pods.Items, func(i, j int) bool {
		return pods.Items[j].CreationTimestamp.Before(&pods.Items[i].CreationTimestamp)
	})

	for _, pod := range pods.Items {
		if pod.Status.Phase != corev1.PodRunning {
			continue
		}
		// The hostname is printed once, and the process can be noisy: read a
		// generous tail (or everything when the kubelet has all of it).
		raw, err := r.Clientset.CoreV1().Pods(cluster.Namespace).GetLogs(pod.Name, &corev1.PodLogOptions{
			Container: "cloudflared",
		}).DoRaw(ctx)
		if err != nil {
			continue
		}
		if found := quickTunnelHost.FindString(string(raw)); found != "" {
			return found, nil
		}
	}
	return "", fmt.Errorf("cloudflared has not reported a hostname yet")
}

func (r *GgtabsClusterReconciler) labels(cluster *ggtabsv1alpha1.GgtabsCluster, component string) map[string]string {
	return map[string]string{
		"app.kubernetes.io/name":       "ggtabs",
		"app.kubernetes.io/instance":   cluster.Name,
		"app.kubernetes.io/component":  component,
		"app.kubernetes.io/managed-by": "ggtabs",
	}
}

func ptr[T any](v T) *T {
	return &v
}

func (r *GgtabsClusterReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&ggtabsv1alpha1.GgtabsCluster{}).
		Owns(&appsv1.Deployment{}).
		Owns(&corev1.Service{}).
		Complete(r)
}
