// Copyright 2026 Sudo Sweden AB
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"os"
	"path/filepath"
	"testing"

	talosv1 "github.com/sudoswedenab/dockyards-talos/api/v1alpha3"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

func TestRegistryMirrorInitialStatusWithAPIServer(t *testing.T) {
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
	config := &talosv1.RegistryMirrorConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "docker", Namespace: "org-a"},
		Spec: talosv1.RegistryMirrorConfigSpec{
			ClusterRef: talosv1.RegistryMirrorLocalReference{Name: "production"},
			Registry:   "docker.io",
			Endpoints:  []talosv1.RegistryMirrorEndpoint{{URL: "https://mirror.example"}},
		},
	}
	if err := c.Create(t.Context(), config); err != nil {
		t.Fatal(err)
	}
	r := &RegistryMirrorConfigReconciler{Client: missingAuthClusterClient{Client: c}}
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
		config.Status.AppliedMachines != 0 || config.Status.TargetedMachines != 0 ||
		config.Status.ObservedGeneration != config.Generation {
		t.Fatalf("unexpected initial status: %+v", config.Status)
	}
}
