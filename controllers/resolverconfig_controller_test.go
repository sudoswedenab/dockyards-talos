// Copyright 2026 Sudo Sweden AB
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"errors"
	"reflect"
	"testing"
	"time"

	dockyardsv1 "github.com/sudoswedenab/dockyards-backend/api/v1alpha3"
	talosv1 "github.com/sudoswedenab/dockyards-talos/api/v1alpha3"
	"github.com/sudoswedenab/dockyards-talos/internal/resolverconfig"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type fakeResolverApplier struct {
	calls       []string
	settings    resolverconfig.Settings
	failAddress string
}

func (f *fakeResolverApplier) EnsureResolver(_ context.Context, address string, credentials []byte, settings resolverconfig.Settings) (bool, error) {
	f.calls = append(f.calls, address)
	f.settings = settings
	if string(credentials) != "fake-config" {
		return false, errors.New("wrong credentials")
	}
	if address == f.failAddress {
		return false, errors.New("private server payload")
	}
	return true, nil
}

func resolverFixture(t *testing.T) (*ResolverConfigReconciler, *talosv1.ResolverConfig, *fakeResolverApplier) {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		talosv1.AddToScheme, dockyardsv1.AddToScheme, clusterv1.AddToScheme,
		corev1.AddToScheme, coordinationv1.AddToScheme,
	} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	config := &talosv1.ResolverConfig{
		ObjectMeta: metav1.ObjectMeta{Namespace: "org-a", Name: "dns", Generation: 1},
		Spec: talosv1.ResolverConfigSpec{
			ClusterRef:    talosv1.ResolverClusterReference{Name: "cluster-a"},
			Nameservers:   []talosv1.ResolverNameserver{{Address: "10.0.0.53"}, {Address: "2001:db8::53"}},
			SearchDomains: talosv1.ResolverSearchDomains{Domains: []string{"example.com"}, DisableDefault: true},
		},
	}
	objects := []client.Object{
		config,
		&dockyardsv1.Cluster{ObjectMeta: metav1.ObjectMeta{Namespace: "org-a", Name: "cluster-a", UID: "cluster-uid"}},
		&clusterv1.Cluster{ObjectMeta: metav1.ObjectMeta{Namespace: "org-a", Name: "cluster-a"}},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Namespace: "org-a", Name: "cluster-a-talosconfig"},
			Data:       map[string][]byte{"talosconfig": []byte("fake-config")},
		},
	}
	for _, machine := range []struct{ namespace, name, cluster, address string }{
		{"org-a", "control-plane", "cluster-a", "10.0.0.10"},
		{"org-a", "worker", "cluster-a", "10.0.0.11"},
		{"org-a", "other-cluster", "cluster-b", "10.0.1.10"},
		{"org-b", "other-namespace", "cluster-a", "10.0.2.10"},
	} {
		objects = append(objects, &clusterv1.Machine{
			ObjectMeta: metav1.ObjectMeta{Namespace: machine.namespace, Name: machine.name},
			Spec:       clusterv1.MachineSpec{ClusterName: machine.cluster},
			Status: clusterv1.MachineStatus{Addresses: clusterv1.MachineAddresses{
				{Type: clusterv1.MachineInternalIP, Address: machine.address},
			}},
		})
	}
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&talosv1.ResolverConfig{}, &clusterv1.Machine{}).
		WithObjects(objects...).Build()
	applier := &fakeResolverApplier{}
	return &ResolverConfigReconciler{Client: c, APIReader: c, Applier: applier}, config, applier
}

func reconcileResolver(t *testing.T, r *ResolverConfigReconciler, config *talosv1.ResolverConfig, reason string, applied int32) ctrl.Result {
	t.Helper()
	result, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(config)})
	if err != nil {
		t.Fatal(err)
	}
	if err := r.Get(t.Context(), client.ObjectKeyFromObject(config), config); err != nil {
		t.Fatal(err)
	}
	condition := meta.FindStatusCondition(config.Status.Conditions, "Ready")
	if condition == nil || condition.Reason != reason || config.Status.AppliedMachines != applied ||
		config.Status.ObservedGeneration != config.Generation || condition.ObservedGeneration != config.Generation {
		t.Fatalf("unexpected status: %+v", config.Status)
	}
	if reason == "Applied" && condition.Status != metav1.ConditionTrue {
		t.Fatal("successful application not Ready")
	}
	if reason != "Applied" && condition.Status != metav1.ConditionFalse {
		t.Fatal("pending application is Ready")
	}
	return result
}

func TestResolverReconcilesAllClusterMachinesAndRepairsDrift(t *testing.T) {
	r, config, applier := resolverFixture(t)
	result := reconcileResolver(t, r, config, "Applied", 2)
	if result.RequeueAfter != 5*time.Minute || config.Status.TargetedMachines != 2 ||
		!reflect.DeepEqual(applier.calls, []string{"10.0.0.10", "10.0.0.11"}) {
		t.Fatalf("incorrect targets: calls=%v status=%+v", applier.calls, config.Status)
	}
	if owner := metav1.GetControllerOf(config); owner == nil || owner.UID != "cluster-uid" || ptr.Deref(owner.BlockOwnerDeletion, true) {
		t.Fatalf("incorrect cluster ownership: %+v", owner)
	}
	if !applier.settings.DisableDefault || len(applier.settings.Nameservers) != 2 || !reflect.DeepEqual(applier.settings.SearchDomains, []string{"example.com"}) {
		t.Fatalf("incorrect node settings: %+v", applier.settings)
	}
	// Even unchanged generations must contact nodes to repair out-of-band drift.
	reconcileResolver(t, r, config, "Applied", 2)
	if len(applier.calls) != 4 {
		t.Fatal("unchanged generations skipped drift checks")
	}
	config.Spec.Nameservers = []talosv1.ResolverNameserver{{Address: "10.0.0.54"}}
	config.Spec.SearchDomains = talosv1.ResolverSearchDomains{}
	config.Generation++
	if err := r.Update(t.Context(), config); err != nil {
		t.Fatal(err)
	}
	reconcileResolver(t, r, config, "Applied", 2)
	if !reflect.DeepEqual(applier.settings.Nameservers, []string{"10.0.0.54"}) || len(applier.settings.SearchDomains) != 0 || applier.settings.DisableDefault {
		t.Fatal("spec updates were not propagated")
	}
}

func TestResolverPartialFailureAndNewMachines(t *testing.T) {
	r, config, applier := resolverFixture(t)
	applier.failAddress = "10.0.0.10"
	result := reconcileResolver(t, r, config, "ApplicationPending", 1)
	if len(applier.calls) != 2 || result.RequeueAfter != 30*time.Second {
		t.Fatal("failure prevented reconciliation of healthy nodes or retry")
	}
	applier.failAddress = ""
	pending := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{Namespace: config.Namespace, Name: "new-worker"},
		Spec:       clusterv1.MachineSpec{ClusterName: config.Spec.ClusterRef.Name},
	}
	if err := r.Create(t.Context(), pending); err != nil {
		t.Fatal(err)
	}
	reconcileResolver(t, r, config, "ApplicationPending", 2)
	if config.Status.TargetedMachines != 3 {
		t.Fatal("new Machine not targeted")
	}
	pending.Status.Addresses = clusterv1.MachineAddresses{{Type: clusterv1.MachineInternalIP, Address: "10.0.0.12"}}
	if err := r.Status().Update(t.Context(), pending); err != nil {
		t.Fatal(err)
	}
	reconcileResolver(t, r, config, "Applied", 3)
}

func TestResolverGuards(t *testing.T) {
	for _, scenario := range []string{"conflict", "missing cluster", "missing capi", "dockyards paused", "capi paused", "missing secret", "empty secret", "invalid address", "invalid domain", "owner conflict", "machine paused"} {
		t.Run(scenario, func(t *testing.T) {
			r, config, applier := resolverFixture(t)
			reason := ""
			applied := int32(0)
			switch scenario {
			case "conflict":
				other := config.DeepCopy()
				other.Name = "other"
				other.ResourceVersion = ""
				if err := r.Create(t.Context(), other); err != nil {
					t.Fatal(err)
				}
				reason = "ConflictingConfiguration"
			case "missing cluster":
				if err := r.Delete(t.Context(), &dockyardsv1.Cluster{ObjectMeta: metav1.ObjectMeta{Namespace: "org-a", Name: "cluster-a"}}); err != nil {
					t.Fatal(err)
				}
				reason = "ClusterNotFound"
			case "missing capi":
				if err := r.Delete(t.Context(), &clusterv1.Cluster{ObjectMeta: metav1.ObjectMeta{Namespace: "org-a", Name: "cluster-a"}}); err != nil {
					t.Fatal(err)
				}
				reason = "WaitingForCluster"
			case "dockyards paused", "capi paused":
				var cluster client.Object = &dockyardsv1.Cluster{}
				if scenario == "capi paused" {
					cluster = &clusterv1.Cluster{}
				}
				if err := r.Get(t.Context(), client.ObjectKey{Namespace: "org-a", Name: "cluster-a"}, cluster); err != nil {
					t.Fatal(err)
				}
				cluster.SetAnnotations(map[string]string{clusterv1.PausedAnnotation: ""})
				if err := r.Update(t.Context(), cluster); err != nil {
					t.Fatal(err)
				}
				reason = "Paused"
			case "missing secret", "empty secret":
				var secret corev1.Secret
				if err := r.Get(t.Context(), client.ObjectKey{Namespace: "org-a", Name: "cluster-a-talosconfig"}, &secret); err != nil {
					t.Fatal(err)
				}
				if scenario == "missing secret" {
					if err := r.Delete(t.Context(), &secret); err != nil {
						t.Fatal(err)
					}
				} else {
					secret.Data = nil
					if err := r.Update(t.Context(), &secret); err != nil {
						t.Fatal(err)
					}
				}
				reason = "TalosConfigUnavailable"
			case "invalid address", "invalid domain", "owner conflict":
				if scenario == "invalid address" {
					config.Spec.Nameservers[0].Address = "not-an-IP"
					reason = "InvalidConfiguration"
				} else if scenario == "invalid domain" {
					config.Spec.SearchDomains.Domains = []string{"bad..domain"}
					reason = "InvalidConfiguration"
				} else {
					config.OwnerReferences = []metav1.OwnerReference{{
						APIVersion: "dockyards.io/v1alpha3", Kind: "Cluster", Name: "wrong", UID: "wrong", Controller: ptr.To(true),
					}}
					reason = "OwnerConflict"
				}
				if err := r.Update(t.Context(), config); err != nil {
					t.Fatal(err)
				}
			case "machine paused":
				var machine clusterv1.Machine
				if err := r.Get(t.Context(), client.ObjectKey{Namespace: "org-a", Name: "worker"}, &machine); err != nil {
					t.Fatal(err)
				}
				machine.Annotations = map[string]string{clusterv1.PausedAnnotation: ""}
				if err := r.Update(t.Context(), &machine); err != nil {
					t.Fatal(err)
				}
				reason, applied = "ApplicationPending", 1
			}
			reconcileResolver(t, r, config, reason, applied)
			if len(applier.calls) != int(applied) {
				t.Fatalf("guard allowed node writes: %v", applier.calls)
			}
		})
	}
}

func TestResolverEventsAndDeletionRetention(t *testing.T) {
	r, config, applier := resolverFixture(t)
	for _, obj := range []client.Object{
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "org-a", Name: "cluster-a-talosconfig"}},
		&clusterv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: "org-a"}, Spec: clusterv1.MachineSpec{ClusterName: "cluster-a"}},
		&clusterv1.Cluster{ObjectMeta: metav1.ObjectMeta{Namespace: "org-a", Name: "cluster-a"}},
		&dockyardsv1.Cluster{ObjectMeta: metav1.ObjectMeta{Namespace: "org-a", Name: "cluster-a"}},
		&talosv1.ResolverConfig{ObjectMeta: metav1.ObjectMeta{Namespace: "org-a", Name: "peer"}, Spec: config.Spec},
	} {
		if reqs := r.resolverRelatedConfigs(t.Context(), obj); len(reqs) != 1 || reqs[0].NamespacedName != client.ObjectKeyFromObject(config) {
			t.Fatalf("event for %T not mapped: %v", obj, reqs)
		}
		obj.SetNamespace("org-b")
		if reqs := r.resolverRelatedConfigs(t.Context(), obj); len(reqs) != 0 {
			t.Fatalf("cross-namespace event mapped: %v", reqs)
		}
	}
	if err := r.Delete(t.Context(), config); err != nil {
		t.Fatal(err)
	}
	if _, err := r.Reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(config)}); err != nil || len(applier.calls) != 0 {
		t.Fatalf("deletion changed node DNS: calls=%v err=%v", applier.calls, err)
	}
}
