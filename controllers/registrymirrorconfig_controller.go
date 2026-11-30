// Copyright 2026 Sudo Sweden AB
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"fmt"
	"reflect"
	"sort"
	"time"

	dockyardsv1 "github.com/sudoswedenab/dockyards-backend/api/v1alpha3"
	talosv1 "github.com/sudoswedenab/dockyards-talos/api/v1alpha3"
	"github.com/sudoswedenab/dockyards-talos/internal/configlock"
	"github.com/sudoswedenab/dockyards-talos/internal/registrymirror"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
)

// RegistryMirrorApplier is the Kubernetes-independent node configuration boundary.
type RegistryMirrorApplier interface {
	EnsureMirror(context.Context, string, []byte, string, registrymirror.Mirror) (bool, error)
}

const registryMirrorReadyCondition = "Ready"

// +kubebuilder:rbac:groups=talos.dockyards.io,resources=registrymirrorconfigs,verbs=get;list;watch;patch;update
// +kubebuilder:rbac:groups=talos.dockyards.io,resources=registrymirrorconfigs/status,verbs=get;patch;update
// +kubebuilder:rbac:groups=dockyards.io,resources=clusters,verbs=get;list;watch
// +kubebuilder:rbac:groups=dockyards.io,resources=nodes,verbs=get
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=clusters,verbs=get;list;watch
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=machines,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;watch;create;update;patch;delete

// RegistryMirrorConfigReconciler distributes mirrors to both worker and control
// plane Machines. It never updates CAPI bootstrap configuration or rolls nodes.
type RegistryMirrorConfigReconciler struct {
	client.Client
	// APIReader bypasses the cache for Secrets and distributed configuration locks.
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
		// Retain mirrors: Kubernetes GC must not depend on node reachability.
		return ctrl.Result{}, nil
	}
	base := config.DeepCopy()
	config.Status = talosv1.RegistryMirrorConfigStatus{
		ObservedGeneration: config.Generation,
		Conditions:         append([]metav1.Condition(nil), config.Status.Conditions...),
	}
	finish := func(reason, message string, ready bool) (ctrl.Result, error) {
		status := metav1.ConditionFalse
		if ready {
			status = metav1.ConditionTrue
		}
		meta.SetStatusCondition(&config.Status.Conditions, metav1.Condition{
			Type: registryMirrorReadyCondition, Status: status, Reason: reason, Message: message,
			ObservedGeneration: config.Generation,
		})
		if !reflect.DeepEqual(base.Status, config.Status) {
			// Send complete status so required zero counters are present on the
			// initial update, just as in RegistryAuthConfig reconciliation.
			if err := r.Status().Update(ctx, &config); err != nil {
				return ctrl.Result{}, err
			}
		}
		delay := 30 * time.Second
		if ready {
			delay = 5 * time.Minute
		}

		return ctrl.Result{RequeueAfter: delay}, nil
	}

	if config.Spec.ClusterRef.Name == "" {
		return finish("InvalidConfiguration", "Cluster reference is required", false)
	}
	mirror := registrymirror.Mirror{SkipFallback: config.Spec.SkipFallback}
	for _, endpoint := range config.Spec.Endpoints {
		mirror.Endpoints = append(mirror.Endpoints, registrymirror.Endpoint{
			URL: endpoint.URL, OverridePath: endpoint.OverridePath,
		})
	}
	if err := mirror.Validate(config.Spec.Registry); err != nil {
		return finish("InvalidConfiguration", err.Error(), false)
	}
	var cluster dockyardsv1.Cluster
	if err := r.Get(ctx, client.ObjectKey{Namespace: config.Namespace, Name: config.Spec.ClusterRef.Name}, &cluster); err != nil {
		if apierrors.IsNotFound(err) {
			return finish("ClusterNotFound", "Waiting for the referenced Dockyards Cluster", false)
		}

		return ctrl.Result{}, err
	}
	if !cluster.DeletionTimestamp.IsZero() {
		return finish("ClusterDeleting", "The target cluster is being deleted", false)
	}
	if metav1.GetControllerOf(&config) != nil && !metav1.IsControlledBy(&config, &cluster) {
		return finish("OwnerConflict", "Resource is controlled by a different owner", false)
	}
	if !metav1.IsControlledBy(&config, &cluster) {
		before := config.DeepCopy()
		status := config.Status
		if err := controllerutil.SetControllerReference(&cluster, &config, r.Scheme(), controllerutil.WithBlockOwnerDeletion(false)); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.Patch(ctx, &config, client.MergeFrom(before)); err != nil {
			return ctrl.Result{}, err
		}
		// Patch refreshes the object from the API, including the old status.
		config.Status = status
		base.ResourceVersion = config.ResourceVersion
		base.OwnerReferences = config.OwnerReferences
	}
	var capiCluster clusterv1.Cluster
	if err := r.Get(ctx, client.ObjectKeyFromObject(&cluster), &capiCluster); err != nil {
		if apierrors.IsNotFound(err) {
			return finish("WaitingForCluster", "Waiting for the corresponding CAPI Cluster", false)
		}

		return ctrl.Result{}, err
	}
	if _, paused := cluster.Annotations[clusterv1.PausedAnnotation]; paused {
		return finish("Paused", "The Dockyards Cluster is paused", false)
	}
	if _, paused := capiCluster.Annotations[clusterv1.PausedAnnotation]; paused || (capiCluster.Spec.Paused != nil && *capiCluster.Spec.Paused) {
		return finish("Paused", "The CAPI Cluster is paused", false)
	}
	if !capiCluster.DeletionTimestamp.IsZero() {
		return finish("ClusterDeleting", "The corresponding CAPI Cluster is being deleted", false)
	}

	// Wildcard and registry-specific documents may coexist; only identical
	// registry names conflict, matching Talos' registry selection semantics.
	var configs talosv1.RegistryMirrorConfigList
	if err := r.reader().List(ctx, &configs, client.InNamespace(config.Namespace)); err != nil {
		return ctrl.Result{}, err
	}
	for _, other := range configs.Items {
		if other.Name != config.Name && other.DeletionTimestamp.IsZero() &&
			other.Spec.ClusterRef.Name == config.Spec.ClusterRef.Name && other.Spec.Registry == config.Spec.Registry {
			return finish("ConflictingConfiguration", "Multiple RegistryMirrorConfigs target this cluster and registry", false)
		}
	}

	var machines clusterv1.MachineList
	if err := r.List(ctx, &machines, client.InNamespace(config.Namespace)); err != nil {
		return ctrl.Result{}, err
	}
	var targets []clusterv1.Machine
	for _, machine := range machines.Items {
		if machine.Spec.ClusterName == cluster.Name && machine.DeletionTimestamp.IsZero() {
			targets = append(targets, machine)
		}
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].Name < targets[j].Name })
	config.Status.TargetedMachines = int32(len(targets))
	if len(targets) == 0 {
		return finish("WaitingForMachines", "Waiting for target Machines", false)
	}

	var talosSecret corev1.Secret
	if err := r.reader().Get(ctx, client.ObjectKey{Namespace: config.Namespace, Name: cluster.Name + "-talosconfig"}, &talosSecret); err != nil {
		if apierrors.IsNotFound(err) {
			return finish("TalosConfigUnavailable", "Waiting for the cluster Talos API credential Secret", false)
		}

		return ctrl.Result{}, err
	}
	talosConfig := talosSecret.Data["talosconfig"]
	if len(talosConfig) == 0 {
		return finish("TalosConfigUnavailable", "Cluster Talos Secret is missing the talosconfig key", false)
	}
	if base.Status.ObservedGeneration != config.Generation || base.Status.TargetedMachines != config.Status.TargetedMachines {
		meta.SetStatusCondition(&config.Status.Conditions, metav1.Condition{
			Type: registryMirrorReadyCondition, Status: metav1.ConditionFalse, Reason: "Reconciling",
			Message: "Distributing registry mirrors to target Machines", ObservedGeneration: config.Generation,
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
	locker := configlock.Locker{Client: r.Client, Reader: r.reader()}
	failed := 0
	for i := range targets {
		machine := &targets[i]
		if _, paused := machine.Annotations[clusterv1.PausedAnnotation]; paused {
			failed++

			continue
		}
		node, err := extractNodeFromMachine(machine)
		if err != nil {
			failed++

			continue
		}
		dockyardsNode, err := extractDockyardsNodeFromMachine(ctx, r.reader(), machine)
		if err != nil {
			failed++

			continue
		}
		err = locker.WithNode(ctx, dockyardsNode, func(ctx context.Context) error {
			_, err := applier.EnsureMirror(ctx, node.Address, talosConfig, config.Spec.Registry, mirror)

			return err
		})
		if err != nil {
			// Raw Talos errors can contain credentials from unrelated documents.
			ctrl.LoggerFrom(ctx).Info("registry mirror application pending", "machine", machine.Name, "registryMirrorConfig", config.Name)
			failed++

			continue
		}
		config.Status.AppliedMachines++
	}
	if failed > 0 {
		return finish("ApplicationPending", fmt.Sprintf("Configuration accepted by %d/%d Machines; retrying unavailable or failed nodes", config.Status.AppliedMachines, len(targets)), false)
	}

	return finish("Applied", fmt.Sprintf("Configuration accepted by all %d Machines", len(targets)), true)
}

func (r *RegistryMirrorConfigReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&talosv1.RegistryMirrorConfig{}).
		Watches(&talosv1.RegistryMirrorConfig{}, handler.EnqueueRequestsFromMapFunc(r.relatedConfigs)).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.relatedConfigs)).
		Watches(&clusterv1.Machine{}, handler.EnqueueRequestsFromMapFunc(r.relatedConfigs)).
		Watches(&clusterv1.Cluster{}, handler.EnqueueRequestsFromMapFunc(r.relatedConfigs)).
		Watches(&dockyardsv1.Cluster{}, handler.EnqueueRequestsFromMapFunc(r.relatedConfigs)).
		Complete(r)
}

// relatedConfigs includes peers so conflicts resolve promptly after deletion,
// and the Talos Secret so API credential rotation triggers reconciliation.
func (r *RegistryMirrorConfigReconciler) relatedConfigs(ctx context.Context, obj client.Object) []ctrl.Request {
	var configs talosv1.RegistryMirrorConfigList
	if err := r.List(ctx, &configs, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil // Periodic reconciliation also repairs missed events.
	}
	var requests []ctrl.Request
	for _, config := range configs.Items {
		match := false
		switch source := obj.(type) {
		case *corev1.Secret:
			match = config.Spec.ClusterRef.Name+"-talosconfig" == source.Name
		case *clusterv1.Machine:
			match = config.Spec.ClusterRef.Name == source.Spec.ClusterName
		case *clusterv1.Cluster, *dockyardsv1.Cluster:
			match = config.Spec.ClusterRef.Name == obj.GetName()
		case *talosv1.RegistryMirrorConfig:
			match = config.Name != source.Name && config.Spec.ClusterRef.Name == source.Spec.ClusterRef.Name && config.Spec.Registry == source.Spec.Registry
		}
		if match {
			requests = append(requests, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&config)})
		}
	}

	return requests
}
