// Copyright 2026 Sudo Sweden AB
// SPDX-License-Identifier: Apache-2.0

package v1alpha3

import metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

const ResolverConfigKind = "ResolverConfig"

// ResolverClusterReference refers to a Dockyards Cluster in this namespace.
type ResolverClusterReference struct {
	// Name of the referenced Cluster.
	// +kubebuilder:validation:MinLength=1
	// +kubebuilder:validation:MaxLength=253
	Name string `json:"name"`
}

// ResolverNameserver identifies a DNS server.
type ResolverNameserver struct {
	// Address is an IPv4 or IPv6 address, without a port or zone.
	// +kubebuilder:validation:XValidation:rule="isIP(self)",message="must be an IPv4 or IPv6 address"
	// +kubebuilder:validation:MaxLength=45
	Address string `json:"address"`
}

// ResolverSearchDomains configures the node's DNS search list.
type ResolverSearchDomains struct {
	// Domains overrides search domains obtained from DHCP or platform configuration.
	// +listType=atomic
	Domains []string `json:"domains,omitempty"`
	// DisableDefault disables deriving the search domain from the hostname FQDN.
	DisableDefault bool `json:"disableDefault,omitempty"`
}

// ResolverConfigSpec defines the complete resolver configuration for a cluster.
type ResolverConfigSpec struct {
	// ClusterRef references a Dockyards Cluster in this namespace.
	// The reference is immutable; create a new resource to target another cluster.
	// +kubebuilder:validation:XValidation:rule="self == oldSelf",message="clusterRef is immutable"
	ClusterRef ResolverClusterReference `json:"clusterRef"`
	// Nameservers overrides DHCP/platform DNS servers. Empty restores Talos defaults.
	// Order is significant.
	// +listType=atomic
	// +kubebuilder:validation:MaxItems=64
	Nameservers []ResolverNameserver `json:"nameservers,omitempty"`
	// SearchDomains controls the DNS search list.
	SearchDomains ResolverSearchDomains `json:"searchDomains,omitempty"`
}

// ResolverConfigStatus reports application of the desired generation.
type ResolverConfigStatus struct {
	ObservedGeneration int64 `json:"observedGeneration,omitempty"`
	TargetedMachines   int32 `json:"targetedMachines,omitempty"`
	AppliedMachines    int32 `json:"appliedMachines,omitempty"`
	// +listType=map
	// +listMapKey=type
	Conditions []metav1.Condition `json:"conditions,omitempty"`
}

// +kubebuilder:object:root=true
// +kubebuilder:subresource:status
// +kubebuilder:resource:scope=Namespaced
// +kubebuilder:printcolumn:name="Cluster",type=string,JSONPath=".spec.clusterRef.name"
// +kubebuilder:printcolumn:name="Ready",type=string,JSONPath=".status.conditions[?(@.type=='Ready')].status"
// +kubebuilder:printcolumn:name="Applied",type=integer,JSONPath=".status.appliedMachines"
// +kubebuilder:printcolumn:name="Targets",type=integer,JSONPath=".status.targetedMachines"
// +kubebuilder:printcolumn:name="Age",type=date,JSONPath=".metadata.creationTimestamp"
// ResolverConfig manages the singleton Talos ResolverConfig document on every
// Machine in a Dockyards Cluster. Deletion retains node configuration.
type ResolverConfig struct {
	metav1.TypeMeta   `json:",inline"`
	metav1.ObjectMeta `json:"metadata,omitempty"`
	Spec              ResolverConfigSpec   `json:"spec"`
	Status            ResolverConfigStatus `json:"status,omitempty"`
}

// +kubebuilder:object:root=true
// ResolverConfigList contains ResolverConfigs.
type ResolverConfigList struct {
	metav1.TypeMeta `json:",inline"`
	metav1.ListMeta `json:"metadata,omitempty"`
	Items           []ResolverConfig `json:"items"`
}
