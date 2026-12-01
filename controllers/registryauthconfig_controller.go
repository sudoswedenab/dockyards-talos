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
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/handler"
)

// RegistryAuthApplier is the Kubernetes-independent node configuration boundary.
type RegistryAuthApplier interface {
	EnsureAuth(context.Context, string, []byte, string, registryauth.Credentials) (bool, error)
}

// +kubebuilder:rbac:groups=talos.dockyards.io,resources=registryauthconfigs,verbs=get;list;watch
// +kubebuilder:rbac:groups=talos.dockyards.io,resources=registryauthconfigs/status,verbs=get;patch;update
// +kubebuilder:rbac:groups=dockyards.io,resources=clusters;nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups=cluster.x-k8s.io,resources=clusters;machines,verbs=get;list;watch
// +kubebuilder:rbac:groups="",resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;list;watch;create;update;patch;delete

// RegistryAuthConfigReconciler distributes credentials to selected Dockyards
// Nodes, across clusters. It does not mutate bootstrap configuration or roll nodes.
type RegistryAuthConfigReconciler struct {
	client.Client
	// APIReader bypasses the cache for credentials, peers and target resolution.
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
		return ctrl.Result{}, nil // Retain credentials; no node-dependent finalizer.
	}
	base := config.DeepCopy()
	config.Status = talosv1.RegistryAuthConfigStatus{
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
			// Send required zero counters even when status is initially absent.
			if err := r.Status().Update(ctx, &config); err != nil {
				return ctrl.Result{}, err
			}
		}

		return ctrl.Result{RequeueAfter: delay}, nil
	}
	registry, err := registryauth.RegistryFromURL(config.Spec.URL, false)
	if err != nil {
		return finish("InvalidConfiguration", err.Error(), false)
	}
	selector, err := metav1.LabelSelectorAsSelector(&config.Spec.MachineSelector)
	if err != nil {
		return finish("InvalidConfiguration", "machineSelector is not a valid label selector", false)
	}
	if config.Spec.SecretRef.Name == "" {
		return finish("InvalidConfiguration", "secretRef.name is required", false)
	}
	targets, err := registryTargets(ctx, r.reader(), config.Namespace, selector)
	if err != nil {
		return ctrl.Result{}, err
	}
	config.Status.TargetedMachines = int32(len(targets))
	var secret corev1.Secret
	if err := r.reader().Get(ctx, client.ObjectKey{Namespace: config.Namespace, Name: config.Spec.SecretRef.Name}, &secret); err != nil {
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
		return finish("WaitingForMachines", "Waiting for matching Dockyards Nodes", false)
	}
	var configs talosv1.RegistryAuthConfigList
	if err := r.reader().List(ctx, &configs, client.InNamespace(config.Namespace)); err != nil {
		return ctrl.Result{}, err
	}
	var peers []registryPeer
	for _, other := range configs.Items {
		if other.Name == config.Name || !other.DeletionTimestamp.IsZero() {
			continue
		}
		otherRegistry, urlErr := registryauth.RegistryFromURL(other.Spec.URL, false)
		otherSelector, selectorErr := metav1.LabelSelectorAsSelector(&other.Spec.MachineSelector)
		if urlErr == nil && selectorErr == nil {
			peers = append(peers, registryPeer{registry: otherRegistry, selector: otherSelector})
		}
	}
	if base.Status.ObservedGeneration != config.Generation ||
		base.Status.TargetedMachines != config.Status.TargetedMachines ||
		base.Status.CredentialsSecretUID != config.Status.CredentialsSecretUID ||
		base.Status.CredentialsSecretResourceVersion != config.Status.CredentialsSecretResourceVersion {
		meta.SetStatusCondition(&config.Status.Conditions, metav1.Condition{
			Type: registryReadyCondition, Status: metav1.ConditionFalse, Reason: "Reconciling",
			Message: "Distributing registry credentials to selected Nodes", ObservedGeneration: config.Generation,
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
	conflicts := 0
	for _, target := range targets {
		if registryConflict(target, registry, peers) {
			conflicts++

			continue
		}
		err := applyRegistryTarget(ctx, r.Client, r.reader(), target, func(ctx context.Context, address string, talosConfig []byte) error {
			_, err := applier.EnsureAuth(ctx, address, talosConfig, registry, credentials)

			return err
		})
		if err != nil {
			// Never expose raw errors: Talos may include configuration credentials.
			ctrl.LoggerFrom(ctx).Info("registry authentication application pending", "node", target.node.Name, "registryAuthConfig", config.Name)

			continue
		}
		config.Status.AppliedMachines++
	}
	if conflicts > 0 {
		return finish("ConflictingConfiguration", fmt.Sprintf("%d selected Nodes also match another RegistryAuthConfig for this registry", conflicts), false)
	}
	if config.Status.AppliedMachines != config.Status.TargetedMachines {
		return finish("ApplicationPending", fmt.Sprintf("Configuration accepted by %d/%d selected Nodes; retrying unavailable or failed nodes", config.Status.AppliedMachines, len(targets)), false)
	}

	return finish("Applied", fmt.Sprintf("Configuration accepted by all %d selected Nodes", len(targets)), true)
}

func (r *RegistryAuthConfigReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&talosv1.RegistryAuthConfig{}).
		Watches(&talosv1.RegistryAuthConfig{}, handler.EnqueueRequestsFromMapFunc(r.relatedConfigs)).
		Watches(&dockyardsv1.Node{}, handler.EnqueueRequestsFromMapFunc(r.relatedConfigs)).
		Watches(&corev1.Secret{}, handler.EnqueueRequestsFromMapFunc(r.relatedConfigs)).
		Watches(&clusterv1.Machine{}, handler.EnqueueRequestsFromMapFunc(r.relatedConfigs)).
		Watches(&clusterv1.Cluster{}, handler.EnqueueRequestsFromMapFunc(r.relatedConfigs)).
		Watches(&dockyardsv1.Cluster{}, handler.EnqueueRequestsFromMapFunc(r.relatedConfigs)).
		Complete(r)
}

// Enqueue namespace peers even after label/selector changes stop matching.
// A Node, Secret or Machine event may affect configurations spanning clusters.
func (r *RegistryAuthConfigReconciler) relatedConfigs(ctx context.Context, obj client.Object) []ctrl.Request {
	var configs talosv1.RegistryAuthConfigList
	if err := r.List(ctx, &configs, client.InNamespace(obj.GetNamespace())); err != nil {
		return nil // Periodic reconciliation repairs missed events.
	}
	var requests []ctrl.Request
	for _, config := range configs.Items {
		requests = append(requests, ctrl.Request{NamespacedName: client.ObjectKeyFromObject(&config)})
	}

	return requests
}
