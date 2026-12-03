// Copyright 2026 Sudo Sweden AB
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// RegistryAuthLocalReference refers to an object in the resource's namespace.
type RegistryAuthLocalReference struct {
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}

// RegistryAuthConfigSpec configures registry access on selected Dockyards Nodes.
type RegistryAuthConfigSpec struct {
	// MachineSelector matches Dockyards Node labels in this namespace, not CAPI
	// Machine labels. An empty selector matches all Nodes in the namespace.
	MachineSelector metav1.LabelSelector `json:"machineSelector"`
	// URL is a registry URL using oci://, docker:// or https://, with an optional
	// port but no repository path. Schemes declare intent, not transport or an
	// enforced image format; all normalize to the same Talos registry key.
	// For mirrored pulls, specify the mirror endpoint, not the upstream registry.
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:Pattern=`^(oci|docker|https)://[^/?#@]+$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="url is immutable"
	URL string `json:"url"`
	// SecretRef identifies a same-namespace Secret with username/password,
	// auth (base64 username:password), or identityToken keys. Use exactly one method.
	SecretRef RegistryAuthLocalReference `json:"secretRef"`
}

// RegistryAuthConfigStatus describes the most recent reconciliation.
type RegistryAuthConfigStatus struct {
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	// CredentialsSecretUID and CredentialsSecretResourceVersion identify the
	// input most recently attempted, not necessarily applied to every node.
	CredentialsSecretUID             string `json:"credentialsSecretUID,omitempty"`
	CredentialsSecretResourceVersion string `json:"credentialsSecretResourceVersion,omitempty"`
	TargetedMachines                 int32  `json:"targetedMachines"`
	AppliedMachines                  int32  `json:"appliedMachines"`
	// Ready means Talos accepted configuration, not a tested login or image pull.
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// RegistryAuthConfig distributes credentials to selected Dockyards Nodes.
// Deletion or deselection retains credentials on existing nodes.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:printcolumn:name="URL",type=string,JSONPath=".spec.url"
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
