// Copyright 2026 Sudo Sweden AB
// SPDX-License-Identifier: Apache-2.0

package v1alpha3

import (
	"os"
	"path/filepath"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

func TestResolverConfigAdmission(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("set KUBEBUILDER_ASSETS to run API-server admission tests")
	}
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "..", "config", "crd")},
		ErrorIfCRDPathMissing: true,
	}
	cfg, err := env.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := env.Stop(); err != nil {
			t.Error(err)
		}
	})
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	c, err := client.New(cfg, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Create(t.Context(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "org-a"}}); err != nil {
		t.Fatal(err)
	}
	config := &ResolverConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "dns", Namespace: "org-a"},
		Spec: ResolverConfigSpec{
			ClusterRef:  ResolverClusterReference{Name: "production"},
			Nameservers: []ResolverNameserver{{Address: "10.0.0.53"}, {Address: "2001:db8::53"}},
		},
	}
	if err := c.Create(t.Context(), config); err != nil {
		t.Fatal(err)
	}
	config.Status.AppliedMachines = 2
	config.Status.TargetedMachines = 2
	if err := c.Status().Update(t.Context(), config); err != nil {
		t.Fatalf("status subresource is not usable: %v", err)
	}
	config.Spec.Nameservers = []ResolverNameserver{{Address: "10.0.0.54"}}
	config.Spec.SearchDomains = ResolverSearchDomains{Domains: []string{"example.com"}, DisableDefault: true}
	if err := c.Update(t.Context(), config); err != nil {
		t.Fatalf("resolver settings should be mutable: %v", err)
	}
	updated := config.DeepCopy()
	updated.Spec.ClusterRef.Name = "other"
	if err := c.Update(t.Context(), updated); !apierrors.IsInvalid(err) {
		t.Fatalf("clusterRef should be immutable: %v", err)
	}
	for name, mutate := range map[string]func(*ResolverConfig){
		"missing cluster": func(c *ResolverConfig) { c.Spec.ClusterRef.Name = "" },
		"hostname":        func(c *ResolverConfig) { c.Spec.Nameservers[0].Address = "dns.example.com" },
		"port":            func(c *ResolverConfig) { c.Spec.Nameservers[0].Address = "10.0.0.53:53" },
		"zone":            func(c *ResolverConfig) { c.Spec.Nameservers[0].Address = "fe80::53%eth0" },
	} {
		t.Run(name, func(t *testing.T) {
			invalid := config.DeepCopy()
			invalid.Name = "invalid"
			invalid.ResourceVersion = ""
			invalid.UID = ""
			mutate(invalid)
			if err := c.Create(t.Context(), invalid); !apierrors.IsInvalid(err) {
				t.Fatalf("invalid configuration should be rejected: %v", err)
			}
		})
	}
}
