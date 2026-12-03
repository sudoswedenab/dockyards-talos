// Copyright 2026 Sudo Sweden AB
// SPDX-License-Identifier: Apache-2.0

// +kubebuilder:object:generate=true
// +groupName=talos.dockyards.io
package v1alpha1

import (
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

const GroupName = "talos.dockyards.io"

var (
	SchemeGroupVersion = schema.GroupVersion{Group: GroupName, Version: "v1alpha1"}
	SchemeBuilder      = runtime.NewSchemeBuilder(addKnownTypes)
	AddToScheme        = SchemeBuilder.AddToScheme
)

func addKnownTypes(scheme *runtime.Scheme) error {
	scheme.AddKnownTypes(SchemeGroupVersion,
		&DiscoveryServiceConfig{}, &DiscoveryServiceConfigList{},
		&RegistryAuthConfig{}, &RegistryAuthConfigList{},
		&RegistryMirrorConfig{}, &RegistryMirrorConfigList{})
	metav1.AddToGroupVersion(scheme, SchemeGroupVersion)

	return nil
}
