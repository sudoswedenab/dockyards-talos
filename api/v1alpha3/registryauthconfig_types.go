// Copyright 2026 Sudo Sweden AB
// SPDX-License-Identifier: Apache-2.0

package v1alpha3

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// RegistryAuthLocalReference refers to an object in the resource's namespace.
type RegistryAuthLocalReference struct {
	// Name of the referenced object.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}

// RegistryAuthConfigSpec configures node-wide registry access for one Dockyards cluster.
type RegistryAuthConfigSpec struct {
	// ClusterRef identifies the owning dockyards.io Cluster in this namespace.
	// The corresponding CAPI Cluster must have the same name.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="clusterRef is immutable"
	ClusterRef RegistryAuthLocalReference `json:"clusterRef"`
	// Registry is the endpoint hostname, optionally including a port, without a scheme or path.
	// For mirrored pulls this is the mirror endpoint, not the upstream registry.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="registry is immutable"
	Registry string `json:"registry"`
	// CredentialsSecretRef identifies a same-namespace Secret with username/password,
	// auth (base64 username:password), or identityToken keys. Specify exactly one method.
	CredentialsSecretRef RegistryAuthLocalReference `json:"credentialsSecretRef"`
}

// RegistryAuthConfigStatus describes the most recent reconciliation.
type RegistryAuthConfigStatus struct {
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// CredentialsSecretUID and CredentialsSecretResourceVersion identify the input
	// most recently attempted, not necessarily successfully applied to every node.
	CredentialsSecretUID             string `json:"credentialsSecretUID,omitempty"`
	CredentialsSecretResourceVersion string `json:"credentialsSecretResourceVersion,omitempty"`
	TargetedMachines                 int32  `json:"targetedMachines"`
	AppliedMachines                  int32  `json:"appliedMachines"`
	// Conditions includes Ready. Applied means Talos accepted configuration, not
	// that registry authentication or an image pull has been tested.
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// RegistryAuthConfig distributes credentials to all non-deleting Machines of one
// cluster. Deletion retains credentials on existing nodes; it does not revoke
// tokens. This avoids blocking cluster deletion on unreachable Talos APIs.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:printcolumn:name="Cluster",type=string,JSONPath=".spec.clusterRef.name"
// +kubebuilder:printcolumn:name="Registry",type=string,JSONPath=".spec.registry"
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=".status.conditions[?(@.type=='Ready')].status"
// +kubebuilder:printcolumn:name="Applied",type=integer,JSONPath=".status.appliedMachines"
// +kubebuilder:printcolumn:name="Targeted",type=integer,JSONPath=".status.targetedMachines"
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"
type RegistryAuthConfig struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              RegistryAuthConfigSpec   `json:"spec"`
	Status            RegistryAuthConfigStatus `json:"status,omitempty"`
}

// RegistryAuthConfigList lists RegistryAuthConfig resources.
// +kubebuilder:object:root=true
type RegistryAuthConfigList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []RegistryAuthConfig `json:"items"`
}
