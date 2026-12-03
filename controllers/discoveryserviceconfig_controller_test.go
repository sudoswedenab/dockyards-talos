// Copyright 2026 Sudo Sweden AB
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"strings"
	"testing"
	"time"

	dockyardsv1 "github.com/sudoswedenab/dockyards-backend/api/v1alpha3"
	talosv1 "github.com/sudoswedenab/dockyards-talos/api/v1alpha1"
	"github.com/sudoswedenab/dockyards-talos/internal/discoveryservice"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type fakeDiscoveryApplier struct {
	fakeRegistryApplier
	services []discoveryservice.Service
}

func (a *fakeDiscoveryApplier) EnsureService(_ context.Context, address string, config []byte, service discoveryservice.Service) (bool, error) {
	a.services = append(a.services, service)

	return a.record(registryCall{address: address, talosConfig: string(config)})
}

type discoveryFixture struct {
	*registryFixture
	controller *DiscoveryServiceConfigReconciler
	applier    *fakeDiscoveryApplier
}

func newDiscoveryFixture(t *testing.T, selector metav1.LabelSelector) *discoveryFixture {
	t.Helper()
	base := newRegistryFixture(t, "mirror", selector)
	config := &talosv1.DiscoveryServiceConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "config", Namespace: "org-a", Generation: 1},
		Spec: talosv1.DiscoveryServiceConfigSpec{
			MachineSelector: selector, Name: "primary", Endpoint: "https://discovery.example/",
		},
	}
	if err := base.Create(t.Context(), config); err != nil {
		t.Fatal(err)
	}
	applier := &fakeDiscoveryApplier{}

	return &discoveryFixture{
		registryFixture: base, applier: applier,
		controller: &DiscoveryServiceConfigReconciler{Client: base.Client, APIReader: base.Client, Applier: applier},
	}
}

func (f *discoveryFixture) run(t *testing.T, targeted, applied int32, reason string) *talosv1.DiscoveryServiceConfig {
	t.Helper()
	result, err := f.controller.Reconcile(t.Context(), f.request)
	if err != nil {
		t.Fatal(err)
	}
	delay := 30 * time.Second
	if reason == "Applied" {
		delay = 5 * time.Minute
	}
	if result.RequeueAfter != delay {
		t.Fatalf("unexpected retry delay: %v", result.RequeueAfter)
	}
	var config talosv1.DiscoveryServiceConfig
	if err := f.Get(t.Context(), f.request.NamespacedName, &config); err != nil {
		t.Fatal(err)
	}
	condition := meta.FindStatusCondition(config.Status.Conditions, "Ready")
	if config.Status.TargetedMachines != targeted || config.Status.AppliedMachines != applied ||
		config.Status.ObservedGeneration != config.Generation || condition == nil || condition.Reason != reason ||
		meta.IsStatusConditionTrue(config.Status.Conditions, "Ready") != (reason == "Applied") {
		t.Fatalf("unexpected status: %+v", config.Status)
	}
	if strings.Contains(condition.Message, "SUPER-SECRET") {
		t.Fatal("status leaked configuration")
	}
	if len(config.OwnerReferences) != 0 || len(config.Finalizers) != 0 {
		t.Fatal("configuration acquired an owner or cleanup finalizer")
	}

	return &config
}

func TestDiscoverySelectionAndCredentials(t *testing.T) {
	for _, tc := range []struct {
		name     string
		selector metav1.LabelSelector
		want     int32
	}{
		{name: "namespace", want: 3},
		{name: "cluster", selector: clusterSelector("production"), want: 2},
		{name: "pool", selector: metav1.LabelSelector{MatchLabels: map[string]string{testPoolLabel: "workers"}}, want: 2},
		{name: "expressions", selector: metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{
			{Key: testClusterLabel, Operator: metav1.LabelSelectorOpIn, Values: []string{"staging"}},
		}}, want: 1},
		{name: "no match", selector: clusterSelector("missing")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDiscoveryFixture(t, tc.selector)
			f.applier.beforeCall = func() {
				var leases coordinationv1.LeaseList
				if err := f.List(t.Context(), &leases); err != nil {
					t.Fatal(err)
				}
				held := 0
				for _, lease := range leases.Items {
					if len(lease.OwnerReferences) != 1 || lease.OwnerReferences[0].Kind != dockyardsv1.NodeKind {
						t.Fatal("lease must belong to the Dockyards Node")
					}
					if lease.Spec.HolderIdentity != nil && *lease.Spec.HolderIdentity != "" {
						held++
					}
				}
				if held != 1 {
					t.Fatal("application must hold exactly one shared node lock")
				}
			}
			reason := "Applied"
			if tc.want == 0 {
				reason = "WaitingForMachines"
			}
			f.run(t, tc.want, tc.want, reason)
			if len(f.applier.calls) != int(tc.want) {
				t.Fatalf("unexpected calls: %+v", f.applier.calls)
			}
			for i, call := range f.applier.calls {
				expected := "production-credentials"
				if call.address == "10.0.0.3" {
					expected = "staging-credentials"
				}
				if call.talosConfig != expected || f.applier.services[i] != (discoveryservice.Service{Name: "primary", Endpoint: "https://discovery.example/"}) {
					t.Fatalf("wrong credentials or service: %+v", call)
				}
			}
		})
	}
}

func TestDiscoveryConflict(t *testing.T) {
	for _, tc := range []struct {
		name, namespace, service string
		want                     int32
		reason                   string
	}{
		{name: "same service", namespace: "org-a", service: "primary", want: 1, reason: "ConflictingConfiguration"},
		{name: "different service", namespace: "org-a", service: "secondary", want: 3, reason: "Applied"},
		{name: "different namespace", namespace: "org-b", service: "primary", want: 3, reason: "Applied"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newDiscoveryFixture(t, metav1.LabelSelector{})
			peer := &talosv1.DiscoveryServiceConfig{
				ObjectMeta: metav1.ObjectMeta{Name: "peer", Namespace: tc.namespace},
				Spec: talosv1.DiscoveryServiceConfigSpec{
					MachineSelector: clusterSelector("production"), Name: tc.service, Endpoint: "https://other.example",
				},
			}
			if err := f.Create(t.Context(), peer); err != nil {
				t.Fatal(err)
			}
			f.run(t, 3, tc.want, tc.reason)
			if len(f.applier.calls) != int(tc.want) {
				t.Fatal("conflicting Nodes were modified")
			}
			if err := f.Delete(t.Context(), peer); err != nil {
				t.Fatal(err)
			}
			f.run(t, 3, 3, "Applied")
		})
	}
}

func TestDiscoveryPendingNodes(t *testing.T) {
	for _, name := range []string{"apply failure", "no address", "no cluster label", "missing secret", "paused node", "paused cluster"} {
		t.Run(name, func(t *testing.T) {
			f := newDiscoveryFixture(t, clusterSelector("production"))
			switch name {
			case "apply failure":
				f.applier.failAddress = "10.0.0.2"
			case "no address":
				node := &dockyardsv1.Node{}
				if err := f.Get(t.Context(), client.ObjectKey{Namespace: "org-a", Name: "worker-infra"}, node); err != nil {
					t.Fatal(err)
				}
				node.Status.Addresses = nil
				if err := f.Status().Update(t.Context(), node); err != nil {
					t.Fatal(err)
				}
			case "no cluster label":
				// Select by pool so losing the cluster label does not deselect.
				config := &talosv1.DiscoveryServiceConfig{ObjectMeta: metav1.ObjectMeta{Namespace: "org-a", Name: "config"}}
				f.mutate(t, config, func() {
					config.Spec.MachineSelector = metav1.LabelSelector{MatchLabels: map[string]string{testPoolLabel: "workers"}}
				})
				node := &dockyardsv1.Node{ObjectMeta: metav1.ObjectMeta{Namespace: "org-a", Name: "worker-infra"}}
				f.mutate(t, node, func() { delete(node.Labels, testClusterLabel) })
			case "missing secret":
				if err := f.Delete(t.Context(), &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: "org-a", Name: "production-talosconfig"}}); err != nil {
					t.Fatal(err)
				}
			case "paused node":
				node := &dockyardsv1.Node{ObjectMeta: metav1.ObjectMeta{Namespace: "org-a", Name: "worker-infra"}}
				f.mutate(t, node, func() { node.Annotations = map[string]string{clusterv1.PausedAnnotation: ""} })
			case "paused cluster":
				cluster := &dockyardsv1.Cluster{ObjectMeta: metav1.ObjectMeta{Namespace: "org-a", Name: "production"}}
				f.mutate(t, cluster, func() { cluster.Annotations = map[string]string{clusterv1.PausedAnnotation: ""} })
			}
			want := int32(1)
			if name == "missing secret" || name == "paused cluster" {
				want = 0
			}
			f.run(t, 2, want, "ApplicationPending")
		})
	}
}

func TestDiscoveryUpdatesEventsAndRetention(t *testing.T) {
	f := newDiscoveryFixture(t, clusterSelector("production"))
	config := f.run(t, 2, 2, "Applied")
	config.Spec.Endpoint = "http://new.example:8080"
	config.Spec.MachineSelector = clusterSelector("staging")
	config.Generation++
	if err := f.Update(t.Context(), config); err != nil {
		t.Fatal(err)
	}
	f.applier.calls = nil
	f.run(t, 1, 1, "Applied")
	if len(f.applier.calls) != 1 || f.applier.calls[0].address != "10.0.0.3" ||
		f.applier.services[len(f.applier.services)-1].Endpoint != config.Spec.Endpoint {
		t.Fatal("selector or endpoint update was not applied")
	}
	for _, obj := range []client.Object{
		&dockyardsv1.Node{}, &dockyardsv1.Cluster{}, &corev1.Secret{}, &talosv1.DiscoveryServiceConfig{},
	} {
		obj.SetNamespace("org-a")
		requests := f.controller.relatedConfigs(t.Context(), obj)
		if len(requests) != 1 || requests[0] != f.request {
			t.Fatalf("dependency event not mapped: %T: %v", obj, requests)
		}
		obj.SetNamespace("org-b")
		if requests := f.controller.relatedConfigs(t.Context(), obj); len(requests) != 0 {
			t.Fatal("cross-namespace event mapping")
		}
	}
	if err := f.Delete(t.Context(), config); err != nil {
		t.Fatal(err)
	}
	f.applier.calls = nil
	if _, err := f.controller.Reconcile(t.Context(), f.request); err != nil {
		t.Fatal(err)
	}
	if len(f.applier.calls) != 0 {
		t.Fatal("deletion modified Nodes")
	}
}

func TestDiscoveryInvalidConfiguration(t *testing.T) {
	for _, name := range []string{"endpoint", "name", "selector"} {
		t.Run(name, func(t *testing.T) {
			f := newDiscoveryFixture(t, metav1.LabelSelector{})
			config := &talosv1.DiscoveryServiceConfig{ObjectMeta: metav1.ObjectMeta{Namespace: "org-a", Name: "config"}}
			f.mutate(t, config, func() {
				switch name {
				case "endpoint":
					config.Spec.Endpoint = "https://user:SUPER-SECRET@example.com"
				case "name":
					config.Spec.Name = ""
				case "selector":
					config.Spec.MachineSelector.MatchExpressions = []metav1.LabelSelectorRequirement{{Key: "pool", Operator: "Invalid"}}
				}
			})
			f.run(t, 0, 0, "InvalidConfiguration")
			if len(f.applier.calls) != 0 {
				t.Fatal("invalid configuration modified Nodes")
			}
		})
	}
}
