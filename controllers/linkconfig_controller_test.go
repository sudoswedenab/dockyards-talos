// Copyright 2025 Sudo Sweden AB
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package controllers

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/google/go-cmp/cmp"
	dockyardsv1 "github.com/sudoswedenab/dockyards-backend/api/v1alpha3"
	linkconfigv1alpha3 "github.com/sudoswedenab/dockyards-talos/api/v1alpha3"
	talosroutes "github.com/sudoswedenab/dockyards-talos/internal/routes"
	coordinationv1 "k8s.io/api/coordination/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

type fakeRouteInjector struct {
	err               error
	ensureRoutesCalls int
	lastStaticRoutes  []talosroutes.Route
	lastDefaultRoute  *talosroutes.Route
	lastInterfaces    []string
}

func (f *fakeRouteInjector) EnsureRoutes(_ context.Context, _ talosroutes.Node, _ []byte, staticRoutes []talosroutes.Route, defaultRoute *talosroutes.Route, managedInterfaces []string) error {
	f.ensureRoutesCalls++
	f.lastStaticRoutes = append([]talosroutes.Route(nil), staticRoutes...)
	f.lastInterfaces = append([]string(nil), managedInterfaces...)
	if defaultRoute != nil {
		cp := *defaultRoute
		f.lastDefaultRoute = &cp
	} else {
		f.lastDefaultRoute = nil
	}

	return f.err
}

func TestLinkConfigReconciler_Reconcile_PersistsMachineAnnotation(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	if err := dockyardsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := coordinationv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := clusterv1.AddToScheme(scheme); err != nil {
		t.Fatalf("add cluster api scheme: %v", err)
	}
	if err := linkconfigv1alpha3.AddToScheme(scheme); err != nil {
		t.Fatalf("add linkconfig scheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}

	machine := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "machine-1",
			Namespace: "org-a",
		},
		Spec: clusterv1.MachineSpec{
			ClusterName: "cluster-a",
			InfrastructureRef: clusterv1.ContractVersionedObjectReference{
				Name: "infra-1",
			},
		},
		Status: clusterv1.MachineStatus{
			Addresses: clusterv1.MachineAddresses{
				{Type: clusterv1.MachineInternalIP, Address: "10.0.0.11"},
			},
		},
	}

	lc := &linkconfigv1alpha3.LinkConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "default",
			Namespace:  "org-a",
			Generation: 7,
		},
		Spec: linkconfigv1alpha3.LinkConfigSpec{
			StaticRoutes: []linkconfigv1alpha3.LinkConfigRoute{
				{
					Network:   "192.168.20.0/24",
					Gateway:   "10.0.0.1",
					Metric:    100,
					Interface: "eth1",
				},
			},
			DefaultRoute: &linkconfigv1alpha3.LinkConfigDefaultRoute{
				Gateway:   "10.0.0.1",
				Interface: "eth1",
			},
		},
	}

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "cluster-a-talosconfig",
			Namespace: "org-a",
		},
		Data: map[string][]byte{
			"talosconfig": []byte("fake-config"),
		},
	}

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(machine, lc, secret, testDockyardsNodeForMachine(machine)).
		Build()

	r := &LinkConfigReconciler{
		Client:   c,
		Injector: &fakeRouteInjector{},
	}

	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(machine)})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	var updated clusterv1.Machine
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(machine), &updated); err != nil {
		t.Fatalf("get updated machine: %v", err)
	}

	raw, ok := updated.Annotations[machineLinkConfigStateAnnKey]
	if !ok {
		t.Fatalf("missing annotation %q", machineLinkConfigStateAnnKey)
	}

	var got machineLinkConfigStateAnnotation
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("decode annotation payload: %v", err)
	}

	want := machineLinkConfigStateAnnotation{
		LinkConfigName:       "default",
		LinkConfigGeneration: 7,
		StaticRoutes: []talosroutes.Route{
			{
				Network:   "192.168.20.0/24",
				Gateway:   "10.0.0.1",
				Metric:    100,
				Interface: "eth1",
			},
		},
		DefaultRoute: &talosroutes.Route{
			Gateway:   "10.0.0.1",
			Interface: "eth1",
		},
	}

	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("annotation mismatch (-want +got):\n%s", diff)
	}
}

func TestLinkConfigReconciler_Reconcile_DoesNotPersistAnnotationOnInjectError(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	if err := dockyardsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := coordinationv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := clusterv1.AddToScheme(scheme); err != nil {
		t.Fatalf("add cluster api scheme: %v", err)
	}
	if err := linkconfigv1alpha3.AddToScheme(scheme); err != nil {
		t.Fatalf("add linkconfig scheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}

	machine := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "machine-1",
			Namespace: "org-a",
		},
		Spec: clusterv1.MachineSpec{
			ClusterName: "cluster-a",
			InfrastructureRef: clusterv1.ContractVersionedObjectReference{
				Name: "infra-1",
			},
		},
		Status: clusterv1.MachineStatus{
			Addresses: clusterv1.MachineAddresses{
				{Type: clusterv1.MachineInternalIP, Address: "10.0.0.11"},
			},
		},
	}

	lc := &linkconfigv1alpha3.LinkConfig{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "default",
			Namespace: "org-a",
		},
		Spec: linkconfigv1alpha3.LinkConfigSpec{
			StaticRoutes: []linkconfigv1alpha3.LinkConfigRoute{
				{
					Network:   "192.168.20.0/24",
					Gateway:   "10.0.0.1",
					Metric:    100,
					Interface: "eth1",
				},
			},
		},
	}

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "cluster-a-talosconfig",
			Namespace: "org-a",
		},
		Data: map[string][]byte{
			"talosconfig": []byte("fake-config"),
		},
	}

	c := fake.NewClientBuilder().
		WithScheme(scheme).
		WithObjects(machine, lc, secret, testDockyardsNodeForMachine(machine)).
		Build()

	r := &LinkConfigReconciler{
		Client:   c,
		Injector: &fakeRouteInjector{err: errors.New("talos unavailable")},
	}

	_, err := r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(machine)})
	if err == nil {
		t.Fatal("expected reconcile error")
	}

	var updated clusterv1.Machine
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(machine), &updated); err != nil {
		t.Fatalf("get updated machine: %v", err)
	}

	if updated.Annotations[machineLinkConfigStateAnnKey] != "" {
		t.Fatalf("annotation %q should be empty on inject error", machineLinkConfigStateAnnKey)
	}
}

func TestLinkConfigReconciler_WaitsForDockyardsNode(t *testing.T) {
	for _, cleanup := range []bool{false, true} {
		t.Run(map[bool]string{false: "apply", true: "cleanup"}[cleanup], func(t *testing.T) {
			scheme := runtime.NewScheme()
			for _, add := range []func(*runtime.Scheme) error{
				dockyardsv1.AddToScheme, clusterv1.AddToScheme, corev1.AddToScheme,
				coordinationv1.AddToScheme, linkconfigv1alpha3.AddToScheme,
			} {
				if err := add(scheme); err != nil {
					t.Fatal(err)
				}
			}
			machine := authMachine("worker", "org-a", "production", "10.0.0.2")
			secret := &corev1.Secret{
				ObjectMeta: metav1.ObjectMeta{Name: "production-talosconfig", Namespace: "org-a"},
				Data:       map[string][]byte{"talosconfig": []byte("fake-config")},
			}
			objects := []client.Object{machine, secret}
			if cleanup {
				state, err := json.Marshal(machineLinkConfigStateAnnotation{
					LinkConfigName: defaultLinkConfigName,
					StaticRoutes:   []talosroutes.Route{{Interface: "eth1"}},
				})
				if err != nil {
					t.Fatal(err)
				}
				machine.Annotations = map[string]string{machineLinkConfigStateAnnKey: string(state)}
			} else {
				objects = append(objects, &linkconfigv1alpha3.LinkConfig{
					ObjectMeta: metav1.ObjectMeta{Name: defaultLinkConfigName, Namespace: "org-a"},
				})
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
			injector := &fakeRouteInjector{}
			r := &LinkConfigReconciler{Client: c, APIReader: c, Injector: injector}
			req := ctrl.Request{NamespacedName: client.ObjectKeyFromObject(machine)}
			if _, err := r.Reconcile(t.Context(), req); err == nil {
				t.Fatal("expected an error while the Dockyards Node is missing")
			}
			if injector.ensureRoutesCalls != 0 {
				t.Fatal("modified routes without a Dockyards Node lock")
			}
			var leases coordinationv1.LeaseList
			if err := c.List(t.Context(), &leases); err != nil {
				t.Fatal(err)
			}
			if len(leases.Items) != 0 {
				t.Fatal("created a Machine-based fallback lock")
			}
			if err := c.Create(t.Context(), testDockyardsNodeForMachine(machine)); err != nil {
				t.Fatal(err)
			}
			if _, err := r.Reconcile(t.Context(), req); err != nil {
				t.Fatal(err)
			}
			if injector.ensureRoutesCalls != 1 {
				t.Fatal("did not recover after the Dockyards Node was created")
			}
		})
	}
}

func TestLinkConfigReconciler_Reconcile_CleansRoutesWhenLinkConfigMissing(t *testing.T) {
	t.Parallel()

	scheme := runtime.NewScheme()
	if err := dockyardsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := coordinationv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := clusterv1.AddToScheme(scheme); err != nil {
		t.Fatalf("add cluster api scheme: %v", err)
	}
	if err := linkconfigv1alpha3.AddToScheme(scheme); err != nil {
		t.Fatalf("add linkconfig scheme: %v", err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatalf("add core scheme: %v", err)
	}

	state := machineLinkConfigStateAnnotation{
		LinkConfigName:       "default",
		LinkConfigGeneration: 4,
		StaticRoutes: []talosroutes.Route{
			{Network: "192.168.20.0/24", Gateway: "10.0.0.1", Interface: "eth1"},
		},
		DefaultRoute: &talosroutes.Route{Gateway: "10.0.0.1", Interface: "eth1"},
	}
	stateJSON, err := json.Marshal(state)
	if err != nil {
		t.Fatalf("marshal state: %v", err)
	}

	machine := &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{
			Name:      "machine-1",
			Namespace: "org-a",
			Annotations: map[string]string{
				machineLinkConfigStateAnnKey: string(stateJSON),
			},
		},
		Spec: clusterv1.MachineSpec{
			ClusterName: "cluster-a",
			InfrastructureRef: clusterv1.ContractVersionedObjectReference{
				Name: "infra-1",
			},
		},
		Status: clusterv1.MachineStatus{
			Addresses: clusterv1.MachineAddresses{{Type: clusterv1.MachineInternalIP, Address: "10.0.0.11"}},
		},
	}

	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{Name: "cluster-a-talosconfig", Namespace: "org-a"},
		Data:       map[string][]byte{"talosconfig": []byte("fake-config")},
	}

	injector := &fakeRouteInjector{}
	c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(machine, secret, testDockyardsNodeForMachine(machine)).Build()
	r := &LinkConfigReconciler{Client: c, Injector: injector}

	_, err = r.Reconcile(context.Background(), ctrl.Request{NamespacedName: client.ObjectKeyFromObject(machine)})
	if err != nil {
		t.Fatalf("reconcile: %v", err)
	}

	if injector.ensureRoutesCalls != 1 {
		t.Fatalf("expected exactly one ensure routes call, got %d", injector.ensureRoutesCalls)
	}
	if len(injector.lastStaticRoutes) != 0 {
		t.Fatalf("expected no desired static routes during cleanup, got %d", len(injector.lastStaticRoutes))
	}
	if injector.lastDefaultRoute != nil {
		t.Fatal("expected no desired default route during cleanup")
	}
	if diff := cmp.Diff([]string{"eth1"}, injector.lastInterfaces); diff != "" {
		t.Fatalf("cleanup interfaces mismatch (-want +got):\n%s", diff)
	}

	var updated clusterv1.Machine
	if err := c.Get(context.Background(), client.ObjectKeyFromObject(machine), &updated); err != nil {
		t.Fatalf("get updated machine: %v", err)
	}

	raw := updated.Annotations[machineLinkConfigStateAnnKey]
	var got machineLinkConfigStateAnnotation
	if err := json.Unmarshal([]byte(raw), &got); err != nil {
		t.Fatalf("decode updated state annotation: %v", err)
	}

	want := machineLinkConfigStateAnnotation{LinkConfigName: "default", LinkConfigGeneration: 0}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Fatalf("post-cleanup annotation mismatch (-want +got):\n%s", diff)
	}
}
