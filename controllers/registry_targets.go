// Copyright 2026 Sudo Sweden AB
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"errors"
	"net"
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

// A target is a Dockyards Node, even if its addresses have not been reported yet.
type registryTarget struct {
	node dockyardsv1.Node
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
	var targets []registryTarget
	for _, node := range nodes.Items {
		if node.DeletionTimestamp.IsZero() {
			targets = append(targets, registryTarget{node: node})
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
// The Node supplies both its addresses and cluster label; no CAPI resources are
// needed. Nodes without connectivity information are retried, never guessed.
func applyRegistryTarget(ctx context.Context, c client.Client, reader client.Reader, target registryTarget, apply func(context.Context, string, []byte) error) error {
	if !target.node.DeletionTimestamp.IsZero() || isRegistryPaused(&target.node) {
		return errors.New("node is paused or deleting")
	}
	clusterName := target.node.Labels[dockyardsv1.LabelClusterName]
	if clusterName == "" {
		return errors.New("waiting for the node's dockyards.io/cluster-name label")
	}
	address, err := registryNodeAddress(&target.node)
	if err != nil {
		return err
	}
	key := client.ObjectKey{Namespace: target.node.Namespace, Name: clusterName}
	var cluster dockyardsv1.Cluster
	if err := reader.Get(ctx, key, &cluster); err != nil {
		return err
	}
	if !cluster.DeletionTimestamp.IsZero() || isRegistryPaused(&cluster) {
		return errors.New("dockyards cluster is paused or deleting")
	}
	var secret corev1.Secret
	if err := reader.Get(ctx, client.ObjectKey{
		Namespace: target.node.Namespace, Name: clusterName + "-talosconfig",
	}, &secret); err != nil {
		return err
	}
	talosConfig := secret.Data["talosconfig"]
	if len(talosConfig) == 0 {
		return errors.New("cluster Talos Secret is missing the talosconfig key")
	}
	locker := configlock.Locker{Client: c, Reader: reader}

	return locker.WithNode(ctx, &target.node, func(ctx context.Context) error {
		return apply(ctx, address, talosConfig)
	})
}

func registryNodeAddress(node *dockyardsv1.Node) (string, error) {
	for _, address := range node.Status.Addresses {
		if ip := net.ParseIP(address); ip != nil {
			return ip.String(), nil
		}
	}

	return "", errors.New("waiting for a valid IP in node status.addresses")
}

func isRegistryPaused(object metav1.Object) bool {
	_, paused := object.GetAnnotations()[clusterv1.PausedAnnotation]

	return paused
}
