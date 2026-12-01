// Copyright 2026 Sudo Sweden AB
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"fmt"
	"reflect"
	"time"

	dockyardsv1 "github.com/sudoswedenab/dockyards-backend/api/v1alpha3"
	talosv1 "github.com/sudoswedenab/dockyards-talos/api/v1alpha1"
	"github.com/sudoswedenab/dockyards-talos/internal/registryauth"
	"github.com/sudoswedenab/dockyards-talos/internal/registrymirror"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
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
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=clusters;machines,verbs=get;list;watch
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

func (r *RegistryMirrorConfigReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var config talosv1.RegistryMirrorConfig
	if err := r.Get(ctx, req.NamespacedName, &config); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !config.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil // Retain mirrors; no node-dependent finalizer.
	}
	base := config.DeepCopy()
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
		if !reflect.DeepEqual(base.Status, config.Status) {
			if err := r.Status().Update(ctx, &config); err != nil {
				return ctrl.Result{}, err
			}
		}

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
	var configs talosv1.RegistryMirrorConfigList
	if err := r.reader().List(ctx, &configs, client.InNamespace(config.Namespace)); err != nil {
		return ctrl.Result{}, err
	}
	var peers []registryPeer
	for _, other := range configs.Items {
		if other.Name == config.Name || !other.DeletionTimestamp.IsZero() {
			continue
		}
		otherRegistry, urlErr := registryauth.RegistryFromURL(other.Spec.URL, true)
		otherSelector, selectorErr := metav1.LabelSelectorAsSelector(&other.Spec.MachineSelector)
		if urlErr == nil && selectorErr == nil {
			peers = append(peers, registryPeer{registry: otherRegistry, selector: otherSelector})
		}
	}
	if base.Status.ObservedGeneration != config.Generation || base.Status.TargetedMachines != config.Status.TargetedMachines {
		meta.SetStatusCondition(&config.Status.Conditions, metav1.Condition{
			Type: registryReadyCondition, Status: metav1.ConditionFalse, Reason: "Reconciling",
			Message: "Distributing registry mirrors to selected Nodes", ObservedGeneration: config.Generation,
		})
		if err := r.Status().Update(ctx, &config); err != nil {
			return ctrl.Result{}, err
		}
		base = config.DeepCopy()
	}
	applier := r.Applier
	if applier == nil {
		applier = &registrymirror.Applier{}
	}
	conflicts := 0
	for _, target := range targets {
		if registryConflict(target, registry, peers) {
			conflicts++

			continue
		}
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
	if conflicts > 0 {
		return finish("ConflictingConfiguration", fmt.Sprintf("%d selected Nodes also match another RegistryMirrorConfig for this registry", conflicts), false)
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
		Watches(&clusterv1.Machine{}, handler.EnqueueRequestsFromMapFunc(r.relatedConfigs)).
		Watches(&clusterv1.Cluster{}, handler.EnqueueRequestsFromMapFunc(r.relatedConfigs)).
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
