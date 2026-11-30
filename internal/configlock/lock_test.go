// Copyright 2026 Sudo Sweden AB
// SPDX-License-Identifier: Apache-2.0

package configlock

import (
	"context"
	"errors"
	"testing"
	"time"

	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func testLocker(t *testing.T) *Locker {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := coordinationv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	c := fake.NewClientBuilder().WithScheme(scheme).Build()
	return &Locker{Client: c, Reader: c}
}

func TestAcquireExclusionAndExpiry(t *testing.T) {
	l := testLocker(t)
	key := client.ObjectKey{Namespace: "org-a", Name: "lease"}
	acquired, err := l.acquire(t.Context(), l.Reader, key, "writer-a", nil)
	if err != nil || !acquired {
		t.Fatalf("first acquire: acquired=%v err=%v", acquired, err)
	}
	acquired, err = l.acquire(t.Context(), l.Reader, key, "writer-b", nil)
	if err != nil || acquired {
		t.Fatal("concurrent writer acquired held lease")
	}
	var lease coordinationv1.Lease
	if err := l.Reader.Get(t.Context(), key, &lease); err != nil {
		t.Fatal(err)
	}
	expired := metav1.NewMicroTime(time.Now().Add(-3 * time.Minute))
	lease.Spec.RenewTime = &expired
	if err := l.Client.Update(t.Context(), &lease); err != nil {
		t.Fatal(err)
	}
	acquired, err = l.acquire(t.Context(), l.Reader, key, "writer-b", nil)
	if err != nil || !acquired {
		t.Fatal("expired lease did not become available")
	}
}

func TestWithMachineReleasesAfterFailure(t *testing.T) {
	l := testLocker(t)
	key := &clusterv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: "org-a", Name: "worker", UID: "worker-uid"}}
	wantError := errors.New("operation failed")
	err := l.WithMachine(t.Context(), key, func(ctx context.Context) error {
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > 90*time.Second {
			t.Fatal("callback does not have a bounded deadline")
		}
		return wantError
	})
	if !errors.Is(err, wantError) {
		t.Fatal("callback error was lost")
	}
	var leases coordinationv1.LeaseList
	if err := l.Client.List(t.Context(), &leases); err != nil {
		t.Fatal(err)
	}
	if len(leases.Items) != 1 || ptr.Deref(leases.Items[0].Spec.HolderIdentity, "") != "" {
		t.Fatal("lease was not released")
	}
	if len(leases.Items[0].OwnerReferences) != 1 || leases.Items[0].OwnerReferences[0].UID != key.UID {
		t.Fatal("lease is not owned by the Machine")
	}
	if err := l.WithMachine(t.Context(), key, func(context.Context) error { return nil }); err != nil {
		t.Fatal("subsequent operation could not acquire lock")
	}
}

func TestWithMachineSerializesAcrossLockers(t *testing.T) {
	first := testLocker(t)
	second := &Locker{Client: first.Client, Reader: first.Reader}
	key := &clusterv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: "org-a", Name: "worker"}}
	err := first.WithMachine(t.Context(), key, func(context.Context) error {
		// Use an already-cancelled context so the competing writer cannot wait
		// until the outer operation releases the lock.
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		called := false
		err := second.WithMachine(ctx, key, func(context.Context) error {
			called = true
			return nil
		})
		if err == nil || called {
			t.Fatal("a second locker entered the same Machine operation")
		}
		// A distinct Machine is not blocked.
		return second.WithMachine(t.Context(), &clusterv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: "org-a", Name: "other"}}, func(context.Context) error { return nil })
	})
	if err != nil {
		t.Fatal(err)
	}
}
