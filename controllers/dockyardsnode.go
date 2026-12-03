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
