// Copyright 2026 Sudo Sweden AB
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package v1alpha3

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
	// URL is a registry URL using oci://, with an optional port but no
	// repository path.
	// For mirrored pulls, specify the mirror endpoint, not the upstream registry.
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:Pattern=`^oci://[^/?#@]+$`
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
	TargetedMachines                 int32  `json:"targetedMachines,omitempty"`
	AppliedMachines                  int32  `json:"appliedMachines,omitempty"`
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
