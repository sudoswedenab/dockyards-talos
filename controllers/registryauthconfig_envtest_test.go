// Copyright 2026 Sudo Sweden AB
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	dockyardsv1 "github.com/sudoswedenab/dockyards-backend/api/v1alpha3"
	talosv1 "github.com/sudoswedenab/dockyards-talos/api/v1alpha3"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// Missing Dockyards Clusters are returned locally so this regression test needs
// only this component's CRDs. All RegistryAuthConfig operations, particularly
// status writes and their schema validation, go to the real API server.
type missingAuthClusterClient struct {
	client.Client
}

func (c missingAuthClusterClient) Get(ctx context.Context, key client.ObjectKey, obj client.Object, opts ...client.GetOption) error {
	if _, ok := obj.(*dockyardsv1.Cluster); ok {
		return apierrors.NewNotFound(schema.GroupResource{Group: "dockyards.io", Resource: "clusters"}, key.Name)
	}

	return c.Client.Get(ctx, key, obj, opts...)
}

func TestRegistryAuthInitialStatusWithAPIServer(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("set KUBEBUILDER_ASSETS to run API-server reconciliation tests")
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
	config := &talosv1.RegistryAuthConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "jcr", Namespace: "org-a"},
		Spec: talosv1.RegistryAuthConfigSpec{
			ClusterRef:           talosv1.RegistryAuthLocalReference{Name: "production"},
			Registry:             "jcr.example",
			CredentialsSecretRef: talosv1.RegistryAuthLocalReference{Name: "credentials"},
		},
	}
	if err := c.Create(t.Context(), config); err != nil {
		t.Fatal(err)
	}
	r := &RegistryAuthConfigReconciler{Client: missingAuthClusterClient{Client: c}}
	req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(config)}
	for range 2 {
		if _, err := r.Reconcile(t.Context(), req); err != nil {
			t.Fatalf("reconcile with initially absent status and zero counters: %v", err)
		}
	}
	if err := c.Get(t.Context(), req.NamespacedName, config); err != nil {
		t.Fatal(err)
	}
	condition := meta.FindStatusCondition(config.Status.Conditions, "Ready")
	if condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != "ClusterNotFound" ||
		config.Status.AppliedMachines != 0 || config.Status.TargetedMachines != 0 {
		t.Fatalf("unexpected initial status: %+v", config.Status)
	}
}
