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
	"github.com/sudoswedenab/dockyards-talos/internal/registryauth"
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

// RegistryAuthApplier is the Kubernetes-independent node configuration boundary.
type RegistryAuthApplier interface {
	EnsureAuth(context.Context, string, []byte, string, registryauth.Credentials) (bool, error)
}

// +kubebuilder:rbac:groups=talos.dockyards.io,resources=registryauthconfigs,verbs=get;list;watch;patch;update
// +kubebuilder:rbac:groups=talos.dockyards.io,resources=registryauthconfigs/status,verbs=get;patch;update
// +kubebuilder:rbac:groups=dockyards.io,resources=clusters,verbs=get;list;watch
// +kubebuilder:rbac:groups=dockyards.io,resources=nodes,verbs=get
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=clusters,verbs=get;list;watch
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=machines,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;watch;create;update;patch;delete

// RegistryAuthConfigReconciler distributes credentials to both worker and control
// plane Machines. It never updates CAPI bootstrap configuration or rolls nodes.
type RegistryAuthConfigReconciler struct {
	client.Client
	// APIReader bypasses the cache for Secrets and distributed configuration locks.
	APIReader client.Reader
	Applier   RegistryAuthApplier
}

func (r *RegistryAuthConfigReconciler) reader() client.Reader {
	if r.APIReader != nil {
		return r.APIReader
	}

	return r.Client
}

func (r *RegistryAuthConfigReconciler) Reconcile(ctx context.Context, req ctrl.Request) (ctrl.Result, error) {
	var config talosv1.RegistryAuthConfig
	if err := r.Get(ctx, req.NamespacedName, &config); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !config.DeletionTimestamp.IsZero() {
		// Retain node credentials: Kubernetes GC must not depend on node reachability.
		return ctrl.Result{}, nil
	}
	base := config.DeepCopy()
	config.Status = talosv1.RegistryAuthConfigStatus{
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
			// A merge diff against a newly created typed object drops unchanged
			// zero counters, even though those fields are absent on the server
			// and required by the CRD. Update sends the complete status and uses
			// resourceVersion for optimistic concurrency.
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

	if config.Spec.ClusterRef.Name == "" || config.Spec.CredentialsSecretRef.Name == "" {
		return finish("InvalidConfiguration", "Cluster and credential Secret references are required", false)
	}
	if err := registryauth.ValidateRegistry(config.Spec.Registry); err != nil {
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
		// Do not block deletion of the Cluster; no finalizer needs foreground GC.
		if err := controllerutil.SetControllerReference(&cluster, &config, r.Scheme(), controllerutil.WithBlockOwnerDeletion(false)); err != nil {
			return ctrl.Result{}, err
		}
		if err := r.Patch(ctx, &config, client.MergeFrom(before)); err != nil {
			return ctrl.Result{}, err
		}
		// Refresh metadata without replacing the original status patch base.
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

	// A registry endpoint is an exclusive node-wide setting, not last-writer-wins.
	var configs talosv1.RegistryAuthConfigList
	if err := r.reader().List(ctx, &configs, client.InNamespace(config.Namespace)); err != nil {
		return ctrl.Result{}, err
	}
	for _, other := range configs.Items {
		if other.Name != config.Name && other.DeletionTimestamp.IsZero() &&
			other.Spec.ClusterRef.Name == config.Spec.ClusterRef.Name && other.Spec.Registry == config.Spec.Registry {
			return finish("ConflictingConfiguration", "Multiple RegistryAuthConfigs target this cluster and registry", false)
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

	var secret corev1.Secret
	if err := r.reader().Get(ctx, client.ObjectKey{Namespace: config.Namespace, Name: config.Spec.CredentialsSecretRef.Name}, &secret); err != nil {
		if apierrors.IsNotFound(err) {
			return finish("CredentialsUnavailable", "The referenced credential Secret does not exist", false)
		}

		return ctrl.Result{}, err
	}
	config.Status.CredentialsSecretUID = string(secret.UID)
	config.Status.CredentialsSecretResourceVersion = secret.ResourceVersion
	credentials := registryauth.Credentials{
		Username: string(secret.Data["username"]), Password: string(secret.Data["password"]),
		Auth: string(secret.Data["auth"]), IdentityToken: string(secret.Data["identityToken"]),
	}
	if err := credentials.Validate(); err != nil {
		return finish("InvalidCredentials", err.Error(), false)
	}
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

	if base.Status.ObservedGeneration != config.Generation ||
		base.Status.CredentialsSecretUID != config.Status.CredentialsSecretUID ||
		base.Status.CredentialsSecretResourceVersion != config.Status.CredentialsSecretResourceVersion ||
		base.Status.TargetedMachines != config.Status.TargetedMachines {
		// Publish rotation/provisioning progress before contacting nodes. Otherwise
		// a long-running rollout of credentials could leave stale Ready=True visible.
		meta.SetStatusCondition(&config.Status.Conditions, metav1.Condition{
			Type: "Ready", Status: metav1.ConditionFalse, Reason: "Reconciling",
			Message: "Distributing registry credentials to target Machines", ObservedGeneration: config.Generation,
		})
		if err := r.Status().Update(ctx, &config); err != nil {
			return ctrl.Result{}, err
		}
		base = config.DeepCopy()
	}

	applier := r.Applier
	if applier == nil {
		applier = &registryauth.Applier{}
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
			_, err := applier.EnsureAuth(ctx, node.Address, talosConfig, config.Spec.Registry, credentials)

			return err
		})
		if err != nil {
			// Never log server/patch errors: they may contain credentials.
			ctrl.LoggerFrom(ctx).Info("registry authentication application pending", "machine", machine.Name, "registryAuthConfig", config.Name)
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

func (r *RegistryAuthConfigReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&talosv1.RegistryAuthConfig{}).
		Watches(&talosv1.RegistryAuthConfig{}, handler.EnqueueRequestsFromMapFunc(r.relatedConfigs)).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.relatedConfigs)).
		Watches(&clusterv1.Machine{}, handler.EnqueueRequestsFromMapFunc(r.relatedConfigs)).
		Watches(&clusterv1.Cluster{}, handler.EnqueueRequestsFromMapFunc(r.relatedConfigs)).
		Watches(&dockyardsv1.Cluster{}, handler.EnqueueRequestsFromMapFunc(r.relatedConfigs)).
		Complete(r)
}

// relatedConfigs includes peers so conflicts resolve promptly after deletion,
// and both Secret types so rotation of either credential triggers reconciliation.
func (r *RegistryAuthConfigReconciler) relatedConfigs(ctx context.Context, obj client.Object) []ctrl.Request {
	var configs talosv1.RegistryAuthConfigList
	if err := r.List(ctx, &configs, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil // Periodic reconciliation also repairs missed events.
	}
	var requests []ctrl.Request
	for _, config := range configs.Items {
		match := false
		switch source := obj.(type) {
		case *corev1.Secret:
			match = config.Spec.CredentialsSecretRef.Name == source.Name || config.Spec.ClusterRef.Name+"-talosconfig" == source.Name
		case *clusterv1.Machine:
			match = config.Spec.ClusterRef.Name == source.Spec.ClusterName
		case *clusterv1.Cluster, *dockyardsv1.Cluster:
			match = config.Spec.ClusterRef.Name == obj.GetName()
		case *talosv1.RegistryAuthConfig:
			match = config.Name != source.Name && config.Spec.ClusterRef.Name == source.Spec.ClusterRef.Name && config.Spec.Registry == source.Spec.Registry
		}
		if match {
			requests = append(requests, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&config)})
		}
	}

	return requests
}
