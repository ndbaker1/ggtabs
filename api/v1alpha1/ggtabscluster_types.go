package v1alpha1

import (
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// GgtabsClusterSpec defines the desired state of GgtabsCluster: the model
// being served, and the front doors it is reached through. Where the nodes
// come from is not part of it.
// +kubebuilder:object:generate=true
type GgtabsClusterSpec struct {
	// InferenceGateway configuration for the llama-server that aggregates RPC backends
	InferenceGateway InferenceGatewaySpec `json:"inferenceGateway"`

	// Tunnel configuration for Cloudflare tunnels
	Tunnel TunnelSpec `json:"tunnel,omitempty"`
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

// TunnelSpec defines the Cloudflare tunnels that expose the two front doors:
// the page browsers open to become nodes, and the Inference Gateway's OpenAI
// and web UI endpoints. They are separate tunnels, so that being a node and
// using a model are separate things.
//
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

	// InferenceTunnelServiceName is the service name for the Inference Gateway tunnel
	InferenceTunnelServiceName string `json:"inferenceTunnelServiceName,omitempty"`

	// NodeTunnelServiceName is the service name for the node (join page) tunnel
	NodeTunnelServiceName string `json:"nodeTunnelServiceName,omitempty"`

	// InferenceURL is the public URL of the Inference Gateway: the OpenAI
	// endpoints and the llama.cpp web UI (e.g. https://random.trycloudflare.com)
	InferenceURL string `json:"inferenceUrl,omitempty"`

	// NodeURL is the public URL where a browser joins as a node
	// (e.g. https://other-random.trycloudflare.com)
	NodeURL string `json:"nodeUrl,omitempty"`

	// ModelsPersistent says the downloaded model is kept in a claim across
	// gateway pods, rather than re-downloaded by each one.
	ModelsPersistent bool `json:"modelsPersistent,omitempty"`

	// RPCBackends are the ggml RPC endpoints the gateway was pinned to
	RPCBackends []string `json:"rpcBackends,omitempty"`

	// ObservedGeneration is the generation observed by the controller
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced,shortName=ggtabs
// +kubebuilder:printcolumn:name="Ready",type="string",JSONPath=".status.conditions[?(@.type=='Ready')].status"
// +kubebuilder:printcolumn:name="Inference URL",type="string",JSONPath=".status.inferenceUrl"
// +kubebuilder:printcolumn:name="Node URL",type="string",JSONPath=".status.nodeUrl"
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
