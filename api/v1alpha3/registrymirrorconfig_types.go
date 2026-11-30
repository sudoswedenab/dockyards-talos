// Copyright 2026 Sudo Sweden AB
// SPDX-License-Identifier: Apache-2.0

package v1alpha3

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// RegistryMirrorLocalReference refers to an object in the resource's namespace.
type RegistryMirrorLocalReference struct {
	// Name of the referenced object.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}

// RegistryMirrorEndpoint configures one mirror, in preference order.
type RegistryMirrorEndpoint struct {
	// URL is an HTTP(S) mirror endpoint, optionally including a repository path.
	// Credentials must be supplied separately with RegistryAuthConfig.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern=`^https?://`
	URL string `json:"url"`
	// OverridePath uses the URL path as supplied without adding a /v2/ suffix.
	OverridePath bool `json:"overridePath,omitempty"`
}

// RegistryMirrorConfigSpec configures node-wide registry mirrors for one cluster.
type RegistryMirrorConfigSpec struct {
	// ClusterRef identifies the owning dockyards.io Cluster in this namespace.
	// The corresponding CAPI Cluster must have the same name.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="clusterRef is immutable"
	ClusterRef RegistryMirrorLocalReference `json:"clusterRef"`
	// Registry is the upstream hostname, optionally including a port, without a
	// scheme or path. The special name "*" supplies mirrors for all registries.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="registry is immutable"
	Registry string `json:"registry"`
	// Endpoints are tried in order.
	// +kubebuilder:validation:MinItems=1
	// +listType=atomic
	Endpoints []RegistryMirrorEndpoint `json:"endpoints"`
	// SkipFallback prevents falling back to the upstream registry.
	SkipFallback bool `json:"skipFallback,omitempty"`
}

// RegistryMirrorConfigStatus describes the most recent reconciliation.
type RegistryMirrorConfigStatus struct {
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	TargetedMachines   int32 `json:"targetedMachines"`
	AppliedMachines    int32 `json:"appliedMachines"`
	// Conditions includes Ready. Applied means Talos accepted the configuration,
	// not that a registry connection or image pull has been tested.
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// RegistryMirrorConfig distributes mirrors to all non-deleting Machines of one
// cluster. Deletion retains mirror configuration on existing nodes, avoiding
// blocked cluster deletion when Talos APIs are unreachable.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:printcolumn:name="Cluster",type=string,JSONPath=".spec.clusterRef.name"
// +kubebuilder:printcolumn:name="Registry",type=string,JSONPath=".spec.registry"
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=".status.conditions[?(@.type=='Ready')].status"
// +kubebuilder:printcolumn:name="Applied",type=integer,JSONPath=".status.appliedMachines"
// +kubebuilder:printcolumn:name="Targeted",type=integer,JSONPath=".status.targetedMachines"
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"
type RegistryMirrorConfig struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              RegistryMirrorConfigSpec   `json:"spec"`
	Status            RegistryMirrorConfigStatus `json:"status,omitempty"`
}

// RegistryMirrorConfigList lists RegistryMirrorConfig resources.
// +kubebuilder:object:root=true
type RegistryMirrorConfigList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []RegistryMirrorConfig `json:"items"`
}
