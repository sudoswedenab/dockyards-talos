// Copyright 2026 Sudo Sweden AB
// SPDX-License-Identifier: Apache-2.0

package v1alpha1

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

// DiscoveryServiceConfigSpec configures discovery on selected Dockyards Nodes.
type DiscoveryServiceConfigSpec struct {
	// MachineSelector matches Dockyards Node labels in this namespace.
	// An empty selector matches all Nodes, across clusters.
	MachineSelector metav1.LabelSelector `json:"machineSelector"`
	// Name identifies the Talos discovery service document.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="name is immutable"
	Name string `json:"name"`
	// Endpoint is an HTTP(S) or gRPC discovery service URL.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:Pattern=`^(http|https|grpc)://`
	Endpoint string `json:"endpoint"`
}

// DiscoveryServiceConfigStatus describes the most recent reconciliation.
type DiscoveryServiceConfigStatus struct {
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	TargetedMachines   int32 `json:"targetedMachines"`
	AppliedMachines    int32 `json:"appliedMachines"`
	// Ready means Talos accepted configuration, not tested discovery connectivity.
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// DiscoveryServiceConfig distributes a named discovery service to selected Nodes.
// Deletion or deselection retains discovery configuration on existing nodes.
// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:printcolumn:name="Service",type=string,JSONPath=".spec.name"
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=".status.conditions[?(@.type=='Ready')].status"
// +kubebuilder:printcolumn:name="Applied",type=integer,JSONPath=".status.appliedMachines"
// +kubebuilder:printcolumn:name="Targeted",type=integer,JSONPath=".status.targetedMachines"
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"
type DiscoveryServiceConfig struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              DiscoveryServiceConfigSpec   `json:"spec"`
	Status            DiscoveryServiceConfigStatus `json:"status,omitempty"`
}

// DiscoveryServiceConfigList lists DiscoveryServiceConfig resources.
// +kubebuilder:object:root=true
type DiscoveryServiceConfigList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []DiscoveryServiceConfig `json:"items"`
}
