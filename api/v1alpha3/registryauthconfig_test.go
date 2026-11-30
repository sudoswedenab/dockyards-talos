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

func TestRegistryAuthConfigAdmission(t *testing.T) {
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
	config := &RegistryAuthConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "jcr", Namespace: "org-a"},
		Spec: RegistryAuthConfigSpec{
			ClusterRef: RegistryAuthLocalReference{Name: "production"}, Registry: "jcr.example",
			CredentialsSecretRef: RegistryAuthLocalReference{Name: "credentials"},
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
	config.Spec.CredentialsSecretRef.Name = "rotated-credentials"
	if err := c.Update(t.Context(), config); err != nil {
		t.Fatalf("credential reference should be mutable: %v", err)
	}
	for name, mutate := range map[string]func(*RegistryAuthConfig){
		"cluster":  func(c *RegistryAuthConfig) { c.Spec.ClusterRef.Name = "other" },
		"registry": func(c *RegistryAuthConfig) { c.Spec.Registry = "other.example" },
	} {
		t.Run(name+" immutable", func(t *testing.T) {
			updated := config.DeepCopy()
			mutate(updated)
			if err := c.Update(t.Context(), updated); !apierrors.IsInvalid(err) {
				t.Fatalf("expected admission rejection, got %v", err)
			}
		})
	}
	invalid := &RegistryAuthConfig{ObjectMeta: metav1.ObjectMeta{Name: "invalid", Namespace: "org-a"}}
	if err := c.Create(t.Context(), invalid); !apierrors.IsInvalid(err) {
		t.Fatalf("missing references should be rejected: %v", err)
	}
}
