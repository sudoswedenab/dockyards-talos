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
	talosv1 "github.com/sudoswedenab/dockyards-talos/api/v1alpha1"
	"github.com/sudoswedenab/dockyards-talos/internal/registryauth"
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

const (
	testClusterLabel = "dockyards.io/cluster-name"
	testPoolLabel    = "dockyards.io/node-pool-name"
)

type registryCall struct {
	address, registry, talosConfig string
	credentials                    registryauth.Credentials
	mirror                         registrymirror.Mirror
}

type fakeRegistryApplier struct {
	calls       []registryCall
	failAddress string
	beforeCall  func()
}

func (a *fakeRegistryApplier) record(call registryCall) (bool, error) {
	if a.beforeCall != nil {
		a.beforeCall()
	}
	a.calls = append(a.calls, call)
	if call.address == a.failAddress {
		return false, errors.New("server error containing SUPER-SECRET")
	}

	return true, nil
}

func (a *fakeRegistryApplier) EnsureAuth(_ context.Context, address string, config []byte, registry string, credentials registryauth.Credentials) (bool, error) {
	return a.record(registryCall{address: address, talosConfig: string(config), registry: registry, credentials: credentials})
}

func (a *fakeRegistryApplier) EnsureMirror(_ context.Context, address string, config []byte, registry string, mirror registrymirror.Mirror) (bool, error) {
	return a.record(registryCall{address: address, talosConfig: string(config), registry: registry, mirror: mirror})
}

// Exercise both reconcilers against the same selection, failure and event cases.
type registryFixture struct {
	client.Client
	kind      string
	applier   *fakeRegistryApplier
	request   ctrl.Request
	reconcile func(context.Context, ctrl.Request) (ctrl.Result, error)
	related   func(context.Context, client.Object) []ctrl.Request
}

func newRegistryConfig(kind, name, namespace, url string, selector metav1.LabelSelector) client.Object {
	metadata := metav1.ObjectMeta{Name: name, Namespace: namespace, Generation: 1}
	if kind == "auth" {
		return &talosv1.RegistryAuthConfig{
			ObjectMeta: metadata,
			Spec: talosv1.RegistryAuthConfigSpec{
				MachineSelector: selector, URL: url,
				SecretRef: talosv1.RegistryAuthLocalReference{Name: "credentials"},
			},
		}
	}

	return &talosv1.RegistryMirrorConfig{
		ObjectMeta: metadata,
		Spec: talosv1.RegistryMirrorConfigSpec{
			MachineSelector: selector, URL: url, SkipFallback: true,
			Endpoints: []talosv1.RegistryMirrorEndpoint{
				{URL: "https://mirror.example/v2/docker", OverridePath: true},
				{URL: "https://backup.example"},
			},
		},
	}
}

func newRegistryFixture(t *testing.T, kind string, selector metav1.LabelSelector) *registryFixture {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{
		// Deliberately omit the CAPI scheme: registry reconciliation must work
		// without CAPI Machines or Clusters being registered or installed.
		corev1.AddToScheme, coordinationv1.AddToScheme,
		dockyardsv1.AddToScheme, talosv1.AddToScheme,
	} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	objects := []client.Object{
		newRegistryConfig(kind, "config", "org-a", "oci://docker.io", selector),
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "credentials", Namespace: "org-a", UID: "secret-uid"},
			Data:       map[string][]byte{"username": []byte("robot"), "password": []byte("SUPER-SECRET")},
		},
	}
	for _, cluster := range []string{"production", "staging"} {
		objects = append(objects,
			&dockyardsv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: cluster, Namespace: "org-a"}},
			&corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: cluster + "-talosconfig", Namespace: "org-a"},
				Data:       map[string][]byte{"talosconfig": []byte(cluster + "-credentials")},
			},
		)
	}
	for i, name := range []string{"controlplane", "worker", "staging-worker", "other-org"} {
		namespace, cluster, pool := "org-a", "production", "workers"
		if i == 0 {
			pool = "controlplane"
		}
		if i == 2 {
			cluster = "staging"
		}
		if i == 3 {
			namespace = "org-b"
		}
		node := &dockyardsv1.Node{
			ObjectMeta: metav1.ObjectMeta{
				Name: name + "-infra", Namespace: namespace, UID: types.UID(name + "-node-uid"),
				Labels: map[string]string{testClusterLabel: cluster, testPoolLabel: pool},
			},
			Status: dockyardsv1.NodeStatus{Addresses: []string{
				[]string{"10.0.0.1", "10.0.0.2", "10.0.0.3", "10.0.0.4"}[i],
			}},
		}
		objects = append(objects, node)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&talosv1.RegistryAuthConfig{}, &talosv1.RegistryMirrorConfig{}, &talosv1.DiscoveryServiceConfig{}, &dockyardsv1.Node{}).
		WithObjects(objects...).Build()
	applier := &fakeRegistryApplier{}
	f := &registryFixture{
		Client: c, kind: kind, applier: applier,
		request: ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "org-a", Name: "config"}},
	}
	if kind == "auth" {
		r := &RegistryAuthConfigReconciler{Client: c, APIReader: c, Applier: applier}
		f.reconcile, f.related = r.Reconcile, r.relatedConfigs
	} else {
		r := &RegistryMirrorConfigReconciler{Client: c, APIReader: c, Applier: applier}
		f.reconcile, f.related = r.Reconcile, r.relatedConfigs
	}

	return f
}

func (f *registryFixture) config(t *testing.T) client.Object {
	t.Helper()
	obj := newRegistryConfig(f.kind, "config", "org-a", "", metav1.LabelSelector{})
	if err := f.Get(t.Context(), f.request.NamespacedName, obj); err != nil {
		t.Fatal(err)
	}

	return obj
}

func (f *registryFixture) run(t *testing.T, targeted, applied int32, reason string) {
	t.Helper()
	result, err := f.reconcile(t.Context(), f.request)
	if err != nil || result.RequeueAfter == 0 {
		t.Fatalf("reconcile: result=%+v err=%v", result, err)
	}
	obj := f.config(t)
	var conditions []metav1.Condition
	var observed, actualTargeted, actualApplied int64
	switch config := obj.(type) {
	case *talosv1.RegistryAuthConfig:
		conditions = config.Status.Conditions
		observed, actualTargeted, actualApplied = config.Status.ObservedGeneration, int64(config.Status.TargetedMachines), int64(config.Status.AppliedMachines)
	case *talosv1.RegistryMirrorConfig:
		conditions = config.Status.Conditions
		observed, actualTargeted, actualApplied = config.Status.ObservedGeneration, int64(config.Status.TargetedMachines), int64(config.Status.AppliedMachines)
	}
	condition := meta.FindStatusCondition(conditions, "Ready")
	if actualTargeted != int64(targeted) || actualApplied != int64(applied) ||
		observed != obj.GetGeneration() || condition == nil || condition.Reason != reason ||
		meta.IsStatusConditionTrue(conditions, "Ready") != (reason == "Applied") {
		t.Fatalf("unexpected status: target=%d applied=%d observed=%d conditions=%+v", actualTargeted, actualApplied, observed, conditions)
	}
	if strings.Contains(condition.Message, "SUPER-SECRET") {
		t.Fatal("status exposed credentials")
	}
	if len(obj.GetOwnerReferences()) != 0 {
		t.Fatal("namespace-scoped config must not acquire a cluster owner")
	}
}

func (f *registryFixture) mutate(t *testing.T, obj client.Object, change func()) {
	t.Helper()
	if err := f.Get(t.Context(), client.ObjectKeyFromObject(obj), obj); err != nil {
		t.Fatal(err)
	}
	change()
	if err := f.Update(t.Context(), obj); err != nil {
		t.Fatal(err)
	}
}

func clusterSelector(cluster string) metav1.LabelSelector {
	return metav1.LabelSelector{MatchLabels: map[string]string{testClusterLabel: cluster}}
}

func TestRegistrySelectionAndClusterCredentials(t *testing.T) {
	for _, kind := range []string{"auth", "mirror"} {
		for _, name := range []string{"namespace", "cluster", "pool", "expressions", "no match"} {
			t.Run(kind+"/"+name, func(t *testing.T) {
				selector := metav1.LabelSelector{}
				want := 3
				switch name {
				case "cluster":
					selector = clusterSelector("production")
					want = 2
				case "pool":
					selector.MatchLabels = map[string]string{testPoolLabel: "workers"}
					want = 2
				case "expressions":
					selector.MatchExpressions = []metav1.LabelSelectorRequirement{{
						Key: testPoolLabel, Operator: metav1.LabelSelectorOpNotIn, Values: []string{"workers"},
					}}
					want = 1
				case "no match":
					selector = clusterSelector("absent")
					want = 0
				}
				f := newRegistryFixture(t, kind, selector)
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
				if want == 0 {
					reason = "WaitingForMachines"
				}
				f.run(t, int32(want), int32(want), reason)
				if len(f.applier.calls) != want {
					t.Fatalf("unexpected calls: %+v", f.applier.calls)
				}
				for _, call := range f.applier.calls {
					expectedConfig := "production-credentials"
					if call.address == "10.0.0.3" {
						expectedConfig = "staging-credentials"
					}
					if call.talosConfig != expectedConfig || call.registry != "docker.io" {
						t.Fatalf("wrong cluster credentials or registry key: %+v", call)
					}
					if kind == "auth" && call.credentials.Password != "SUPER-SECRET" {
						t.Fatal("credentials not forwarded")
					}
					if kind == "mirror" && (!call.mirror.SkipFallback || len(call.mirror.Endpoints) != 2 ||
						!call.mirror.Endpoints[0].OverridePath || call.mirror.Endpoints[0].URL != "https://mirror.example/v2/docker") {
						t.Fatal("mirror settings not forwarded")
					}
				}
				var node dockyardsv1.Node
				if err := f.Get(t.Context(), client.ObjectKey{Namespace: "org-a", Name: "worker-infra"}, &node); err != nil {
					t.Fatal(err)
				}
				if len(node.Annotations) != 0 || !reflect.DeepEqual(node.Status.Addresses, []string{"10.0.0.2"}) {
					t.Fatal("controller mutated Node metadata or addresses")
				}
			})
		}
	}
}

func TestRegistryURLSchemes(t *testing.T) {
	for _, kind := range []string{"auth", "mirror"} {
		for _, scheme := range []string{"oci", "docker", "https"} {
			t.Run(kind+"/"+scheme, func(t *testing.T) {
				f := newRegistryFixture(t, kind, clusterSelector("production"))
				obj := f.config(t)
				switch config := obj.(type) {
				case *talosv1.RegistryAuthConfig:
					config.Spec.URL = scheme + "://DOCKER.IO"
				case *talosv1.RegistryMirrorConfig:
					config.Spec.URL = scheme + "://DOCKER.IO"
				}
				if err := f.Update(t.Context(), obj); err != nil {
					t.Fatal(err)
				}
				f.run(t, 2, 2, "Applied")
				for _, call := range f.applier.calls {
					if call.registry != "docker.io" {
						t.Fatalf("scheme was not normalized: %+v", call)
					}
				}
				for _, peerScheme := range []string{"oci", "docker", "https"} {
					peer := newRegistryConfig(kind, "peer", "org-a", peerScheme+"://docker.io", clusterSelector("production"))
					if err := f.Create(t.Context(), peer); err != nil {
						t.Fatal(err)
					}
					f.applier.calls = nil
					f.run(t, 2, 0, "ConflictingConfiguration")
					if len(f.applier.calls) != 0 {
						t.Fatalf("conflicting registry schemes %s/%s were applied", scheme, peerScheme)
					}
					if err := f.Delete(t.Context(), peer); err != nil {
						t.Fatal(err)
					}
				}
			})
		}
	}
}

func TestRegistryOverlappingSelectors(t *testing.T) {
	for _, kind := range []string{"auth", "mirror"} {
		for _, name := range []string{"overlap", "disjoint", "different registry", "other namespace", "wildcard"} {
			if name == "wildcard" && kind == "auth" {
				continue
			}
			t.Run(kind+"/"+name, func(t *testing.T) {
				f := newRegistryFixture(t, kind, clusterSelector("production"))
				selector := metav1.LabelSelector{MatchLabels: map[string]string{testPoolLabel: "workers"}}
				url, namespace := "oci://DOCKER.IO", "org-a"
				switch name {
				case "disjoint":
					selector = clusterSelector("staging")
				case "different registry":
					url = "oci://ghcr.io"
				case "other namespace":
					namespace = "org-b"
				case "wildcard":
					url = "oci://*"
				}
				peer := newRegistryConfig(kind, "peer", namespace, url, selector)
				if err := f.Create(t.Context(), peer); err != nil {
					t.Fatal(err)
				}
				if name != "overlap" {
					f.run(t, 2, 2, "Applied")
					return
				}
				f.run(t, 2, 1, "ConflictingConfiguration")
				if len(f.applier.calls) != 1 || f.applier.calls[0].address != "10.0.0.1" {
					t.Fatal("conflicting Node was modified or non-conflicting Node was skipped")
				}
				if err := f.Delete(t.Context(), peer); err != nil {
					t.Fatal(err)
				}
				f.applier.calls = nil
				f.run(t, 2, 2, "Applied")
			})
		}
	}
}

func TestRegistryDependencyFailuresAndRecovery(t *testing.T) {
	for _, kind := range []string{"auth", "mirror"} {
		for _, name := range []string{
			"apply error", "missing IP", "invalid IP", "missing cluster label",
			"paused node", "paused dockyards cluster", "deleting cluster",
			"missing cluster", "missing talosconfig", "empty talosconfig",
			"deleting node",
		} {
			t.Run(kind+"/"+name, func(t *testing.T) {
				f := newRegistryFixture(t, kind, metav1.LabelSelector{})
				node := &dockyardsv1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-infra", Namespace: "org-a"}}
				dockCluster := &dockyardsv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "production", Namespace: "org-a"}}
				secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "production-talosconfig", Namespace: "org-a"}}
				targeted, applied := int32(3), int32(2)
				switch name {
				case "apply error":
					f.applier.failAddress = "10.0.0.2"
				case "missing IP", "invalid IP":
					if err := f.Get(t.Context(), client.ObjectKeyFromObject(node), node); err != nil {
						t.Fatal(err)
					}
					node.Status.Addresses = nil
					if name == "invalid IP" {
						node.Status.Addresses = []string{"", "not-an-ip", "https://10.0.0.2", "10.0.0.2:50000"}
					}
					if err := f.Status().Update(t.Context(), node); err != nil {
						t.Fatal(err)
					}
				case "missing cluster label":
					f.mutate(t, node, func() { delete(node.Labels, dockyardsv1.LabelClusterName) })
				case "paused node":
					f.mutate(t, node, func() { node.Annotations = map[string]string{clusterv1.PausedAnnotation: ""} })
				case "paused dockyards cluster":
					f.mutate(t, dockCluster, func() { dockCluster.Annotations = map[string]string{clusterv1.PausedAnnotation: ""} })
					applied = 1
				case "deleting cluster":
					f.mutate(t, dockCluster, func() { dockCluster.Finalizers = []string{"test"} })
					if err := f.Delete(t.Context(), dockCluster); err != nil {
						t.Fatal(err)
					}
					applied = 1
				case "missing cluster":
					if err := f.Delete(t.Context(), dockCluster); err != nil {
						t.Fatal(err)
					}
					applied = 1
				case "missing talosconfig":
					if err := f.Delete(t.Context(), secret); err != nil {
						t.Fatal(err)
					}
					applied = 1
				case "empty talosconfig":
					f.mutate(t, secret, func() { secret.Data = nil })
					applied = 1
				case "deleting node":
					f.mutate(t, node, func() { node.Finalizers = []string{"test"} })
					if err := f.Delete(t.Context(), node); err != nil {
						t.Fatal(err)
					}
					targeted = 2
				}
				reason := "ApplicationPending"
				if targeted == applied {
					reason = "Applied"
				}
				f.run(t, targeted, applied, reason)
				// Failure in production must not prevent staging from being applied.
				found := false
				for _, call := range f.applier.calls {
					found = found || call.address == "10.0.0.3"
				}
				if !found {
					t.Fatal("failure in one cluster blocked an independent cluster")
				}
				if name == "apply error" {
					f.applier.failAddress = ""
					f.run(t, 3, 3, "Applied")
				}
				if name == "missing IP" || name == "invalid IP" {
					node.Status.Addresses = []string{"10.0.0.2"}
					if err := f.Status().Update(t.Context(), node); err != nil {
						t.Fatal(err)
					}
					f.run(t, 3, 3, "Applied")
				}
			})
		}
	}
}

func TestRegistryRelabelingAndNewNodes(t *testing.T) {
	for _, kind := range []string{"auth", "mirror"} {
		t.Run(kind, func(t *testing.T) {
			f := newRegistryFixture(t, kind, clusterSelector("production"))
			f.run(t, 2, 2, "Applied")
			node := &dockyardsv1.Node{ObjectMeta: metav1.ObjectMeta{Name: "worker-infra", Namespace: "org-a"}}
			f.mutate(t, node, func() { node.Labels[testClusterLabel] = "staging" })
			f.applier.calls = nil
			f.run(t, 1, 1, "Applied")
			if len(f.applier.calls) != 1 || f.applier.calls[0].address != "10.0.0.1" {
				t.Fatal("deselected node was modified")
			}
			newNode := &dockyardsv1.Node{ObjectMeta: metav1.ObjectMeta{
				Name: "new-worker", Namespace: "org-a", UID: "new-worker-uid",
				Labels: map[string]string{testClusterLabel: "production"},
			}}
			if err := f.Create(t.Context(), newNode); err != nil {
				t.Fatal(err)
			}
			f.run(t, 2, 1, "ApplicationPending")
			newNode.Status.Addresses = []string{"10.0.0.5"}
			if err := f.Status().Update(t.Context(), newNode); err != nil {
				t.Fatal(err)
			}
			f.run(t, 2, 2, "Applied")
			obj := f.config(t)
			switch config := obj.(type) {
			case *talosv1.RegistryAuthConfig:
				config.Spec.MachineSelector = metav1.LabelSelector{}
			case *talosv1.RegistryMirrorConfig:
				config.Spec.MachineSelector = metav1.LabelSelector{}
			}
			obj.SetGeneration(obj.GetGeneration() + 1)
			if err := f.Update(t.Context(), obj); err != nil {
				t.Fatal(err)
			}
			f.run(t, 4, 4, "Applied")
		})
	}
}

func TestRegistryNodeAddresses(t *testing.T) {
	for _, kind := range []string{"auth", "mirror"} {
		for _, tc := range []struct {
			name      string
			addresses []string
			want      string
		}{
			{name: "IPv4", addresses: []string{"10.0.0.20"}, want: "10.0.0.20"},
			{name: "IPv6", addresses: []string{"2001:db8::20"}, want: "2001:db8::20"},
			{name: "skip invalid", addresses: []string{"", "not-an-ip", "10.0.0.20"}, want: "10.0.0.20"},
			{name: "first valid", addresses: []string{"2001:db8::20", "10.0.0.20"}, want: "2001:db8::20"},
		} {
			t.Run(kind+"/"+tc.name, func(t *testing.T) {
				f := newRegistryFixture(t, kind, metav1.LabelSelector{MatchLabels: map[string]string{testPoolLabel: "controlplane"}})
				node := &dockyardsv1.Node{}
				if err := f.Get(t.Context(), client.ObjectKey{Namespace: "org-a", Name: "controlplane-infra"}, node); err != nil {
					t.Fatal(err)
				}
				node.Status.Addresses = tc.addresses
				if err := f.Status().Update(t.Context(), node); err != nil {
					t.Fatal(err)
				}
				f.run(t, 1, 1, "Applied")
				if len(f.applier.calls) != 1 || f.applier.calls[0].address != tc.want {
					t.Fatalf("did not use the first valid Node IP: %+v", f.applier.calls)
				}
				// A later status update must change the address used on retry.
				node.Status.Addresses = []string{"10.0.0.21"}
				if err := f.Status().Update(t.Context(), node); err != nil {
					t.Fatal(err)
				}
				f.applier.calls = nil
				f.run(t, 1, 1, "Applied")
				if len(f.applier.calls) != 1 || f.applier.calls[0].address != "10.0.0.21" {
					t.Fatal("used a stale Node address")
				}
			})
		}
	}
}

func TestRegistryEventsAndDeletion(t *testing.T) {
	for _, kind := range []string{"auth", "mirror"} {
		t.Run(kind, func(t *testing.T) {
			f := newRegistryFixture(t, kind, metav1.LabelSelector{})
			for _, obj := range []client.Object{
				&dockyardsv1.Node{ObjectMeta: metav1.ObjectMeta{Name: "relabelled", Namespace: "org-a"}},
				&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "credentials", Namespace: "org-a"}},
				&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "staging-talosconfig", Namespace: "org-a"}},
				&dockyardsv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "staging", Namespace: "org-a"}},
				newRegistryConfig(kind, "peer", "org-a", "oci://docker.io", clusterSelector("other")),
			} {
				if got := f.related(t.Context(), obj); !reflect.DeepEqual(got, []ctrl.Request{f.request}) {
					t.Fatalf("event not enqueued for %T: %+v", obj, got)
				}
				obj.SetNamespace("org-b")
				if len(f.related(t.Context(), obj)) != 0 {
					t.Fatal("event crossed namespace boundary")
				}
			}
			obj := f.config(t)
			obj.SetFinalizers([]string{"test"})
			if err := f.Update(t.Context(), obj); err != nil {
				t.Fatal(err)
			}
			if err := f.Delete(t.Context(), obj); err != nil {
				t.Fatal(err)
			}
			if _, err := f.reconcile(t.Context(), f.request); err != nil || len(f.applier.calls) != 0 {
				t.Fatalf("deletion contacted nodes: %v", err)
			}
			if _, err := f.reconcile(t.Context(), ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "org-a", Name: "absent"}}); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestRegistryInputValidationAndUpdates(t *testing.T) {
	for _, kind := range []string{"auth", "mirror"} {
		for _, name := range []string{"URL", "selector", "rotation", "invalid credentials", "missing credentials", "invalid endpoint", "mirror update"} {
			if (kind == "mirror" && strings.Contains(name, "credentials")) || (kind == "mirror" && name == "rotation") ||
				(kind == "auth" && (name == "invalid endpoint" || name == "mirror update")) {
				continue
			}
			t.Run(kind+"/"+name, func(t *testing.T) {
				f := newRegistryFixture(t, kind, metav1.LabelSelector{})
				if name == "rotation" || name == "mirror update" {
					f.run(t, 3, 3, "Applied")
					f.applier.calls = nil
					f.applier.beforeCall = func() {
						obj := f.config(t)
						var conditions []metav1.Condition
						switch config := obj.(type) {
						case *talosv1.RegistryAuthConfig:
							conditions = config.Status.Conditions
							if config.Status.CredentialsSecretResourceVersion == "" {
								t.Fatal("credential revision was not published")
							}
						case *talosv1.RegistryMirrorConfig:
							conditions = config.Status.Conditions
						}
						condition := meta.FindStatusCondition(conditions, "Ready")
						if condition == nil || condition.Status != metav1.ConditionFalse || condition.Reason != "Reconciling" {
							t.Fatal("stale Ready remained visible while applying new inputs")
						}
					}
				}
				obj := f.config(t)
				badSelector := metav1.LabelSelector{MatchExpressions: []metav1.LabelSelectorRequirement{{Key: "test", Operator: "bad"}}}
				switch config := obj.(type) {
				case *talosv1.RegistryAuthConfig:
					if name == "URL" {
						config.Spec.URL = "oci://user:SUPER-SECRET@registry.example"
					}
					if name == "selector" {
						config.Spec.MachineSelector = badSelector
					}
				case *talosv1.RegistryMirrorConfig:
					switch name {
					case "URL":
						config.Spec.URL = "http://docker.io"
					case "selector":
						config.Spec.MachineSelector = badSelector
					case "invalid endpoint":
						config.Spec.Endpoints[0].URL = "https://user:SUPER-SECRET@mirror.example"
					case "mirror update":
						config.Spec.Endpoints = []talosv1.RegistryMirrorEndpoint{{URL: "https://new.example"}}
						config.Spec.SkipFallback = false
						config.Generation++
					}
				}
				if err := f.Update(t.Context(), obj); err != nil {
					t.Fatal(err)
				}
				if strings.Contains(name, "credentials") || name == "rotation" {
					secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "credentials", Namespace: "org-a"}}
					if name == "missing credentials" {
						if err := f.Delete(t.Context(), secret); err != nil {
							t.Fatal(err)
						}
					} else {
						f.mutate(t, secret, func() {
							if name == "rotation" {
								secret.Data = map[string][]byte{"identityToken": []byte("ROTATED")}
							} else {
								secret.Data = map[string][]byte{"password": []byte("SUPER-SECRET")}
							}
						})
					}
				}
				switch name {
				case "URL", "selector":
					f.run(t, 0, 0, "InvalidConfiguration")
				case "invalid endpoint":
					f.run(t, 0, 0, "InvalidConfiguration")
				case "missing credentials":
					f.run(t, 3, 0, "CredentialsUnavailable")
				case "invalid credentials":
					f.run(t, 3, 0, "InvalidCredentials")
				default:
					f.run(t, 3, 3, "Applied")
				}
				for _, call := range f.applier.calls {
					if name == "rotation" && (call.credentials.IdentityToken != "ROTATED" || call.credentials.Password != "") {
						t.Fatal("rotation retained stale credentials")
					}
					if name == "mirror update" && (call.mirror.SkipFallback || len(call.mirror.Endpoints) != 1 || call.mirror.Endpoints[0].URL != "https://new.example") {
						t.Fatal("mirror update retained stale endpoints")
					}
				}
			})
		}
	}
}
