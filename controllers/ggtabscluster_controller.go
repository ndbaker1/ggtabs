package controllers

import (
	"context"
	"fmt"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/go-logr/logr"
	appsv1 "k8s.io/api/apps/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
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
	Clientset kubernetes.Interface // only to read cloudflared's logs
	Scheme    *runtime.Scheme
	Log       logr.Logger

	// NodeService is the agent's page: where a browser joins as a node.
	NodeService   string
	NodeNamespace string
	NodePort      int32

	// RPCService is the headless service in front of the ggml RPC servers
	// running on the tab nodes. Its EndpointSlice is the backend list.
	RPCService string
	RPCPort    int32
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
//+kubebuilder:rbac:groups=discovery.k8s.io,resources=endpointslices,verbs=get;list;watch
//+kubebuilder:rbac:groups=storage.k8s.io,resources=storageclasses,verbs=get;list;watch
//+kubebuilder:rbac:groups="",resources=persistentvolumeclaims,verbs=get;list;watch;create;update;patch;delete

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

	// The RPC backends are whatever the tab nodes are running right now.
	rpcEndpoints := r.rpcEndpoints(ctx, &cluster, logger)

	// The model is worth keeping across pods when the cluster can do it.
	persistent := r.reconcileModelsClaim(ctx, &cluster, logger)

	// Reconcile Inference Gateway
	inferenceGatewaySvcName, err := r.reconcileInferenceGateway(ctx, &cluster, rpcEndpoints, persistent, logger)
	if err != nil {
		logger.Error(err, "Failed to reconcile Inference Gateway")
		return ctrl.Result{}, err
	}

	// Two front doors, two tunnels: one page to become a node, one gateway
	// to use a model. Neither knows about the other.
	serveSvc, serveURL := r.reconcileTunnel(ctx, &cluster, "inference", cluster.Status.InferenceTunnelServiceName,
		fmt.Sprintf("http://%s:%d", inferenceGatewaySvcName, cluster.Spec.InferenceGateway.Port),
		cluster.Status.InferenceURL, logger)
	nodeSvc, nodeURL := r.reconcileTunnel(ctx, &cluster, "node", cluster.Status.NodeTunnelServiceName,
		fmt.Sprintf("http://%s.%s:%d", r.nodeService(), r.nodeNamespace(&cluster), r.nodePort()),
		cluster.Status.NodeURL, logger)

	if err := r.removeLegacyTabcNode(ctx, &cluster, logger); err != nil {
		logger.Error(err, "Failed to remove the legacy tabc-node workload")
		return ctrl.Result{}, err
	}

	// Update status. A merge patch, not an Update: the quick-tunnel hostname is
	// discovered out of band, and writing back a whole status object built from
	// a stale cache read would erase it.
	base := cluster.DeepCopy()
	cluster.Status.InferenceGatewayServiceName = inferenceGatewaySvcName
	cluster.Status.InferenceTunnelServiceName = serveSvc
	cluster.Status.NodeTunnelServiceName = nodeSvc
	cluster.Status.RPCBackends = strings.Split(rpcEndpoints, ",")
	if rpcEndpoints == "" {
		cluster.Status.RPCBackends = nil
	}
	cluster.Status.ModelsPersistent = persistent
	cluster.Status.ObservedGeneration = cluster.Generation
	if serveURL != "" {
		cluster.Status.InferenceURL = serveURL
	}
	if nodeURL != "" {
		cluster.Status.NodeURL = nodeURL
	}

	if err := r.Status().Patch(ctx, &cluster, client.MergeFrom(base)); err != nil {
		logger.Error(err, "Failed to update status")
		return ctrl.Result{}, err
	}

	// A quick tunnel prints its hostname to cloudflared's log once connected;
	// poll until it appears, then occasionally, since a new pod gets a new one.
	if cluster.Spec.Tunnel.Enabled && cluster.Spec.Tunnel.QuickTunnel {
		if cluster.Status.InferenceURL == "" || cluster.Status.NodeURL == "" {
			return ctrl.Result{RequeueAfter: 5 * time.Second}, nil
		}
		// Nodes come and go, and the gateway's backend list is read from
		// their endpoints, so the pool is looked at again regularly.
		return ctrl.Result{RequeueAfter: 15 * time.Second}, nil
	}

	return ctrl.Result{}, nil
}

func (r *GgtabsClusterReconciler) setDefaults(cluster *ggtabsv1alpha1.GgtabsCluster) {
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

// The tabs join, and leave, on their own, so what used to run them - one
// tabc-node pod whose front door did the path routing - is only removed.
func (r *GgtabsClusterReconciler) removeLegacyTabcNode(ctx context.Context, cluster *ggtabsv1alpha1.GgtabsCluster, logger logr.Logger) error {
	for _, name := range []string{
		fmt.Sprintf("%s-tabc-node", cluster.Name),
		fmt.Sprintf("%s-tunnel", cluster.Name),
	} {
		deploy := &appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: cluster.Namespace}}
		if err := r.Delete(ctx, deploy); err != nil && !errors.IsNotFound(err) {
			return err
		} else if err == nil {
			logger.Info("Removed a workload the front doors replaced", "deployment", name)
		}
		svc := &corev1.Service{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: cluster.Namespace}}
		if err := r.Delete(ctx, svc); err != nil && !errors.IsNotFound(err) {
			return err
		}
	}
	return nil
}

// rpcEndpoints reads the RPC backends from the endpoints of the RPC
// service: every tab node that has a running ggml RPC server is one.
func (r *GgtabsClusterReconciler) rpcEndpoints(ctx context.Context, cluster *ggtabsv1alpha1.GgtabsCluster, logger logr.Logger) string {
	if r.Clientset == nil {
		return ""
	}
	service := r.rpcService()
	slices, err := r.Clientset.DiscoveryV1().EndpointSlices(r.nodeNamespace(cluster)).List(ctx, metav1.ListOptions{
		LabelSelector: "kubernetes.io/service-name=" + service,
	})
	if err != nil {
		logger.Error(err, "Failed to read the RPC endpoints", "service", service)
		return ""
	}

	seen := map[string]bool{}
	endpoints := []string{}
	for _, slice := range slices.Items {
		for _, endpoint := range slice.Endpoints {
			// A node still booting is in the slice but not ready.
			if endpoint.Conditions.Ready != nil && !*endpoint.Conditions.Ready {
				continue
			}
			for _, port := range slice.Ports {
				if port.Port == nil {
					continue
				}
				for _, address := range endpoint.Addresses {
					endpoint := fmt.Sprintf("%s:%d", address, *port.Port)
					if !seen[endpoint] {
						seen[endpoint] = true
						endpoints = append(endpoints, endpoint)
					}
				}
			}
		}
	}
	sort.Strings(endpoints)
	return strings.Join(endpoints, ",")
}

func (r *GgtabsClusterReconciler) nodeService() string {
	if r.NodeService != "" {
		return r.NodeService
	}
	return "ggtabs-agent"
}

func (r *GgtabsClusterReconciler) nodeNamespace(cluster *ggtabsv1alpha1.GgtabsCluster) string {
	if r.NodeNamespace != "" {
		return r.NodeNamespace
	}
	return cluster.Namespace
}

func (r *GgtabsClusterReconciler) nodePort() int32 {
	if r.NodePort != 0 {
		return r.NodePort
	}
	return 8090
}

func (r *GgtabsClusterReconciler) rpcService() string {
	if r.RPCService != "" {
		return r.RPCService
	}
	return "ggml-rpc"
}

func (r *GgtabsClusterReconciler) rpcPort() int32 {
	if r.RPCPort != 0 {
		return r.RPCPort
	}
	return 50052
}

// reconcileModelsClaim keeps the downloaded model in a claim, so that a
// gateway pod that is replaced does not download it again. A cluster with no
// default StorageClass gets an emptyDir instead, which is slower but works.
func (r *GgtabsClusterReconciler) reconcileModelsClaim(ctx context.Context, cluster *ggtabsv1alpha1.GgtabsCluster, logger logr.Logger) bool {
	classes, err := r.Clientset.StorageV1().StorageClasses().List(ctx, metav1.ListOptions{})
	if err != nil {
		logger.V(1).Info("Cannot list StorageClasses", "reason", err.Error())
		return false
	}
	defaulted := false
	for _, class := range classes.Items {
		if class.Annotations["storageclass.kubernetes.io/is-default-class"] == "true" {
			defaulted = true
			break
		}
	}
	if !defaulted {
		return false
	}

	claim := &corev1.PersistentVolumeClaim{
		ObjectMeta: metav1.ObjectMeta{Name: modelsClaimName(cluster), Namespace: cluster.Namespace},
	}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, claim, func() error {
		claim.Labels = r.labels(cluster, "models")
		claim.Spec.AccessModes = []corev1.PersistentVolumeAccessMode{corev1.ReadWriteOnce}
		claim.Spec.Resources.Requests = corev1.ResourceList{
			corev1.ResourceStorage: resource.MustParse(modelsClaimSize),
		}
		return controllerutil.SetControllerReference(cluster, claim, r.Scheme)
	}); err != nil {
		logger.Error(err, "Failed to reconcile the model claim")
		return false
	}
	return true
}

func modelsClaimName(cluster *ggtabsv1alpha1.GgtabsCluster) string {
	return cluster.Name + "-models"
}

func (r *GgtabsClusterReconciler) reconcileInferenceGateway(ctx context.Context, cluster *ggtabsv1alpha1.GgtabsCluster, rpcEndpoint string, persistent bool, logger logr.Logger) (string, error) {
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
		// llama-server cannot start without a backend - it would fail with
		// "invalid device: RPC0" - so the gateway only exists while at
		// least one node is serving RPC.
		replicas := gw.Replicas
		if rpcEndpoint == "" {
			replicas = 0
		}
		deploy.Spec.Replicas = &replicas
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
	rpcWaitImage         = "busybox:1.36"
	modelsClaimSize      = "5Gi"
)

// waitScript blocks until every RPC backend accepts a connection, so
// llama-server starts with all of its devices registered.
const waitScript = `set -eu
IFS=,
for endpoint in $RPC_ENDPOINTS; do
  host=${endpoint%:*}
  port=${endpoint##*:}
  until nc -z -w 2 "$host" "$port" 2>/dev/null; do
    echo "waiting for rpc backend $endpoint"
    sleep 2
  done
  echo "rpc backend $endpoint is up"
done`

func (r *GgtabsClusterReconciler) inferenceGatewayPodSpec(cluster *ggtabsv1alpha1.GgtabsCluster, gw *ggtabsv1alpha1.InferenceGatewaySpec, rpcEndpoint string) corev1.PodSpec {
	modelPath := modelDir + "/" + gw.Model.File

	// The gateway is only a client that fans tensors out to the RPC backends.
	// Pin it to the RPC devices (RPC0..RPCh-1) and offload every layer, so it
	// never falls back to allocating the model on its own CPU device.
	// A tab has a few hundred megabytes: one slot, and a context that
	// fits in what the guest can hold. spec.args overrides either.
	llamaArgs := []string{
		"/app/llama-server",
		"-m", modelPath,
		"--host", "0.0.0.0",
		"--port", strconv.Itoa(gw.Port),
		"--gpu-layers", "99",
		"-np", "1",
		"--ctx-size", "2048",
	}
	if rpcEndpoint != "" {
		llamaArgs = append(llamaArgs, "--rpc", rpcEndpoint, "--device", rpcDevices(rpcEndpoint))
	}
	llamaArgs = append(llamaArgs, gw.Args...)

	// Init container runs to completion before llama-server starts, so the
	// server never has to wait for the model. Values come from env so they
	// can be tweaked without rebuilding this code.
	downloader := `set -eu
# The volume outlives the pod: a cached file is not downloaded again.
if [ -s "$MODEL_DIR/$HF_FILE" ]; then
  echo "model cached: $MODEL_DIR/$HF_FILE"
  exit 0
fi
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

	models := corev1.Volume{Name: "models"}
	if cluster.Status.ModelsPersistent {
		models.PersistentVolumeClaim = &corev1.PersistentVolumeClaimVolumeSource{ClaimName: modelsClaimName(cluster)}
	} else {
		// No default StorageClass: the model is re-downloaded by every
		// new pod, which only costs time.
		models.EmptyDir = &corev1.EmptyDirVolumeSource{}
	}
	modelsMount := corev1.VolumeMount{Name: "models", MountPath: modelDir}

	// A device only exists once llama-server can reach the backend, so the
	// gateway waits for every endpoint to answer rather than crashing in a
	// loop while the tabs are still booting.
	waitForRPC := corev1.Container{
		Name:    "wait-for-rpc",
		Image:   rpcWaitImage,
		Command: []string{"sh", "-c", waitScript},
		Env:     []corev1.EnvVar{{Name: "RPC_ENDPOINTS", Value: rpcEndpoint}},
	}

	return corev1.PodSpec{
		InitContainers: []corev1.Container{
			{
				Name:         "model-download",
				Image:        modelDownloaderImage,
				Command:      []string{"sh", "-c", downloader},
				Env:          downloaderEnv,
				VolumeMounts: []corev1.VolumeMount{modelsMount},
			},
			waitForRPC,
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

// reconcileTunnel gives one front door a public URL. A quick tunnel takes a
// single origin, which is exactly what a front door is: the tab page needs no
// path routing, and neither does the gateway.
func (r *GgtabsClusterReconciler) reconcileTunnel(ctx context.Context, cluster *ggtabsv1alpha1.GgtabsCluster, kind, existingSvc, origin, existingURL string, logger logr.Logger) (string, string) {
	if !cluster.Spec.Tunnel.Enabled {
		return existingSvc, existingURL
	}

	// A named tunnel's ingress is configured in Cloudflare, and the token
	// describes that tunnel, not the origin: only one of the two front
	// doors can be given it.
	if !cluster.Spec.Tunnel.QuickTunnel && kind != "inference" {
		return existingSvc, existingURL
	}

	svcName := fmt.Sprintf("%s-%s-tunnel", cluster.Name, kind)
	deployName := svcName
	selector := r.labels(cluster, "tunnel")
	selector["ggtabs.example.com/tunnel"] = kind

	var cmd []string
	if cluster.Spec.Tunnel.QuickTunnel {
		cmd = []string{"cloudflared", "tunnel", "--no-autoupdate", "--url", origin}
	} else {
		cmd = []string{"cloudflared", "tunnel", "run", "--token", cluster.Spec.Tunnel.Token}
	}

	deploy := &appsv1.Deployment{
		ObjectMeta: metav1.ObjectMeta{
			Name:      deployName,
			Namespace: cluster.Namespace,
			Labels:    selector,
		},
	}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, deploy, func() error {
		deploy.Spec.Replicas = ptr(int32(1))
		deploy.Spec.Selector = &metav1.LabelSelector{MatchLabels: selector}
		deploy.Spec.Template.ObjectMeta.Labels = selector
		deploy.Spec.Template.Spec = corev1.PodSpec{
			Containers: []corev1.Container{{
				Name:      "cloudflared",
				Image:     cluster.Spec.Tunnel.Image,
				Command:   cmd,
				Resources: cluster.Spec.Tunnel.Resources,
			}},
		}
		return controllerutil.SetControllerReference(cluster, deploy, r.Scheme)
	}); err != nil {
		logger.Error(err, "Failed to reconcile tunnel deployment", "kind", kind)
		return existingSvc, existingURL
	}

	svc := &corev1.Service{
		ObjectMeta: metav1.ObjectMeta{
			Name:      svcName,
			Namespace: cluster.Namespace,
			Labels:    selector,
		},
	}
	if _, err := controllerutil.CreateOrUpdate(ctx, r.Client, svc, func() error {
		svc.Spec.Selector = selector
		svc.Spec.Ports = []corev1.ServicePort{{Name: "metrics", Port: 80, TargetPort: intstr.FromInt(8080)}}
		return controllerutil.SetControllerReference(cluster, svc, r.Scheme)
	}); err != nil {
		logger.Error(err, "Failed to reconcile tunnel service", "kind", kind)
		return existingSvc, existingURL
	}

	// Keep the last known hostname when it cannot be read: cloudflared only
	// prints it once, early in its life.
	url := existingURL
	if cluster.Spec.Tunnel.QuickTunnel {
		if found, err := r.quickTunnelURL(ctx, cluster, kind); err != nil {
			logger.V(1).Info("Quick tunnel hostname not known yet", "kind", kind, "reason", err.Error())
		} else if found != "" {
			url = found
		}
	}

	logger.Info("Reconciled Cloudflare tunnel", "kind", kind, "service", svcName, "origin", origin, "url", url)
	return svcName, url
}

// quickTunnelHost matches the hostname cloudflared prints for a quick tunnel.
var quickTunnelHost = regexp.MustCompile(`https://[a-z0-9-]+\.trycloudflare\.com`)

// quickTunnelURL reads the hostname cloudflared was given. A quick tunnel
// exists only in its process, so its log is the only place it is written down.
func (r *GgtabsClusterReconciler) quickTunnelURL(ctx context.Context, cluster *ggtabsv1alpha1.GgtabsCluster, kind string) (string, error) {
	if r.Clientset == nil {
		return "", fmt.Errorf("no clientset to read cloudflared's log")
	}

	selector := r.labels(cluster, "tunnel")
	selector["ggtabs.example.com/tunnel"] = kind
	pods, err := r.Clientset.CoreV1().Pods(cluster.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: labels.SelectorFromSet(selector).String(),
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
		Owns(&corev1.PersistentVolumeClaim{}).
		Complete(r)
}
