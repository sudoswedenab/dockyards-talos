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

// RegistryMirrorEndpoint configures one mirror, in preference order.
type RegistryMirrorEndpoint struct {
	// URL is an HTTP(S) mirror endpoint, optionally including a repository path.
	// Credentials must be supplied separately with RegistryAuthConfig.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern=`^https?://`
	URL string `json:"url"`
	// OverridePath uses the URL path without appending /v2/.
	OverridePath bool `json:"overridePath,omitempty"`
}

// RegistryMirrorConfigSpec configures mirrors on selected Dockyards Nodes.
type RegistryMirrorConfigSpec struct {
	// MachineSelector matches Dockyards Node labels in this namespace.
	// An empty selector matches all Nodes, across clusters.
	MachineSelector metav1.LabelSelector `json:"machineSelector"`
	// URL identifies the upstream registry, not the mirror endpoint.
	// Accepts oci:// with an optional port, without a path. Use oci://* for a
	// wildcard mirror.
	// +kubebuilder:validation:MaxLength=512
	// +kubebuilder:validation:Pattern=`^oci://[^/?#@]+$`
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="url is immutable"
	URL string `json:"url"`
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
	TargetedMachines   int32 `json:"targetedMachines,omitempty"`
	AppliedMachines    int32 `json:"appliedMachines,omitempty"`
	// Ready means Talos accepted configuration, not a tested image pull.
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// RegistryMirrorConfig distributes mirrors to selected Dockyards Nodes.
// Deletion or deselection retains mirror configuration on existing nodes.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:printcolumn:name="URL",type=string,JSONPath=".spec.url"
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
