// Copyright 2026 Sudo Sweden AB
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"errors"
	"sort"

	dockyardsv1 "github.com/sudoswedenab/dockyards-backend/api/v1alpha3"
	"github.com/sudoswedenab/dockyards-talos/internal/configlock"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const registryReadyCondition = "Ready"

// A target is a Dockyards Node, even if it has no usable CAPI Machine yet.
type registryTarget struct {
	node     dockyardsv1.Node
	machines []clusterv1.Machine
}

type registryPeer struct {
	selector labels.Selector
	registry string
}

func registryTargets(ctx context.Context, reader client.Reader, namespace string, selector labels.Selector) ([]registryTarget, error) {
	var nodes dockyardsv1.NodeList
	if err := reader.List(ctx, &nodes, client.InNamespace(namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return nil, err
	}
	if len(nodes.Items) == 0 {
		return nil, nil
	}
	var machines clusterv1.MachineList
	if err := reader.List(ctx, &machines, client.InNamespace(namespace)); err != nil {
		return nil, err
	}
	byNode := map[string][]clusterv1.Machine{}
	for _, machine := range machines.Items {
		if machine.DeletionTimestamp.IsZero() && machine.Spec.InfrastructureRef.Name != "" {
			byNode[machine.Spec.InfrastructureRef.Name] = append(byNode[machine.Spec.InfrastructureRef.Name], machine)
		}
	}
	var targets []registryTarget
	for _, node := range nodes.Items {
		if node.DeletionTimestamp.IsZero() {
			targets = append(targets, registryTarget{node: node, machines: byNode[node.Name]})
		}
	}
	sort.Slice(targets, func(i, j int) bool { return targets[i].node.Name < targets[j].node.Name })

	return targets, nil
}

func registryConflict(target registryTarget, registry string, peers []registryPeer) bool {
	for _, peer := range peers {
		if peer.registry == registry && peer.selector.Matches(labels.Set(target.node.Labels)) {
			return true
		}
	}

	return false
}

// applyRegistryTarget resolves credentials independently for each Node's cluster.
// The CAPI Machine supplies the cluster and address; selectors apply to the
// Dockyards Node only. Missing/ambiguous Machines are retried, never guessed.
func applyRegistryTarget(ctx context.Context, c client.Client, reader client.Reader, target registryTarget, apply func(context.Context, string, []byte) error) error {
	if len(target.machines) != 1 || isRegistryPaused(&target.node) {
		return errors.New("waiting for an unpaused Node with exactly one live Machine")
	}
	machine := &target.machines[0]
	if isRegistryPaused(machine) || machine.Spec.ClusterName == "" {
		return errors.New("waiting for an unpaused Machine assigned to a cluster")
	}
	key := client.ObjectKey{Namespace: target.node.Namespace, Name: machine.Spec.ClusterName}
	var cluster dockyardsv1.Cluster
	if err := reader.Get(ctx, key, &cluster); err != nil {
		return err
	}
	if !cluster.DeletionTimestamp.IsZero() || isRegistryPaused(&cluster) {
		return errors.New("dockyards cluster is paused or deleting")
	}
	var capiCluster clusterv1.Cluster
	if err := reader.Get(ctx, key, &capiCluster); err != nil {
		return err
	}
	if !capiCluster.DeletionTimestamp.IsZero() || isRegistryPaused(&capiCluster) ||
		(capiCluster.Spec.Paused != nil && *capiCluster.Spec.Paused) {
		return errors.New("capi cluster is paused or deleting")
	}
	node, err := extractNodeFromMachine(machine)
	if err != nil {
		return err
	}
	var secret corev1.Secret
	if err := reader.Get(ctx, client.ObjectKey{
		Namespace: machine.Namespace, Name: machine.Spec.ClusterName + "-talosconfig",
	}, &secret); err != nil {
		return err
	}
	talosConfig := secret.Data["talosconfig"]
	if len(talosConfig) == 0 {
		return errors.New("cluster Talos Secret is missing the talosconfig key")
	}
	locker := configlock.Locker{Client: c, Reader: reader}

	return locker.WithNode(ctx, &target.node, func(ctx context.Context) error {
		return apply(ctx, node.Address, talosConfig)
	})
}

func isRegistryPaused(object metav1.Object) bool {
	_, paused := object.GetAnnotations()[clusterv1.PausedAnnotation]

	return paused
}
