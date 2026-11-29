package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// GgtabsClusterSpec defines the desired state of GgtabsCluster
// +kubebuilder:object:generate=true
type GgtabsClusterSpec struct {
	// TabcNode configuration for the single tabc pod that runs the supervisor
	// in BrowserExternal mode. Serves page to browsers; each browser spawns
	// unkernel guest + ggml-rpc-server. MirrorPorts=true exposes guest port 50052.
	TabcNode TabcNodeSpec `json:"tabcNode,omitempty"`

	// InferenceGateway configuration for the llama-server that aggregates RPC backends
	InferenceGateway InferenceGatewaySpec `json:"inferenceGateway"`

	// Tunnel configuration for Cloudflare tunnels
	Tunnel TunnelSpec `json:"tunnel,omitempty"`
}

// TabcNodeSpec defines the single tabc pod that runs the supervisor in
// BrowserExternal mode. Serves page to multiple browsers; each browser spawns
// its own ggml-rpc-server. Supervisor's MirrorPorts exposes guest port 50052.
// +kubebuilder:object:generate=true
type TabcNodeSpec struct {
	// Image for the llama.cpp RPC server (default: evilfreelancer/llama.cpp-rpc:b12631)
	Image string `json:"image,omitempty"`

	// Replicas for the tabc node (default: 1)
	Replicas int32 `json:"replicas,omitempty"`

	// Resources for the tabc node pods
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`

	// Memory in MB (default: 2048)
	Memory int `json:"memory,omitempty"`

	// Threads (default: 16)
	Threads int `json:"threads,omitempty"`

	// GPULayers (default: 99)
	GPULayers int `json:"gpuLayers,omitempty"`

	// Port for RPC server (default: 50052)
	RPCPort int `json:"rpcPort,omitempty"`

	// Port for tabc HTTP/WebSocket proxy (default: 8080)
	ProxyPort int `json:"proxyPort,omitempty"`

	// Additional env vars for RPC server
	Env []corev1.EnvVar `json:"env,omitempty"`
}

// InferenceGatewaySpec defines the Inference Gateway deployment (llama-server aggregator)
// +kubebuilder:object:generate=true
type InferenceGatewaySpec struct {
	// Image for the Inference Gateway (default: evilfreelancer/llama.cpp-rpc:b12631)
	Image string `json:"image,omitempty"`

	// Replicas for the Inference Gateway (default: 1)
	Replicas int32 `json:"replicas,omitempty"`

	// Resources for the Inference Gateway pods
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`

	// Port for Inference Gateway (default: 8080)
	Port int `json:"port,omitempty"`

	// Embedding enabled
	Embedding bool `json:"embedding,omitempty"`

	// Model is downloaded by an init container into an emptyDir that
	// llama-server loads from disk.
	Model ModelSpec `json:"model,omitempty"`

	// Extra args appended to the llama-server command line
	Args []string `json:"args,omitempty"`

	// Extra env vars for the llama-server container
	Env []corev1.EnvVar `json:"env,omitempty"`
}

// ModelSpec selects the GGUF file to serve. Container-level knobs
// (image, resources, extra args) are intentionally not exposed here.
// +kubebuilder:object:generate=true
type ModelSpec struct {
	// Hugging Face repo, e.g. unsloth/Qwen3-0.6B-GGUF (default)
	Repo string `json:"repo,omitempty"`

	// File inside the repo, e.g. Qwen3-0.6B-Q4_K_M.gguf (default)
	File string `json:"file,omitempty"`
}

// TunnelSpec defines Cloudflare tunnel configuration
// +kubebuilder:object:generate=true
type TunnelSpec struct {
	// Enabled (default: false)
	Enabled bool `json:"enabled,omitempty"`

	// Use quick tunnel (trycloudflare.com) instead of named tunnel
	// Quick tunnels generate a random subdomain on each start
	QuickTunnel bool `json:"quickTunnel,omitempty"`

	// Cloudflare tunnel token (from Cloudflare dashboard) - for named tunnels
	Token string `json:"token,omitempty"`

	// Cloudflare tunnel ID - for named tunnels
	TunnelID string `json:"tunnelId,omitempty"`

	// Image for cloudflared (default: cloudflare/cloudflared:latest)
	Image string `json:"image,omitempty"`

	// Resources for cloudflared pods
	Resources corev1.ResourceRequirements `json:"resources,omitempty"`
}

// GgtabsClusterStatus defines the observed state of GgtabsCluster
// +kubebuilder:object:generate=true
type GgtabsClusterStatus struct {
	// Conditions represent the latest available observations
	Conditions []metav1.Condition `json:"conditions,omitempty"`

	// InferenceGatewayServiceName is the service name for the Inference Gateway
	InferenceGatewayServiceName string `json:"inferenceGatewayServiceName,omitempty"`

	// TabcNodeServiceName is the service name for the tabc node
	TabcNodeServiceName string `json:"tabcNodeServiceName,omitempty"`

	// TunnelServiceName is the service name for the tunnel
	TunnelServiceName string `json:"tunnelServiceName,omitempty"`

	// TunnelURL is the public URL for quick tunnels (e.g., https://random.trycloudflare.com)
	TunnelURL string `json:"tunnelUrl,omitempty"`

	// ObservedGeneration is the generation observed by the controller
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=ggtabs
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=".status.conditions[?(@.type=='Ready')].status"
// +kubebuilder:printcolumn:name="Inference Gateway",type="string",JSONPath=".status.inferenceGatewayServiceName"
// +kubebuilder:printcolumn:name="Tunnel URL",type="string",JSONPath=".status.tunnelUrl"
// +kubebuilder:printcolumn:name="Age",type="date",JSONPath=".metadata.creationTimestamp"

// GgtabsCluster is the Schema for the ggtabsclusters API
type GgtabsCluster struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`

	Spec   GgtabsClusterSpec   `json:"spec,omitempty"`
	Status GgtabsClusterStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true

// GgtabsClusterList contains a list of GgtabsCluster
type GgtabsClusterList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []GgtabsCluster `json:"items"`
}
