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
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kerrors "k8s.io/apimachinery/pkg/util/errors"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// RegistryAuthApplier is the Kubernetes-independent node configuration boundary.
type RegistryAuthApplier interface {
	EnsureAuth(context.Context, string, []byte, string, registryauth.Credentials) (bool, error)
}

// +kubebuilder:rbac:groups=talos.dockyards.io,resources=registryauthconfigs,verbs=get;list;watch
// +kubebuilder:rbac:groups=talos.dockyards.io,resources=registryauthconfigs/status,verbs=patch
// +kubebuilder:rbac:groups=dockyards.io,resources=clusters,verbs=get;list;watch
// +kubebuilder:rbac:groups=dockyards.io,resources=nodes,verbs=get;list;watch
// +kubebuilder:rbac:groups=core,resources=secrets,verbs=get;list;watch
// +kubebuilder:rbac:groups=coordination.k8s.io,resources=leases,verbs=get;create;update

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

func (r *RegistryAuthConfigReconciler) Reconcile(ctx context.Context, req ctrl.Request) (result ctrl.Result, reterr error) {
	var config talosv1.RegistryAuthConfig
	if err := r.Get(ctx, req.NamespacedName, &config); err != nil {
		return ctrl.Result{}, client.IgnoreNotFound(err)
	}
	if !config.DeletionTimestamp.IsZero() {
		return ctrl.Result{}, nil // Retain credentials; no node-dependent finalizer.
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
			Type: dockyardsv1.ReadyCondition, Status: status, Reason: reason, Message: message,
			ObservedGeneration: config.Generation,
		})

		return ctrl.Result{RequeueAfter: delay}, nil
	}
	registry, err := registryauth.RegistryFromURL(config.Spec.URL, false)
	if err != nil {
		return finish(InvalidConfigurationReason, err.Error(), false)
	}
	selector, err := metav1.LabelSelectorAsSelector(&config.Spec.MachineSelector)
	if err != nil {
		return finish(InvalidConfigurationReason, "machineSelector is not a valid label selector", false)
	}
	if config.Spec.SecretRef.Name == "" {
		return finish(InvalidConfigurationReason, "secretRef.name is required", false)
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
		return finish(WaitingForMachinesReason, "Waiting for matching Dockyards Nodes", false)
	}
	if previous.ObservedGeneration != config.Generation ||
		previous.TargetedMachines != config.Status.TargetedMachines ||
		previous.CredentialsSecretUID != config.Status.CredentialsSecretUID ||
		previous.CredentialsSecretResourceVersion != config.Status.CredentialsSecretResourceVersion {
		// Hide a stale Ready condition while new inputs are being applied.
		meta.SetStatusCondition(&config.Status.Conditions, metav1.Condition{
			Type: dockyardsv1.ReadyCondition, Status: metav1.ConditionFalse, Reason: ReconcilingReason,
			Message: "Distributing registry credentials to selected Nodes", ObservedGeneration: config.Generation,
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
		applier = &registryauth.Applier{}
	}
	for _, target := range targets {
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
	if config.Status.AppliedMachines != config.Status.TargetedMachines {
		return finish(ApplicationPendingReason, fmt.Sprintf("Configuration accepted by %d/%d selected Nodes; retrying unavailable or failed nodes", config.Status.AppliedMachines, len(targets)), false)
	}

	return finish(AppliedReason, fmt.Sprintf("Configuration accepted by all %d selected Nodes", len(targets)), true)
}

func (r *RegistryAuthConfigReconciler) SetupWithManager(mgr ctrl.Manager) error {
	return ctrl.NewControllerManagedBy(mgr).
		For(&talosv1.RegistryAuthConfig{}).
		Complete(r)
}
