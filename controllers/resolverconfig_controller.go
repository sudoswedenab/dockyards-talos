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
	"github.com/sudoswedenab/dockyards-talos/internal/resolverconfig"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/builder"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/controller/controllerutil"
	"sigs.k8s.io/controller-runtime/pkg/handler"
	"sigs.k8s.io/controller-runtime/pkg/predicate"
)

// ResolverApplier is the node configuration boundary.
type ResolverApplier interface {
	EnsureResolver(context.Context, string, []byte, resolverconfig.Settings) (bool, error)
}

// +kubebuilder:rbac:groups=talos.dockyards.io,resources=resolverconfigs,verbs=get;list;watch;patch;update
// +kubebuilder:rbac:groups=talos.dockyards.io,resources=resolverconfigs/status,verbs=get;patch;update
// +kubebuilder:rbac:groups=dockyards.io,resources=clusters,verbs=get;list;watch
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=clusters;machines,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;watch;create;update;patch;delete

// ResolverConfigReconciler distributes resolver settings to every worker and
// control-plane Machine. It does not modify bootstrap templates or roll nodes.
type ResolverConfigReconciler struct {
	client.Client
	// APIReader bypasses the cache for credentials, conflict checks, and locks.
	APIReader client.Reader
	Applier   ResolverApplier
}

func (r *ResolverConfigReconciler) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}

	return r.Client
}

func (r *ResolverConfigReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var config talosv1.ResolverConfig
	if err := r.Get(ctx, req.NamespacedName, &config); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !config.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil // Retain DNS configuration; no node-dependent finalizer.
	}
	base := config.DeepCopy()
	config.Status = talosv1.ResolverConfigStatus{
		ObservedGeneration: config.Generation,
		Conditions:         append([]metav1.Condition(nil), config.Status.Conditions...),
	}
	finish := func(reason, message string, ready bool) (ctrl.Result, error) {
		status := metav1.ConditionFalse
		if ready {
			status = metav1.ConditionTrue
		}
		meta.SetStatusCondition(&config.Status.Conditions, metav1.Condition{
			Type: "Ready", Status: status, Reason: reason, Message: message,
			ObservedGeneration: config.Generation,
		})
		if !reflect.DeepEqual(base.Status, config.Status) {
			if err := r.Status().Patch(ctx, &config, client.MergeFrom(base)); err != nil {
				return ctrl.Result{}, err
			}
		}
		delay := 30 * time.Second
		if ready {
			delay = 5 * time.Minute
		}

		return ctrl.Result{RequeueAfter: delay}, nil
	}

	settings := resolverconfig.Settings{
		SearchDomains: config.Spec.SearchDomains.Domains, DisableDefault: config.Spec.SearchDomains.DisableDefault,
	}
	for _, server := range config.Spec.Nameservers {
		settings.Nameservers = append(settings.Nameservers, server.Address)
	}
	if config.Spec.ClusterRef.Name == "" {
		return finish("InvalidConfiguration", "spec.clusterRef.name is required", false)
	}
	if err := settings.Validate(); err != nil {
		return finish("InvalidConfiguration", err.Error(), false)
	}
	var cluster dockyardsv1.Cluster
	key := client.ObjectKey{Namespace: config.Namespace, Name: config.Spec.ClusterRef.Name}
	if err := r.Get(ctx, key, &cluster); err != nil {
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
		desiredStatus := config.Status
		if err := controllerutil.SetControllerReference(&cluster, &config, r.Scheme(), controllerutil.WithBlockOwnerDeletion(false)); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.Patch(ctx, &config, client.MergeFrom(before)); err != nil {
			return ctrl.Result{}, err
		}
		// A metadata patch response contains the persisted status, not our
		// in-memory progress; preserve the latter for the status subresource.
		config.Status = desiredStatus
		base.ResourceVersion = config.ResourceVersion
		base.OwnerReferences = config.OwnerReferences
	}
	var capiCluster clusterv1.Cluster
	if err := r.Get(ctx, key, &capiCluster); err != nil {
		if apierrors.IsNotFound(err) {
			return finish("WaitingForCluster", "Waiting for the corresponding CAPI Cluster", false)
		}

		return ctrl.Result{}, err
	}
	if !capiCluster.DeletionTimestamp.IsZero() {
		return finish("ClusterDeleting", "The corresponding CAPI Cluster is being deleted", false)
	}
	if _, paused := cluster.Annotations[clusterv1.PausedAnnotation]; paused {
		return finish("Paused", "The Dockyards Cluster is paused", false)
	}
	if _, paused := capiCluster.Annotations[clusterv1.PausedAnnotation]; paused || (capiCluster.Spec.Paused != nil && *capiCluster.Spec.Paused) {
		return finish("Paused", "The CAPI Cluster is paused", false)
	}
	// Talos has one resolver document per node, so multiple owners would fight.
	var configs talosv1.ResolverConfigList
	if err := r.reader().List(ctx, &configs, client.InNamespace(config.Namespace)); err != nil {
		return ctrl.Result{}, err
	}
	for _, other := range configs.Items {
		if other.Name != config.Name && other.DeletionTimestamp.IsZero() && other.Spec.ClusterRef.Name == cluster.Name {
			return finish("ConflictingConfiguration", "Multiple ResolverConfigs target this cluster", false)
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
	var secret corev1.Secret
	if err := r.reader().Get(ctx, client.ObjectKey{Namespace: config.Namespace, Name: cluster.Name + "-talosconfig"}, &secret); err != nil {
		if apierrors.IsNotFound(err) {
			return finish("TalosConfigUnavailable", "Waiting for the cluster Talos API credential Secret", false)
		}

		return ctrl.Result{}, err
	}
	credentials := secret.Data["talosconfig"]
	if len(credentials) == 0 {
		return finish("TalosConfigUnavailable", "Cluster Talos Secret is missing the talosconfig key", false)
	}
	// Publish progress before node I/O rather than leaving a stale Ready=True
	// visible throughout an update or provisioning of new nodes.
	if base.Status.ObservedGeneration != config.Generation || base.Status.TargetedMachines != config.Status.TargetedMachines {
		meta.SetStatusCondition(&config.Status.Conditions, metav1.Condition{
			Type: "Ready", Status: metav1.ConditionFalse, Reason: "Reconciling",
			Message: "Checking resolver configuration on target Machines", ObservedGeneration: config.Generation,
		})
		if err := r.Status().Patch(ctx, &config, client.MergeFrom(base)); err != nil {
			return ctrl.Result{}, err
		}
		base = config.DeepCopy()
	}

	applier := r.Applier
	if applier == nil {
		applier = &resolverconfig.Applier{}
	}
	locker := configlock.Locker{Client: r.Client, Reader: r.reader()}
	for i := range targets {
		machine := &targets[i]
		if _, paused := machine.Annotations[clusterv1.PausedAnnotation]; paused {
			continue
		}
		node, err := extractNodeFromMachine(machine)
		if err != nil {
			continue
		}
		err = locker.WithMachine(ctx, machine, func(ctx context.Context) error {
			_, err := applier.EnsureResolver(ctx, node.Address, credentials, settings)

			return err
		})
		if err != nil {
			// Never log server payloads; machine config can include credentials.
			ctrl.LoggerFrom(ctx).Info("resolver application pending", "machine", machine.Name, "resolverConfig", config.Name)

			continue
		}
		config.Status.AppliedMachines++
	}
	if config.Status.AppliedMachines != config.Status.TargetedMachines {
		return finish("ApplicationPending", fmt.Sprintf("Configuration accepted by %d/%d Machines; retrying unavailable, paused, or failed nodes", config.Status.AppliedMachines, len(targets)), false)
	}

	return finish("Applied", fmt.Sprintf("Configuration accepted by all %d Machines", len(targets)), true)
}

func (r *ResolverConfigReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&talosv1.ResolverConfig{}, builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&talosv1.ResolverConfig{}, handler.EnqueueRequestsFromMapFunc(r.resolverRelatedConfigs), builder.WithPredicates(predicate.GenerationChangedPredicate{})).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.resolverRelatedConfigs)).
		Watches(&clusterv1.Machine{}, handler.EnqueueRequestsFromMapFunc(r.resolverRelatedConfigs)).
		Watches(&clusterv1.Cluster{}, handler.EnqueueRequestsFromMapFunc(r.resolverRelatedConfigs)).
		Watches(&dockyardsv1.Cluster{}, handler.EnqueueRequestsFromMapFunc(r.resolverRelatedConfigs)).
		Complete(r)
}

func (r *ResolverConfigReconciler) resolverRelatedConfigs(ctx context.Context, obj client.Object) []ctrl.Request {
	var configs talosv1.ResolverConfigList
	if err := r.List(ctx, &configs, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil // Periodic reconciliation repairs missed events.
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
		case *talosv1.ResolverConfig:
			match = config.Name != source.Name && config.Spec.ClusterRef.Name == source.Spec.ClusterRef.Name
		}
		if match {
			requests = append(requests, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&config)})
		}
	}

	return requests
}
