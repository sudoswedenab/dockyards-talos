// Copyright 2026 Sudo Sweden AB
// SPDX-License-Identifier: Apache-2.0

package controllers

import (
	"context"
	"fmt"

	dockyardsv1 "github.com/sudoswedenab/dockyards-backend/api/v1alpha3"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// extractDockyardsNodeFromMachine follows dockyards-cluster-api's naming
// convention: the Dockyards Node is named after the infrastructure reference,
// in the Machine's namespace. Never fall back to a Machine-specific lock.
func extractDockyardsNodeFromMachine(ctx context.Context, reader client.Reader, machine *clusterv1.Machine) (*dockyardsv1.Node, error) {
	if machine.Spec.InfrastructureRef.Name == "" {
		return nil, fmt.Errorf("machine %s has no infrastructure reference yet", machine.Name)
	}
	key := client.ObjectKey{Namespace: machine.Namespace, Name: machine.Spec.InfrastructureRef.Name}
	var node dockyardsv1.Node
	if err := reader.Get(ctx, key, &node); err != nil {
		return nil, fmt.Errorf("get Dockyards Node %s: %w", key, err)
	}
	if !node.DeletionTimestamp.IsZero() {
		return nil, fmt.Errorf("dockyards Node %s is being deleted", key)
	}

	return &node, nil
}
