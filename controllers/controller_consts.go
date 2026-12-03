// Copyright 2025 Sudo Sweden AB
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

const (
	AnnotationTalosPlatformName    = "talos.dockyards.io/platform-name"
	AnnotationTalosSchematicID     = "talos.dockyards.io/schematic-id"
	machineConfigReconcilingReason = "Reconciling"
)

const (
	// Default image factory schematic id without any customizations
	DefaultSchematicID        = "376567988ad370138ad8b2698212367b8edcb69b5fd68c80be1f2ec7d603b4ba"
	TalosInstallerImageLegacy = "ghcr.io/siderolabs/installer"
	TalosInstallerImageBase   = "ghcr.io/siderolabs/installer-base"
)
