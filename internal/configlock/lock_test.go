// Copyright 2026 Sudo Sweden AB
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

package configlock

import (
	"context"
	"errors"
	"testing"
	"time"

	dockyardsv1 "github.com/sudoswedenab/dockyards-backend/api/v1alpha3"
	coordinationv1 "k8s.io/api/coordination/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/utils/ptr"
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

func TestWithNodeReleasesAfterFailure(t *testing.T) {
	l := testLocker(t)
	key := &dockyardsv1.Node{ObjectMeta: metav1.ObjectMeta{Namespace: "org-a", Name: "worker", UID: "worker-uid"}}
	wantError := errors.New("operation failed")
	err := l.WithNode(t.Context(), key, func(ctx context.Context) error {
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
		t.Fatal("lease is not owned by the Dockyards Node")
	}
	owner := leases.Items[0].OwnerReferences[0]
	if owner.APIVersion != dockyardsv1.GroupVersion.String() || owner.Kind != dockyardsv1.NodeKind || owner.Name != key.Name {
		t.Fatalf("incorrect lease owner: %+v", owner)
	}
	if err := l.WithNode(t.Context(), key, func(context.Context) error { return nil }); err != nil {
		t.Fatal("subsequent operation could not acquire lock")
	}
}

func TestWithNodeSerializesAcrossLockers(t *testing.T) {
	first := testLocker(t)
	second := &Locker{Client: first.Client, Reader: first.Reader}
	key := &dockyardsv1.Node{ObjectMeta: metav1.ObjectMeta{Namespace: "org-a", Name: "worker"}}
	err := first.WithNode(t.Context(), key, func(context.Context) error {
		// Use an already-cancelled context so the competing writer cannot wait
		// until the outer operation releases the lock.
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		called := false
		err := second.WithNode(ctx, key.DeepCopy(), func(context.Context) error {
			called = true
			return nil
		})
		if err == nil || called {
			t.Fatal("a second locker entered the same Dockyards Node operation")
		}
		// A distinct Dockyards Node is not blocked.
		return second.WithNode(t.Context(), &dockyardsv1.Node{ObjectMeta: metav1.ObjectMeta{Namespace: "org-a", Name: "other"}}, func(context.Context) error { return nil })
	})
	if err != nil {
		t.Fatal(err)
	}
}
