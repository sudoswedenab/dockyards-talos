// Copyright 2026 Sudo Sweden AB
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"errors"
	"strings"
	"testing"

	dockyardsv1 "github.com/sudoswedenab/dockyards-backend/api/v1alpha3"
	talosv1 "github.com/sudoswedenab/dockyards-talos/api/v1alpha3"
	"github.com/sudoswedenab/dockyards-talos/internal/registryauth"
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

type authCall struct {
	address, registry string
	credentials       registryauth.Credentials
}

type fakeAuthApplier struct {
	calls       []authCall
	failAddress string
	beforeCall  func()
}

func (a *fakeAuthApplier) EnsureAuth(_ context.Context, address string, _ []byte, registry string, credentials registryauth.Credentials) (bool, error) {
	if a.beforeCall != nil {
		a.beforeCall()
	}
	a.calls = append(a.calls, authCall{address: address, registry: registry, credentials: credentials})
	if address == a.failAddress {
		return false, errors.New("server error containing SUPER-SECRET")
	}
	return true, nil
}

func authFixture(t *testing.T, extra ...client.Object) (*RegistryAuthConfigReconciler, *fakeAuthApplier, ctrl.Request) {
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
	objects := []client.Object{
		&dockyardsv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "production", Namespace: "org-a", UID: types.UID("cluster-uid")}},
		&clusterv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "production", Namespace: "org-a"}},
		&talosv1.RegistryAuthConfig{
			ObjectMeta: metav1.ObjectMeta{Name: "jcr", Namespace: "org-a", Generation: 1, UID: types.UID("auth-uid")},
			Spec: talosv1.RegistryAuthConfigSpec{
				ClusterRef: talosv1.RegistryAuthLocalReference{Name: "production"}, Registry: "jcr.example",
				CredentialsSecretRef: talosv1.RegistryAuthLocalReference{Name: "jcr-credentials"},
			},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "jcr-credentials", Namespace: "org-a", UID: types.UID("secret-uid")},
			Data:       map[string][]byte{"username": []byte("robot"), "password": []byte("SUPER-SECRET")},
		},
		&corev1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "production-talosconfig", Namespace: "org-a"},
			Data:       map[string][]byte{"talosconfig": []byte("fake-talosconfig")},
		},
		authMachine("controlplane", "org-a", "production", "10.0.0.1"),
		authMachine("worker", "org-a", "production", "10.0.0.2"),
		authMachine("other-cluster", "org-a", "other", "10.0.0.3"),
		authMachine("other-org", "org-b", "production", "10.0.0.4"),
	}
	cp := objects[5].(*clusterv1.Machine)
	cp.Labels = map[string]string{clusterv1.MachineControlPlaneLabel: ""}
	objects = append(objects, extra...)
	for _, obj := range objects {
		if machine, ok := obj.(*clusterv1.Machine); ok {
			objects = append(objects, testDockyardsNodeForMachine(machine))
		}
	}
	c := fake.NewClientBuilder().WithScheme(scheme).
		WithStatusSubresource(&talosv1.RegistryAuthConfig{}, &clusterv1.Machine{}).
		WithObjects(objects...).Build()
	applier := &fakeAuthApplier{}
	r := &RegistryAuthConfigReconciler{Client: c, APIReader: c, Applier: applier}
	return r, applier, ctrl.Request{NamespacedName: client.ObjectKey{Namespace: "org-a", Name: "jcr"}}
}

func authMachine(name, namespace, cluster, address string) *clusterv1.Machine {
	return &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: clusterv1.MachineSpec{
			ClusterName: cluster,
			InfrastructureRef: clusterv1.ContractVersionedObjectReference{
				Name: name + "-infra",
			},
		},
		Status: clusterv1.MachineStatus{Addresses: clusterv1.MachineAddresses{
			{Type: clusterv1.MachineInternalIP, Address: address},
		}},
	}
}

func reconcileAuth(t *testing.T, r *RegistryAuthConfigReconciler, req ctrl.Request) talosv1.RegistryAuthConfig {
	t.Helper()
	result, err := r.Reconcile(t.Context(), req)
	if err != nil {
		t.Fatal(err)
	}
	if result.RequeueAfter == 0 {
		t.Fatal("expected periodic reconciliation")
	}
	var config talosv1.RegistryAuthConfig
	if err := r.Get(t.Context(), req.NamespacedName, &config); err != nil {
		t.Fatal(err)
	}
	return config
}

func TestRegistryAuthAppliesToBothRolesAndOwnsResource(t *testing.T) {
	r, applier, req := authFixture(t)
	applier.beforeCall = func() {
		var leases coordinationv1.LeaseList
		if err := r.List(t.Context(), &leases); err != nil {
			t.Fatal(err)
		}
		held := 0
		for _, lease := range leases.Items {
			if len(lease.OwnerReferences) != 1 {
				t.Fatal("lease must have a Dockyards Node owner")
			}
			owner := lease.OwnerReferences[0]
			if owner.APIVersion != dockyardsv1.GroupVersion.String() || owner.Kind != dockyardsv1.NodeKind ||
				(owner.Name != "controlplane-infra" && owner.Name != "worker-infra") {
				t.Fatalf("unexpected configuration lock owner: %+v", owner)
			}
			if lease.Spec.HolderIdentity != nil && *lease.Spec.HolderIdentity != "" {
				held++
			}
		}
		if held != 1 {
			t.Fatal("registry authentication must run inside a Dockyards Node lock")
		}
	}
	config := reconcileAuth(t, r, req)
	if len(applier.calls) != 2 || applier.calls[0].address != "10.0.0.1" || applier.calls[1].address != "10.0.0.2" {
		t.Fatalf("incorrect targets: %d calls", len(applier.calls))
	}
	if !meta.IsStatusConditionTrue(config.Status.Conditions, "Ready") ||
		config.Status.AppliedMachines != 2 || config.Status.TargetedMachines != 2 {
		t.Fatalf("unexpected status: %+v", config.Status)
	}
	if config.Status.CredentialsSecretUID != "secret-uid" || config.Status.CredentialsSecretResourceVersion == "" {
		t.Fatal("Secret revision was not observed")
	}
	owner := metav1.GetControllerOf(&config)
	if owner == nil || owner.UID != "cluster-uid" || owner.APIVersion != dockyardsv1.GroupVersion.String() {
		t.Fatalf("incorrect owner: %+v", owner)
	}
	// This controller does not mutate Machine bootstrap templates or annotations.
	var machine clusterv1.Machine
	if err := r.Get(t.Context(), client.ObjectKey{Namespace: "org-a", Name: "worker"}, &machine); err != nil {
		t.Fatal(err)
	}
	if len(machine.Annotations) != 0 || machine.Spec.Bootstrap.ConfigRef.Name != "" {
		t.Fatal("unexpected Machine mutation")
	}
}

func TestRegistryAuthSecretRotationAndNewMachine(t *testing.T) {
	r, applier, req := authFixture(t)
	initial := reconcileAuth(t, r, req)
	var secret corev1.Secret
	if err := r.Get(t.Context(), client.ObjectKey{Namespace: "org-a", Name: "jcr-credentials"}, &secret); err != nil {
		t.Fatal(err)
	}
	secret.Data["password"] = []byte("ROTATED")
	if err := r.Update(t.Context(), &secret); err != nil {
		t.Fatal(err)
	}
	newMachine := authMachine("new-worker", "org-a", "production", "10.0.0.5")
	if err := r.Create(t.Context(), newMachine); err != nil {
		t.Fatal(err)
	}
	if err := r.Create(t.Context(), testDockyardsNodeForMachine(newMachine)); err != nil {
		t.Fatal(err)
	}
	applier.calls = nil
	applier.beforeCall = func() {
		var inProgress talosv1.RegistryAuthConfig
		if err := r.Get(t.Context(), req.NamespacedName, &inProgress); err != nil {
			t.Fatal(err)
		}
		if meta.IsStatusConditionTrue(inProgress.Status.Conditions, "Ready") ||
			inProgress.Status.CredentialsSecretResourceVersion != secret.ResourceVersion {
			t.Fatal("stale readiness or Secret revision remained visible during rotation")
		}
	}
	config := reconcileAuth(t, r, req)
	if config.Generation != initial.Generation || config.Status.CredentialsSecretResourceVersion == initial.Status.CredentialsSecretResourceVersion {
		t.Fatal("rotation must be tracked independently of CR generation")
	}
	if len(applier.calls) != 3 || config.Status.AppliedMachines != 3 {
		t.Fatal("rotation did not cover existing and new nodes")
	}
	for _, call := range applier.calls {
		if call.credentials.Password != "ROTATED" {
			t.Fatal("used stale credentials")
		}
	}
}

func TestRegistryAuthPartialFailureAndRecovery(t *testing.T) {
	r, applier, req := authFixture(t)
	applier.failAddress = "10.0.0.2"
	config := reconcileAuth(t, r, req)
	if config.Status.AppliedMachines != 1 || meta.IsStatusConditionTrue(config.Status.Conditions, "Ready") {
		t.Fatalf("partial failure marked ready: %+v", config.Status)
	}
	for _, condition := range config.Status.Conditions {
		if strings.Contains(condition.Message, "SUPER-SECRET") {
			t.Fatal("status leaked credentials")
		}
	}
	applier.failAddress = ""
	config = reconcileAuth(t, r, req)
	if !meta.IsStatusConditionTrue(config.Status.Conditions, "Ready") {
		t.Fatal("did not recover")
	}
}

func TestRegistryAuthWaitsForDockyardsNode(t *testing.T) {
	for _, deleting := range []bool{false, true} {
		t.Run(map[bool]string{false: "missing", true: "deleting"}[deleting], func(t *testing.T) {
			r, applier, req := authFixture(t)
			key := client.ObjectKey{Namespace: "org-a", Name: "worker-infra"}
			var node dockyardsv1.Node
			if err := r.Get(t.Context(), key, &node); err != nil {
				t.Fatal(err)
			}
			if deleting {
				node.Finalizers = []string{"test"}
				if err := r.Update(t.Context(), &node); err != nil {
					t.Fatal(err)
				}
			}
			if err := r.Delete(t.Context(), &node); err != nil {
				t.Fatal(err)
			}
			config := reconcileAuth(t, r, req)
			if config.Status.AppliedMachines != 1 || len(applier.calls) != 1 ||
				meta.IsStatusConditionTrue(config.Status.Conditions, "Ready") {
				t.Fatal("configuration was applied without a live Dockyards Node")
			}
			var leases coordinationv1.LeaseList
			if err := r.List(t.Context(), &leases); err != nil {
				t.Fatal(err)
			}
			if len(leases.Items) != 1 || leases.Items[0].OwnerReferences[0].Name != "controlplane-infra" {
				t.Fatal("created a fallback lock for a missing or deleting Dockyards Node")
			}
			if !deleting {
				node.ResourceVersion = ""
				if err := r.Create(t.Context(), &node); err != nil {
					t.Fatal(err)
				}
				config = reconcileAuth(t, r, req)
				if !meta.IsStatusConditionTrue(config.Status.Conditions, "Ready") {
					t.Fatal("did not recover after the Dockyards Node was created")
				}
			}
		})
	}
}

func TestRegistryAuthConflictAndRecovery(t *testing.T) {
	peer := &talosv1.RegistryAuthConfig{
		ObjectMeta: metav1.ObjectMeta{Name: "duplicate", Namespace: "org-a"},
		Spec: talosv1.RegistryAuthConfigSpec{
			ClusterRef: talosv1.RegistryAuthLocalReference{Name: "production"}, Registry: "jcr.example",
		},
	}
	r, applier, req := authFixture(t, peer)
	config := reconcileAuth(t, r, req)
	if condition := meta.FindStatusCondition(config.Status.Conditions, "Ready"); condition == nil || condition.Reason != "ConflictingConfiguration" {
		t.Fatal("expected conflicting configuration")
	}
	if len(applier.calls) != 0 {
		t.Fatal("applied conflicting credentials")
	}
	if err := r.Delete(t.Context(), peer); err != nil {
		t.Fatal(err)
	}
	config = reconcileAuth(t, r, req)
	if !meta.IsStatusConditionTrue(config.Status.Conditions, "Ready") {
		t.Fatal("did not recover after conflict removal")
	}
}

func TestRegistryAuthMissingOrInvalidCredentials(t *testing.T) {
	for _, missing := range []bool{false, true} {
		t.Run(map[bool]string{false: "invalid", true: "missing"}[missing], func(t *testing.T) {
			r, applier, req := authFixture(t)
			var secret corev1.Secret
			if err := r.Get(t.Context(), client.ObjectKey{Namespace: "org-a", Name: "jcr-credentials"}, &secret); err != nil {
				t.Fatal(err)
			}
			if missing {
				if err := r.Delete(t.Context(), &secret); err != nil {
					t.Fatal(err)
				}
			} else {
				secret.Data = map[string][]byte{"password": []byte("SUPER-SECRET")}
				if err := r.Update(t.Context(), &secret); err != nil {
					t.Fatal(err)
				}
			}
			config := reconcileAuth(t, r, req)
			if meta.IsStatusConditionTrue(config.Status.Conditions, "Ready") || len(applier.calls) != 0 {
				t.Fatal("applied invalid or missing credentials")
			}
		})
	}
}

func TestRegistryAuthTokenCredentials(t *testing.T) {
	for _, method := range []string{"password", "identityToken"} {
		t.Run(method, func(t *testing.T) {
			r, applier, req := authFixture(t)
			var secret corev1.Secret
			key := client.ObjectKey{Namespace: "org-a", Name: "jcr-credentials"}
			if err := r.Get(t.Context(), key, &secret); err != nil {
				t.Fatal(err)
			}
			secret.Data = map[string][]byte{method: []byte("ACCESS-TOKEN")}
			if method == "password" {
				secret.Data["username"] = []byte("robot")
			}
			if err := r.Update(t.Context(), &secret); err != nil {
				t.Fatal(err)
			}
			config := reconcileAuth(t, r, req)
			if !meta.IsStatusConditionTrue(config.Status.Conditions, "Ready") || len(applier.calls) != 2 {
				t.Fatal("token credentials were not distributed")
			}
			for _, call := range applier.calls {
				if method == "password" {
					if call.credentials.Password != "ACCESS-TOKEN" || call.credentials.IdentityToken != "" {
						t.Fatal("access token was not supplied as the password")
					}
				} else if call.credentials.IdentityToken != "ACCESS-TOKEN" || call.credentials.Password != "" {
					t.Fatal("identity token authentication was not preserved")
				}
			}
		})
	}
}

func TestRegistryAuthUnavailableAndDeletingMachines(t *testing.T) {
	now := metav1.Now()
	deleting := authMachine("deleting", "org-a", "production", "10.0.0.6")
	deleting.DeletionTimestamp = &now
	deleting.Finalizers = []string{"test"}
	pending := authMachine("pending", "org-a", "production", "")
	r, applier, req := authFixture(t, deleting, pending)
	config := reconcileAuth(t, r, req)
	if config.Status.TargetedMachines != 3 || config.Status.AppliedMachines != 2 || len(applier.calls) != 2 {
		t.Fatal("incorrect handling of pending or deleting Machines")
	}
	if meta.IsStatusConditionTrue(config.Status.Conditions, "Ready") {
		t.Fatal("unreachable Machine marked ready")
	}
}

func TestRegistryAuthWatches(t *testing.T) {
	r, _, req := authFixture(t)
	for _, obj := range []client.Object{
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "jcr-credentials", Namespace: "org-a"}},
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "production-talosconfig", Namespace: "org-a"}},
		authMachine("new", "org-a", "production", ""),
		&dockyardsv1.Cluster{ObjectMeta: metav1.ObjectMeta{Name: "production", Namespace: "org-a"}},
	} {
		requests := r.relatedConfigs(t.Context(), obj)
		if len(requests) != 1 || requests[0] != req {
			t.Fatalf("event did not enqueue target for %T", obj)
		}
	}
	for _, obj := range []client.Object{
		&corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: "jcr-credentials", Namespace: "org-b"}},
		authMachine("other", "org-a", "other", ""),
	} {
		if len(r.relatedConfigs(t.Context(), obj)) != 0 {
			t.Fatal("event crossed cluster/namespace boundary")
		}
	}
}

func TestRegistryAuthHonorsPauseAndClusterDeletion(t *testing.T) {
	for _, deleting := range []bool{false, true} {
		t.Run(map[bool]string{false: "paused", true: "deleting"}[deleting], func(t *testing.T) {
			r, applier, req := authFixture(t)
			var cluster dockyardsv1.Cluster
			if err := r.Get(t.Context(), client.ObjectKey{Namespace: "org-a", Name: "production"}, &cluster); err != nil {
				t.Fatal(err)
			}
			if deleting {
				cluster.Finalizers = []string{"test"}
				if err := r.Update(t.Context(), &cluster); err != nil {
					t.Fatal(err)
				}
				if err := r.Delete(t.Context(), &cluster); err != nil {
					t.Fatal(err)
				}
			} else {
				cluster.Annotations = map[string]string{clusterv1.PausedAnnotation: ""}
				if err := r.Update(t.Context(), &cluster); err != nil {
					t.Fatal(err)
				}
			}
			config := reconcileAuth(t, r, req)
			if meta.IsStatusConditionTrue(config.Status.Conditions, "Ready") || len(applier.calls) != 0 {
				t.Fatal("applied to paused/deleting cluster")
			}
		})
	}
}
