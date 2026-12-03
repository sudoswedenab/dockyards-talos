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
	"testing"

	dockyardsv1 "github.com/sudoswedenab/dockyards-backend/api/v1alpha3"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	clusterv1 "sigs.k8s.io/cluster-api/api/core/v1beta2"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func testDockyardsNodeForMachine(machine *clusterv1.Machine) *dockyardsv1.Node {
	return &dockyardsv1.Node{ObjectMeta: metav1.ObjectMeta{
		Namespace: machine.Namespace,
		Name:      machine.Spec.InfrastructureRef.Name,
		UID:       types.UID(machine.Name + "-node-uid"),
	}}
}

func authMachine(name, namespace, cluster, address string) *clusterv1.Machine {
	return &clusterv1.Machine{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: namespace},
		Spec: clusterv1.MachineSpec{
			ClusterName: cluster,
			InfrastructureRef: clusterv1.ContractVersionedObjectReference{
				Name: name + "-infra",
			},
		},
		Status: clusterv1.MachineStatus{Addresses: clusterv1.MachineAddresses{
			{Type: clusterv1.MachineInternalIP, Address: address},
		}},
	}
}

func TestExtractDockyardsNodeFromMachine(t *testing.T) {
	for _, name := range []string{"found", "missing", "no infrastructure reference", "wrong namespace", "deleting"} {
		t.Run(name, func(t *testing.T) {
			scheme := runtime.NewScheme()
			if err := dockyardsv1.AddToScheme(scheme); err != nil {
				t.Fatal(err)
			}
			machine := authMachine("worker", "org-a", "production", "10.0.0.2")
			node := testDockyardsNodeForMachine(machine)
			switch name {
			case "missing":
				// A Node named after the Machine is not a valid fallback.
				node.Name = machine.Name
			case "no infrastructure reference":
				machine.Spec.InfrastructureRef.Name = ""
			case "wrong namespace":
				node.Namespace = "org-b"
			case "deleting":
				now := metav1.Now()
				node.DeletionTimestamp = &now
				node.Finalizers = []string{"test"}
			}
			c := fake.NewClientBuilder().WithScheme(scheme).WithObjects(node).Build()
			got, err := extractDockyardsNodeFromMachine(t.Context(), c, machine)
			if name != "found" {
				if err == nil || got != nil {
					t.Fatal("resolved a missing, deleting, or unrelated Dockyards Node")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if client.ObjectKeyFromObject(got) != client.ObjectKeyFromObject(node) || got.UID != node.UID {
				t.Fatalf("incorrect Dockyards Node: %+v", got)
			}
		})
	}
}
