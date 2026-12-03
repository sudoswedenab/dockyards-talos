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

package controllers

import (
	"context"
	"fmt"
	"time"

	"github.com/fluxcd/pkg/runtime/patch"
	dockyardsv1 "github.com/sudoswedenab/dockyards-backend/api/v1alpha3"
	talosv1 "github.com/sudoswedenab/dockyards-talos/api/v1alpha3"
	"github.com/sudoswedenab/dockyards-talos/internal/registryauth"
	"github.com/sudoswedenab/dockyards-talos/internal/registrymirror"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
)

// RegistryMirrorApplier is the Kubernetes-independent node configuration boundary.
type RegistryMirrorApplier interface {
	EnsureMirror(context.Context, string, []byte, string, registrymirror.Mirror) (bool, error)
}

// +kubebuilder:rbac:groups=talos.dockyards.io,resources=registrymirrorconfigs,verbs=get;list;watch
// +kubebuilder:rbac:groups=talos.dockyards.io,resources=registrymirrorconfigs/status,verbs=get;patch;update
// +kubebuilder:rbac:groups=dockyards.io,resources=clusters;nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;watch;create;update;patch;delete

// RegistryMirrorConfigReconciler distributes mirrors to selected Dockyards Nodes.
type RegistryMirrorConfigReconciler struct {
	client.Client
	// APIReader bypasses the cache for credentials, peers and target resolution.
	APIReader client.Reader
	Applier   RegistryMirrorApplier
}

func (r *RegistryMirrorConfigReconciler) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}

	return r.Client
}

func (r *RegistryMirrorConfigReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, reterr error) {
	var config talosv1.RegistryMirrorConfig
	if err := r.Get(ctx, req.NamespacedName, &config); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !config.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil // Retain mirrors; no node-dependent finalizer.
	}
	patchHelper, err := patch.NewHelper(&config, r.Client)
	if err != nil {
		return ctrl.Result{}, err
	}
	defer func() {
		if err := patchHelper.Patch(ctx, &config); err != nil {
			result = ctrl.Result{}
			reterr = kerrors.NewAggregate([]error{reterr, err})
		}
	}()
	previous := config.Status.DeepCopy()
	config.Status = talosv1.RegistryMirrorConfigStatus{
		ObservedGeneration: config.Generation,
		Conditions:         append([]metav1.Condition(nil), config.Status.Conditions...),
	}
	finish := func(reason, message string, ready bool) (ctrl.Result, error) {
		status := metav1.ConditionFalse
		delay := 30 * time.Second
		if ready {
			status = metav1.ConditionTrue
			delay = 5 * time.Minute
		}
		meta.SetStatusCondition(&config.Status.Conditions, metav1.Condition{
			Type: registryReadyCondition, Status: status, Reason: reason, Message: message,
			ObservedGeneration: config.Generation,
		})

		return ctrl.Result{RequeueAfter: delay}, nil
	}
	registry, err := registryauth.RegistryFromURL(config.Spec.URL, true)
	if err != nil {
		return finish("InvalidConfiguration", err.Error(), false)
	}
	selector, err := metav1.LabelSelectorAsSelector(&config.Spec.MachineSelector)
	if err != nil {
		return finish("InvalidConfiguration", "machineSelector is not a valid label selector", false)
	}
	mirror := registrymirror.Mirror{SkipFallback: config.Spec.SkipFallback}
	for _, endpoint := range config.Spec.Endpoints {
		mirror.Endpoints = append(mirror.Endpoints, registrymirror.Endpoint{
			URL: endpoint.URL, OverridePath: endpoint.OverridePath,
		})
	}
	if err := mirror.Validate(registry); err != nil {
		return finish("InvalidConfiguration", err.Error(), false)
	}
	targets, err := registryTargets(ctx, r.reader(), config.Namespace, selector)
	if err != nil {
		return ctrl.Result{}, err
	}
	config.Status.TargetedMachines = int32(len(targets))
	if len(targets) == 0 {
		return finish("WaitingForMachines", "Waiting for matching Dockyards Nodes", false)
	}
	if previous.ObservedGeneration != config.Generation || previous.TargetedMachines != config.Status.TargetedMachines {
		// Hide a stale Ready condition while new inputs are being applied.
		meta.SetStatusCondition(&config.Status.Conditions, metav1.Condition{
			Type: registryReadyCondition, Status: metav1.ConditionFalse, Reason: "Reconciling",
			Message: "Distributing registry mirrors to selected Nodes", ObservedGeneration: config.Generation,
		})
		if err := patchHelper.Patch(ctx, &config); err != nil {
			return ctrl.Result{}, err
		}
		if patchHelper, err = patch.NewHelper(&config, r.Client); err != nil {
			return ctrl.Result{}, err
		}
	}
	applier := r.Applier
	if applier == nil {
		applier = &registrymirror.Applier{}
	}
	for _, target := range targets {
		err := applyRegistryTarget(ctx, r.Client, r.reader(), target, func(ctx context.Context, address string, talosConfig []byte) error {
			_, err := applier.EnsureMirror(ctx, address, talosConfig, registry, mirror)

			return err
		})
		if err != nil {
			ctrl.LoggerFrom(ctx).Info("registry mirror application pending", "node", target.node.Name, "registryMirrorConfig", config.Name)

			continue
		}
		config.Status.AppliedMachines++
	}
	if config.Status.AppliedMachines != config.Status.TargetedMachines {
		return finish("ApplicationPending", fmt.Sprintf("Configuration accepted by %d/%d selected Nodes; retrying unavailable or failed nodes", config.Status.AppliedMachines, len(targets)), false)
	}

	return finish("Applied", fmt.Sprintf("Configuration accepted by all %d selected Nodes", len(targets)), true)
}

func (r *RegistryMirrorConfigReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&talosv1.RegistryMirrorConfig{}).
		Watches(&talosv1.RegistryMirrorConfig{}, handler.EnqueueRequestsFromMapFunc(r.relatedConfigs)).
		Watches(&dockyardsv1.Node{}, handler.EnqueueRequestsFromMapFunc(r.relatedConfigs)).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.relatedConfigs)).
		Watches(&dockyardsv1.Cluster{}, handler.EnqueueRequestsFromMapFunc(r.relatedConfigs)).
		Complete(r)
}

// Enqueue namespace peers on all dependency events, including Node relabeling.
func (r *RegistryMirrorConfigReconciler) relatedConfigs(ctx context.Context, obj client.Object) []ctrl.Request {
	var configs talosv1.RegistryMirrorConfigList
	if err := r.List(ctx, &configs, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil
	}
	var requests []ctrl.Request
	for _, config := range configs.Items {
		requests = append(requests, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&config)})
	}

	return requests
}
