// Copyright 2026 Sudo Sweden AB
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	dockyardsv1 "github.com/sudoswedenab/dockyards-backend/api/v1alpha3"
	talosv1 "github.com/sudoswedenab/dockyards-talos/api/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// Only registry CRDs need installing. Node discovery is empty locally, but all
// registry object operations (including admission and status) hit the API server.
type noRegistryNodesReader struct {
	client.Reader
}

func (r noRegistryNodesReader) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	switch obj := list.(type) {
	case *dockyardsv1.NodeList:
		obj.Items = nil

		return nil
	}

	return r.Reader.List(ctx, list, opts...)
}

func TestRegistryAPIServer(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("set KUBEBUILDER_ASSETS to run API-server admission and reconciliation tests")
	}
	env := &envtest.Environment{
		CRDDirectoryPaths:     []string{filepath.Join("..", "config", "crd")},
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
	for _, add := range []func(*runtime.Scheme) error{corev1.AddToScheme, talosv1.AddToScheme} {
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
	if err := c.Create(t.Context(), &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "credentials", Namespace: "org-a"},
		Data:       map[string][]byte{"identityToken": []byte("test-token")},
	}); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"auth", "mirror"} {
		for _, scheme := range []string{"oci", "docker", "https"} {
			t.Run(kind+"/"+scheme, func(t *testing.T) {
				obj := newRegistryConfig(kind, kind+"-"+scheme, "org-a", scheme+"://docker.io", metav1.LabelSelector{})
				if err := c.Create(t.Context(), obj); err != nil {
					t.Fatal(err)
				}
				reader := noRegistryNodesReader{Reader: c}
				var reconcile func(context.Context, ctrl.Request) (ctrl.Result, error)
				if kind == "auth" {
					reconcile = (&RegistryAuthConfigReconciler{Client: c, APIReader: reader}).Reconcile
				} else {
					reconcile = (&RegistryMirrorConfigReconciler{Client: c, APIReader: reader}).Reconcile
				}
				req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)}
				for range 2 {
					if _, err := reconcile(t.Context(), req); err != nil {
						t.Fatalf("initial status update with required zero counters: %v", err)
					}
				}
				if err := c.Get(t.Context(), req.NamespacedName, obj); err != nil {
					t.Fatal(err)
				}
				statusObject, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
				if err != nil {
					t.Fatal(err)
				}
				for _, field := range []string{"targetedMachines", "appliedMachines"} {
					value, found, err := unstructured.NestedInt64(statusObject, "status", field)
					if err != nil || !found || value != 0 {
						t.Fatalf("initial status.%s not persisted as zero: found=%v value=%d err=%v", field, found, value, err)
					}
				}
				switch config := obj.(type) {
				case *talosv1.RegistryAuthConfig:
					config.Spec.MachineSelector = clusterSelector("production")
					config.Spec.SecretRef.Name = "new-credentials"
				case *talosv1.RegistryMirrorConfig:
					config.Spec.MachineSelector = clusterSelector("production")
					config.Spec.Endpoints = []talosv1.RegistryMirrorEndpoint{{URL: "http://new.example/v2/docker", OverridePath: true}}
					config.Spec.SkipFallback = false
				}
				if err := c.Update(t.Context(), obj); err != nil {
					t.Fatalf("selector and configuration inputs must be mutable: %v", err)
				}
				otherScheme := "https"
				if scheme == otherScheme {
					otherScheme = "oci"
				}
				for _, url := range []string{scheme + "://ghcr.io", otherScheme + "://docker.io"} {
					immutable := obj.DeepCopyObject().(client.Object)
					switch config := immutable.(type) {
					case *talosv1.RegistryAuthConfig:
						config.Spec.URL = url
					case *talosv1.RegistryMirrorConfig:
						config.Spec.URL = url
					}
					if err := c.Update(t.Context(), immutable); !apierrors.IsInvalid(err) {
						t.Fatalf("expected immutable URL rejection for %q: %v", url, err)
					}
				}
				for _, url := range []string{
					"docker.io", "http://docker.io", "ftp://docker.io", "helm-oci://docker.io",
					scheme + "://docker.io/", scheme + "://docker.io/repo",
					scheme + "://user:password@docker.io", scheme + "://docker.io?query",
					scheme + "://docker.io#fragment",
				} {
					invalid := newRegistryConfig(kind, kind+"-invalid", "org-a", url, metav1.LabelSelector{})
					if err := c.Create(t.Context(), invalid); !apierrors.IsInvalid(err) {
						t.Fatalf("invalid URL %q should be rejected: %v", url, err)
					}
				}
				missingSelector := newRegistryConfig(kind, kind+"-missing-selector", "org-a", "oci://docker.io", metav1.LabelSelector{})
				body, err := runtime.DefaultUnstructuredConverter.ToUnstructured(missingSelector)
				if err != nil {
					t.Fatal(err)
				}
				if _, ok := body["spec"].(map[string]interface{})["machineSelector"]; !ok {
					t.Fatal("typed empty selector must serialize as an explicit object")
				}
				delete(body["spec"].(map[string]interface{}), "machineSelector")
				missing := &unstructured.Unstructured{Object: body}
				missing.SetAPIVersion(talosv1.SchemeGroupVersion.String())
				missing.SetKind("RegistryAuthConfig")
				if kind == "mirror" {
					missing.SetKind("RegistryMirrorConfig")
				}
				if err := c.Create(t.Context(), missing); !apierrors.IsInvalid(err) {
					t.Fatalf("omitted machineSelector should be rejected: %v", err)
				}
			})
		}
	}
	t.Run("discovery", func(t *testing.T) {
		testDiscoveryAPIServer(t, c)
	})
}

func testDiscoveryAPIServer(t *testing.T, c client.Client) {
	t.Helper()
	obj := &talosv1.DiscoveryServiceConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "discovery", Namespace: "org-a"},
		Spec: talosv1.DiscoveryServiceConfigSpec{
			MachineSelector: metav1.LabelSelector{}, Name: "primary", Endpoint: "https://discovery.example/",
		},
	}
	if err := c.Create(t.Context(), obj); err != nil {
		t.Fatal(err)
	}
	r := &DiscoveryServiceConfigReconciler{Client: c, APIReader: noRegistryNodesReader{Reader: c}}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(obj)}
	for range 2 {
		if _, err := r.Reconcile(t.Context(), req); err != nil {
			t.Fatalf("initial discovery status update: %v", err)
		}
	}
	if err := c.Get(t.Context(), req.NamespacedName, obj); err != nil {
		t.Fatal(err)
	}
	body, err := runtime.DefaultUnstructuredConverter.ToUnstructured(obj)
	if err != nil {
		t.Fatal(err)
	}
	for _, field := range []string{"targetedMachines", "appliedMachines"} {
		value, found, err := unstructured.NestedInt64(body, "status", field)
		if err != nil || !found || value != 0 {
			t.Fatalf("initial status.%s not persisted as zero: found=%v value=%d err=%v", field, found, value, err)
		}
	}
	obj.Spec.MachineSelector = clusterSelector("production")
	obj.Spec.Endpoint = "grpc://new.example:443"
	if err := c.Update(t.Context(), obj); err != nil {
		t.Fatalf("selector and endpoint must be mutable: %v", err)
	}
	renamed := obj.DeepCopy()
	renamed.Spec.Name = "secondary"
	if err := c.Update(t.Context(), renamed); !apierrors.IsInvalid(err) {
		t.Fatalf("expected immutable service name rejection: %v", err)
	}
	for _, field := range []string{"machineSelector", "name", "endpoint"} {
		t.Run("missing "+field, func(t *testing.T) {
			invalid := &unstructured.Unstructured{Object: map[string]interface{}{
				"apiVersion": talosv1.SchemeGroupVersion.String(),
				"kind":       "DiscoveryServiceConfig",
				"metadata":   map[string]interface{}{"name": "missing-" + strings.ToLower(field), "namespace": "org-a"},
				"spec": map[string]interface{}{
					"machineSelector": map[string]interface{}{}, "name": "primary", "endpoint": "https://discovery.example/",
				},
			}}
			unstructured.RemoveNestedField(invalid.Object, "spec", field)
			if err := c.Create(t.Context(), invalid); !apierrors.IsInvalid(err) {
				t.Fatalf("omitted %s should be rejected: %v", field, err)
			}
		})
	}
	for _, endpoint := range []string{"discovery.example", "ftp://discovery.example", ""} {
		invalid := obj.DeepCopy()
		invalid.Spec.Endpoint = endpoint
		if err := c.Update(t.Context(), invalid); !apierrors.IsInvalid(err) {
			t.Fatalf("invalid endpoint %q should be rejected: %v", endpoint, err)
		}
	}
}
