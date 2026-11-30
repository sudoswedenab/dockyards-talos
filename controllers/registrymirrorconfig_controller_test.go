// Copyright 2026 Sudo Sweden AB
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"

	dockyardsv1 "github.com/sudoswedenab/dockyards-backend/api/v1alpha3"
	talosv1 "github.com/sudoswedenab/dockyards-talos/api/v1alpha3"
	"github.com/sudoswedenab/dockyards-talos/internal/registrymirror"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type mirrorCall struct {
	address, registry string
	mirror            registrymirror.Mirror
}

type fakeMirrorApplier struct {
	calls       []mirrorCall
	failAddress string
	beforeCall  func()
}

func (a *fakeMirrorApplier) EnsureMirror(_ context.Context, address string, _ []byte, registry string, mirror registrymirror.Mirror) (bool, error) {
	if a.beforeCall != nil {
		a.beforeCall()
	}
	a.calls = append(a.calls, mirrorCall{address: address, registry: registry, mirror: mirror})
	if address == a.failAddress {
		return false, errors.New("server error containing SUPER-SECRET")
	}

	return true, nil
}

func mirrorFixture(t *testing.T, extra ...client.Object) (*RegistryMirrorConfigReconciler, *fakeMirrorApplier, ctrl.Request) {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		corev1.AddToScheme, coordinationv1.AddToScheme, clusterv1.AddToScheme,
		dockyardsv1.AddToScheme, talosv1.AddToScheme,
	} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	cp := authMachine("controlplane", "org-a", "production", "10.0.0.1")
	cp.Labels = map[string]string{clusterv1.MachineControlPlaneLabel: ""}
	objects := []client.Object{
		&dockyardsv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "production", Namespace: "org-a", UID: types.UID("cluster-uid")}},
		&clusterv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "production", Namespace: "org-a"}},
		&talosv1.RegistryMirrorConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "docker", Namespace: "org-a", Generation: 1},
			Spec: talosv1.RegistryMirrorConfigSpec{
				ClusterRef: talosv1.RegistryMirrorLocalReference{Name: "production"},
				Registry:   "docker.io",
				Endpoints: []talosv1.RegistryMirrorEndpoint{
					{URL: "https://jcr.example/v2/docker", OverridePath: true},
					{URL: "https://backup.example"},
				},
				SkipFallback: true,
			},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "production-talosconfig", Namespace: "org-a"},
			Data:       map[string][]byte{"talosconfig": []byte("fake-talosconfig")},
		},
		cp,
		authMachine("worker", "org-a", "production", "10.0.0.2"),
		authMachine("other-cluster", "org-a", "other", "10.0.0.3"),
		authMachine("other-org", "org-b", "production", "10.0.0.4"),
	}
	objects = append(objects, extra...)
	for _, obj := range objects {
		if machine, ok := obj.(*clusterv1.Machine); ok {
			objects = append(objects, testDockyardsNodeForMachine(machine))
		}
	}
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&talosv1.RegistryMirrorConfig{}, &clusterv1.Machine{}).
		WithObjects(objects...).Build()
	applier := &fakeMirrorApplier{}

	return &RegistryMirrorConfigReconciler{Client: c, APIReader: c, Applier: applier},
		applier, ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "org-a", Name: "docker"}}
}

func reconcileMirror(t *testing.T, r *RegistryMirrorConfigReconciler, req ctrl.Request) talosv1.RegistryMirrorConfig {
	t.Helper()
	result, err := r.Reconcile(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if result.RequeueAfter == 0 {
		t.Fatal("expected periodic reconciliation")
	}
	var config talosv1.RegistryMirrorConfig
	if err := r.Get(t.Context(), req.NamespacedName, &config); err != nil {
		t.Fatal(err)
	}

	return config
}

func TestRegistryMirrorAppliesToBothRolesUnderNodeLock(t *testing.T) {
	r, applier, req := mirrorFixture(t)
	applier.beforeCall = func() {
		var leases coordinationv1.LeaseList
		if err := r.List(t.Context(), &leases); err != nil {
			t.Fatal(err)
		}
		held := 0
		for _, lease := range leases.Items {
			if len(lease.OwnerReferences) != 1 || lease.OwnerReferences[0].Kind != dockyardsv1.NodeKind {
				t.Fatal("mirror must use the shared Dockyards Node lock")
			}
			if lease.Spec.HolderIdentity != nil && *lease.Spec.HolderIdentity != "" {
				held++
			}
		}
		if held != 1 {
			t.Fatal("mirror application did not hold exactly one node lock")
		}
	}
	config := reconcileMirror(t, r, req)
	if len(applier.calls) != 2 || applier.calls[0].address != "10.0.0.1" || applier.calls[1].address != "10.0.0.2" {
		t.Fatalf("incorrect targets: %+v", applier.calls)
	}
	if !meta.IsStatusConditionTrue(config.Status.Conditions, "Ready") ||
		config.Status.AppliedMachines != 2 || config.Status.TargetedMachines != 2 ||
		config.Status.ObservedGeneration != 1 {
		t.Fatalf("unexpected status: %+v", config.Status)
	}
	for _, call := range applier.calls {
		if call.registry != "docker.io" || !call.mirror.SkipFallback ||
			len(call.mirror.Endpoints) != 2 || !call.mirror.Endpoints[0].OverridePath ||
			call.mirror.Endpoints[0].URL != config.Spec.Endpoints[0].URL {
			t.Fatalf("mirror settings not preserved: %+v", call)
		}
	}
	if owner := metav1.GetControllerOf(&config); owner == nil || owner.UID != "cluster-uid" ||
		owner.APIVersion != dockyardsv1.GroupVersion.String() || *owner.BlockOwnerDeletion {
		t.Fatalf("incorrect cluster ownership: %+v", owner)
	}
	var machine clusterv1.Machine
	if err := r.Get(t.Context(), client.ObjectKey{Namespace: "org-a", Name: "worker"}, &machine); err != nil {
		t.Fatal(err)
	}
	if len(machine.Annotations) != 0 || machine.Spec.Bootstrap.ConfigRef.Name != "" {
		t.Fatal("unexpected Machine mutation")
	}
}

func TestRegistryMirrorUpdatesAndNewMachines(t *testing.T) {
	r, applier, req := mirrorFixture(t)
	config := reconcileMirror(t, r, req)
	config.Generation++
	config.Spec.Endpoints = []talosv1.RegistryMirrorEndpoint{{URL: "http://new.example:5000"}}
	config.Spec.SkipFallback = false
	if err := r.Update(t.Context(), &config); err != nil {
		t.Fatal(err)
	}
	machine := authMachine("new-worker", "org-a", "production", "10.0.0.5")
	for _, obj := range []client.Object{machine, testDockyardsNodeForMachine(machine)} {
		if err := r.Create(t.Context(), obj); err != nil {
			t.Fatal(err)
		}
	}
	applier.calls = nil
	applier.beforeCall = func() {
		var progress talosv1.RegistryMirrorConfig
		if err := r.Get(t.Context(), req.NamespacedName, &progress); err != nil {
			t.Fatal(err)
		}
		if meta.IsStatusConditionTrue(progress.Status.Conditions, "Ready") || progress.Status.ObservedGeneration != 2 {
			t.Fatal("stale readiness remained visible while applying updated mirrors")
		}
	}
	config = reconcileMirror(t, r, req)
	if len(applier.calls) != 3 || config.Status.AppliedMachines != 3 {
		t.Fatal("update did not cover existing and new nodes")
	}
	for _, call := range applier.calls {
		if call.mirror.SkipFallback || len(call.mirror.Endpoints) != 1 || call.mirror.Endpoints[0].URL != "http://new.example:5000" {
			t.Fatal("used stale mirror settings")
		}
	}
}

func TestRegistryMirrorPartialFailureAndRecovery(t *testing.T) {
	r, applier, req := mirrorFixture(t)
	applier.failAddress = "10.0.0.2"
	config := reconcileMirror(t, r, req)
	if config.Status.AppliedMachines != 1 || meta.IsStatusConditionTrue(config.Status.Conditions, "Ready") {
		t.Fatalf("partial failure marked ready: %+v", config.Status)
	}
	for _, condition := range config.Status.Conditions {
		if strings.Contains(condition.Message, "SUPER-SECRET") {
			t.Fatal("status leaked Talos error")
		}
	}
	applier.failAddress = ""
	config = reconcileMirror(t, r, req)
	if !meta.IsStatusConditionTrue(config.Status.Conditions, "Ready") {
		t.Fatal("did not recover")
	}
}

func TestRegistryMirrorConflictAndWildcard(t *testing.T) {
	for _, registry := range []string{"docker.io", "*"} {
		t.Run(registry, func(t *testing.T) {
			peer := &talosv1.RegistryMirrorConfig{
				ObjectMeta: metav1.ObjectMeta{Name: "peer", Namespace: "org-a"},
				Spec: talosv1.RegistryMirrorConfigSpec{
					ClusterRef: talosv1.RegistryMirrorLocalReference{Name: "production"}, Registry: registry,
				},
			}
			r, applier, req := mirrorFixture(t, peer)
			config := reconcileMirror(t, r, req)
			if registry == "*" {
				if !meta.IsStatusConditionTrue(config.Status.Conditions, "Ready") {
					t.Fatal("wildcard must coexist with a registry-specific mirror")
				}
				return
			}
			if condition := meta.FindStatusCondition(config.Status.Conditions, "Ready"); condition == nil || condition.Reason != "ConflictingConfiguration" {
				t.Fatal("expected conflicting configuration")
			}
			if len(applier.calls) != 0 {
				t.Fatal("applied conflicting mirrors")
			}
			if err := r.Delete(t.Context(), peer); err != nil {
				t.Fatal(err)
			}
			config = reconcileMirror(t, r, req)
			if !meta.IsStatusConditionTrue(config.Status.Conditions, "Ready") {
				t.Fatal("did not recover after conflict removal")
			}
		})
	}
	r, applier, req := mirrorFixture(t)
	var config talosv1.RegistryMirrorConfig
	if err := r.Get(t.Context(), req.NamespacedName, &config); err != nil {
		t.Fatal(err)
	}
	config.Spec.Registry = "*"
	if err := r.Update(t.Context(), &config); err != nil {
		t.Fatal(err)
	}
	config = reconcileMirror(t, r, req)
	if !meta.IsStatusConditionTrue(config.Status.Conditions, "Ready") || applier.calls[0].registry != "*" {
		t.Fatal("wildcard mirror was not applied")
	}
}

func TestRegistryMirrorUnavailableAndDeletingMachines(t *testing.T) {
	deleting := authMachine("deleting", "org-a", "production", "10.0.0.6")
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	deleting.Finalizers = []string{"test"}
	pending := authMachine("pending", "org-a", "production", "")
	r, applier, req := mirrorFixture(t, deleting, pending)
	config := reconcileMirror(t, r, req)
	if config.Status.TargetedMachines != 3 || config.Status.AppliedMachines != 2 ||
		len(applier.calls) != 2 || meta.IsStatusConditionTrue(config.Status.Conditions, "Ready") {
		t.Fatalf("incorrect pending/deleting Machine handling: %+v", config.Status)
	}
}

func TestRegistryMirrorBlockedInputs(t *testing.T) {
	for _, name := range []string{
		"invalid", "missing cluster", "missing capi cluster", "paused cluster",
		"paused capi cluster", "deleting cluster", "missing talos secret", "empty talos secret",
		"missing node", "paused machine", "no machines", "owner conflict",
	} {
		t.Run(name, func(t *testing.T) {
			r, applier, req := mirrorFixture(t)
			key := client.ObjectKey{Namespace: "org-a", Name: "production"}
			mutate := func(obj client.Object, change func()) {
				t.Helper()
				if err := r.Get(t.Context(), client.ObjectKeyFromObject(obj), obj); err != nil {
					t.Fatal(err)
				}
				change()
				if err := r.Update(t.Context(), obj); err != nil {
					t.Fatal(err)
				}
			}
			switch name {
			case "invalid", "owner conflict":
				obj := &talosv1.RegistryMirrorConfig{ObjectMeta: metav1.ObjectMeta{Name: req.Name, Namespace: req.Namespace}}
				mutate(obj, func() {
					if name == "invalid" {
						obj.Spec.Endpoints[0].URL = "https://user:SUPER-SECRET@mirror.example"
					} else {
						obj.OwnerReferences = []metav1.OwnerReference{{
							APIVersion: "dockyards.io/v1alpha3", Kind: "Cluster", Name: "other", UID: "other", Controller: new(true),
						}}
					}
				})
			case "missing cluster", "paused cluster", "deleting cluster":
				obj := &dockyardsv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}}
				mutate(obj, func() {
					if name == "paused cluster" {
						obj.Annotations = map[string]string{clusterv1.PausedAnnotation: ""}
					} else if name == "deleting cluster" {
						obj.Finalizers = []string{"test"}
					}
				})
				if name != "paused cluster" {
					if err := r.Delete(t.Context(), obj); err != nil {
						t.Fatal(err)
					}
				}
			case "missing capi cluster", "paused capi cluster":
				obj := &clusterv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace}}
				if name == "paused capi cluster" {
					mutate(obj, func() { obj.Spec.Paused = new(true) })
				} else if err := r.Delete(t.Context(), obj); err != nil {
					t.Fatal(err)
				}
			case "missing talos secret", "empty talos secret":
				obj := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "production-talosconfig", Namespace: "org-a"}}
				if name == "empty talos secret" {
					mutate(obj, func() { obj.Data = nil })
				} else if err := r.Delete(t.Context(), obj); err != nil {
					t.Fatal(err)
				}
			case "missing node":
				if err := r.Delete(t.Context(), &dockyardsv1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-infra", Namespace: "org-a"}}); err != nil {
					t.Fatal(err)
				}
			case "paused machine":
				obj := &clusterv1.Machine{ObjectMeta: metav1.ObjectMeta{Name: "worker", Namespace: "org-a"}}
				mutate(obj, func() { obj.Annotations = map[string]string{clusterv1.PausedAnnotation: ""} })
			case "no machines":
				if err := r.DeleteAllOf(t.Context(), &clusterv1.Machine{}, client.InNamespace("org-a")); err != nil {
					t.Fatal(err)
				}
			}
			config := reconcileMirror(t, r, req)
			wantCalls := 0
			if name == "missing node" || name == "paused machine" {
				wantCalls = 1
			}
			if meta.IsStatusConditionTrue(config.Status.Conditions, "Ready") || len(applier.calls) != wantCalls {
				t.Fatalf("unexpected application: calls=%d status=%+v", len(applier.calls), config.Status)
			}
			if strings.Contains(meta.FindStatusCondition(config.Status.Conditions, "Ready").Message, "SUPER-SECRET") {
				t.Fatal("validation leaked credentials")
			}
		})
	}
}

func TestRegistryMirrorWatches(t *testing.T) {
	r, _, req := mirrorFixture(t)
	for _, obj := range []client.Object{
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "production-talosconfig", Namespace: "org-a"}},
		authMachine("new", "org-a", "production", ""),
		&dockyardsv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "production", Namespace: "org-a"}},
		&clusterv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "production", Namespace: "org-a"}},
		&talosv1.RegistryMirrorConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "peer", Namespace: "org-a"},
			Spec: talosv1.RegistryMirrorConfigSpec{
				ClusterRef: talosv1.RegistryMirrorLocalReference{Name: "production"}, Registry: "docker.io",
			},
		},
	} {
		if requests := r.relatedConfigs(t.Context(), obj); !reflect.DeepEqual(requests, []ctrl.Request{req}) {
			t.Fatalf("event did not enqueue target for %T: %+v", obj, requests)
		}
	}
	for _, obj := range []client.Object{
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "production-talosconfig", Namespace: "org-b"}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "unrelated", Namespace: "org-a"}},
		authMachine("other", "org-a", "other", ""),
	} {
		if len(r.relatedConfigs(t.Context(), obj)) != 0 {
			t.Fatal("event crossed cluster/namespace boundary")
		}
	}
}

func TestRegistryMirrorDeletionRetainsNodeConfiguration(t *testing.T) {
	r, applier, req := mirrorFixture(t)
	config := reconcileMirror(t, r, req)
	config.Finalizers = []string{"test"}
	if err := r.Update(t.Context(), &config); err != nil {
		t.Fatal(err)
	}
	if err := r.Delete(t.Context(), &config); err != nil {
		t.Fatal(err)
	}
	applier.calls = nil
	if _, err := r.Reconcile(t.Context(), req); err != nil || len(applier.calls) != 0 {
		t.Fatalf("deletion contacted nodes: %v", err)
	}
	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "org-a", Name: "absent"}}); err != nil {
		t.Fatal(err)
	}
}
