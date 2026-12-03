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

// Package configlock coordinates Talos read/modify/apply operations across
// controllers and manager replicas using a per-Dockyards-Node Kubernetes Lease.
package configlock

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"time"

	dockyardsv1 "github.com/sudoswedenab/dockyards-backend/api/v1alpha3"
	coordinationv1 "k8s.io/api/coordination/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Locker uses uncached reads to acquire and release leases with optimistic
// concurrency. Callbacks have a 90s deadline, shorter than the 120s lease.
// Writers outside this component must use the same lease protocol too.
type Locker struct {
	Client client.Client
	Reader client.Reader
}

// WithNode serializes a bounded operation for a namespaced Dockyards Node name.
// All writers must resolve the same management-cluster Node before acquiring
// this lock, and keep the complete Talos read/modify/apply operation inside fn.
func (l *Locker) WithNode(ctx context.Context, node *dockyardsv1.Node, fn func(context.Context) error) error {
	reader := l.Reader
	if reader == nil {
		reader = l.Client
	}
	digest := sha256.Sum256([]byte(node.Namespace + "/" + node.Name))
	key := client.ObjectKey{Namespace: node.Namespace, Name: fmt.Sprintf("talos-node-config-%x", digest[:20])}
	var owner *metav1.OwnerReference
	if node.UID != "" {
		owner = &metav1.OwnerReference{
			APIVersion: dockyardsv1.GroupVersion.String(), Kind: dockyardsv1.NodeKind,
			Name: node.Name, UID: node.UID,
		}
	}
	holder := rand.Text()
	acquireCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	for {
		acquired, err := l.acquire(acquireCtx, reader, key, holder, owner)
		if err != nil {
			return err
		}
		if acquired {
			break
		}
		timer := time.NewTimer(200 * time.Millisecond)
		select {
		case <-acquireCtx.Done():
			timer.Stop()

			return errors.New("talos node configuration is locked by another writer")
		case <-timer.C:
		}
	}
	defer func() {
		releaseCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		var lease coordinationv1.Lease
		if reader.Get(releaseCtx, key, &lease) == nil && ptr.Deref(lease.Spec.HolderIdentity, "") == holder {
			lease.Spec.HolderIdentity = ptr.To("")
			_ = l.Client.Update(releaseCtx, &lease)
		}
	}()

	callCtx, callCancel := context.WithTimeout(ctx, 90*time.Second)
	defer callCancel()

	return fn(callCtx)
}

func (l *Locker) acquire(ctx context.Context, reader client.Reader, key client.ObjectKey, holder string, owner *metav1.OwnerReference) (bool, error) {
	var lease coordinationv1.Lease
	err := reader.Get(ctx, key, &lease)
	if err != nil && !apierrors.IsNotFound(err) {
		return false, err
	}
	now := metav1.NowMicro()
	if apierrors.IsNotFound(err) {
		lease = coordinationv1.Lease{
			ObjectMeta: metav1.ObjectMeta{Namespace: key.Namespace, Name: key.Name},
			Spec: coordinationv1.LeaseSpec{
				HolderIdentity: ptr.To(holder), LeaseDurationSeconds: ptr.To(int32(120)),
				AcquireTime: &now, RenewTime: &now,
			},
		}
		if owner != nil {
			lease.OwnerReferences = []metav1.OwnerReference{*owner}
		}
		err = l.Client.Create(ctx, &lease)
		if apierrors.IsAlreadyExists(err) {
			return false, nil
		}

		return err == nil, err
	}
	if ptr.Deref(lease.Spec.HolderIdentity, "") != "" {
		renewTime := lease.Spec.RenewTime
		if renewTime == nil {
			renewTime = lease.Spec.AcquireTime
		}
		if renewTime == nil || now.Time.Before(renewTime.Add(time.Duration(ptr.Deref(lease.Spec.LeaseDurationSeconds, 120))*time.Second)) {
			return false, nil
		}
	}
	lease.Spec.HolderIdentity = ptr.To(holder)
	lease.Spec.LeaseDurationSeconds = ptr.To(int32(120))
	lease.Spec.AcquireTime = &now
	lease.Spec.RenewTime = &now
	if owner != nil {
		lease.OwnerReferences = []metav1.OwnerReference{*owner}
	}
	err = l.Client.Update(ctx, &lease)
	if apierrors.IsConflict(err) {
		return false, nil
	}

	return err == nil, err
}
