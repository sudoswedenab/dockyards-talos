# Dockyards Talos

`dockyards-talos` is a controller-runtime based component for Talos-related control-plane tasks in Dockyards.

It currently bundles four main areas of functionality:

- `Release` reconciliation for Dockyards release metadata (`dockyards.io/v1alpha3`)
- `LinkConfig` reconciliation for Talos node routes (`talos.dockyards.io/v1alpha3`)
- `ResolverConfig` reconciliation for cluster-wide Talos DNS settings (`talos.dockyards.io/v1alpha3`)
- optional Talos discovery gRPC service

## What This Component Runs

Primary manager binary:

- `cmd/dockyards-talos/main.go`
  - runs the controller manager
  - runs `DockyardsReleaseReconciler`
  - runs `LinkConfigReconciler`
  - runs `ResolverConfigReconciler`
  - can optionally enable webhook handling
  - can optionally host discovery service in-process (`--enable-discovery-service=true`)

Standalone discovery binary:

- `cmd/discovery-service/main.go`
  - runs only the discovery gRPC service

## LinkConfig Routes Reconciler

The merged routes functionality from `dockyards-talos-routes` is now part of this component.

It includes:

- API types for `talos.dockyards.io/v1alpha3` `LinkConfig` (`api/v1alpha3`)
- `LinkConfigReconciler` (`controllers/linkconfig_controller.go`)
- Talos injector implementation (`internal/routes`)
- CRD and RBAC manifests under `config/`

### Expected LinkConfig Shape

```yaml
apiVersion: talos.dockyards.io/v1alpha3
kind: LinkConfig
metadata:
  name: default
  namespace: org-a
spec:
  staticRoutes:
  - network: 192.168.20.0/24
    metric: 100
    interface: eth1
  - network: 172.16.2.0/24
    interface: eth1
  defaultRoute:
    interface: eth1
```

Notes:

- `spec.staticRoutes[].gateway` and `spec.defaultRoute.gateway` are optional.
- If gateway is omitted, the controller derives it from VM pod annotation `k8s.ovn.org/pod-networks` by matching against the `Machine` internal IP.
- `spec.staticRoutes[].interface` and `spec.defaultRoute.interface` are required.
- Reconciliation is authoritative for managed interfaces: removed routes are pruned from Talos machine config.
- If the selected `LinkConfig` is deleted, reconciliation performs best-effort cleanup using the last applied state stored on the machine annotation.

Machine selection behavior:

- Default `LinkConfig` name is `default` in the machine namespace.
- A machine can override this with annotation:

```yaml
metadata:
  annotations:
    dockyards.io/link-config: custom-routes
```

### Talos Authentication and Route Application

For each reconciled machine, the controller:

- reads Talos credentials from secret `<clusterName>-talosconfig` in the machine namespace (key `talosconfig`)
- connects to Talos API on machine IP and port `50000`
- patches node machine config with Talos `LinkConfig` documents via `ApplyConfiguration`
- verifies desired routes via Talos `RouteSpecs.net.talos.dev`
- stores the last reconciled payload on `Machine.metadata.annotations["dockyards.io/link-config-state"]` as JSON (linkconfig name/generation, static routes, default route)

### Gateway Derivation Details

When gateway is not explicitly provided, the controller:

- finds KubeVirt launcher pod by label `capk.cluster.x-k8s.io/kubevirt-machine-name=<Machine.spec.infrastructureRef.name>`
- reads annotation `k8s.ovn.org/pod-networks`
- selects the network entry matching the machine internal IP
- uses `gateway_ip` (or first value in `gateway_ips`) as route gateway

## ResolverConfig Reconciler

Create one namespaced `ResolverConfig` per Dockyards Cluster:

```yaml
apiVersion: talos.dockyards.io/v1alpha3
kind: ResolverConfig
metadata:
  name: production-dns
  namespace: org-a
spec:
  clusterRef:
    name: production
  nameservers:
  - address: 10.0.0.53
  - address: "2001:db8::53"
  searchDomains:
    domains:
    - example.com
    disableDefault: true
```

The referenced `dockyards.io` Cluster and corresponding CAPI Cluster must exist
in the same namespace with the same name. `clusterRef` is immutable. The
controller adds a Cluster owner reference for garbage collection. Multiple
ResolverConfigs targeting the same cluster are reported as conflicts; neither
is applied until only one remains.

All non-deleting CAPI Machines with matching `spec.clusterName` are targeted,
including workers and control-plane nodes. The controller reads Secret
`<clusterName>-talosconfig` (key `talosconfig`) in the same namespace and connects
directly to each Machine IP on port `50000`.

Behavior:

- Replaces the singleton Talos `v1alpha1` `ResolverConfig` document using
  `ApplyConfiguration` with `NO_REBOOT`; no bootstrap changes or node rollouts.
- Nameservers must be IPv4/IPv6 addresses without ports or zones. Search domains
  must be lowercase DNS domains without trailing dots.
- Resolver settings are authoritative, not additive. Removed entries are
  pruned; empty nameservers restore Talos defaults. Empty search domains restore
  default behavior unless `disableDefault: true` is set.
- Migrates deprecated `machine.network.nameservers`, `searchDomains`, and
  `disableSearchDomain` fields into the resolver document, preserving unrelated
  machine settings and documents.
- Refuses writes when active/persistent config differs (staged/temporary changes).
- Resolver and route controllers share per-Machine Kubernetes Lease locks.
  External writers (including callers of `pkg/kernelmodules`) must coordinate
  with the same Lease protocol; staged-config checks are not concurrency control.
- Respects paused clusters and Machines; unavailable/paused nodes remain pending
  while healthy nodes are reconciled.
- Watches configuration, Machines, clusters, and Talos credential Secrets.
  Retries pending work every 30 seconds and checks for drift every 5 minutes.
- Reports `status.observedGeneration`, `targetedMachines`, `appliedMachines`,
  and a `Ready` condition. Ready means Talos accepted the configuration, not that
  DNS servers are reachable or DNS resolution has been tested.
- **Deletion retains the last applied DNS configuration** on existing nodes.
  To restore Talos defaults, apply empty nameservers/search domains and
  `disableDefault: false`, wait for Ready, then delete the resource.

Install the updated CRDs and RBAC from `config/` before deploying the new manager.
The implementation and its tests are in `controllers/resolverconfig_controller.go`
and `internal/resolverconfig`.

## Release Reconciler

`DockyardsReleaseReconciler` watches `dockyards.io/v1alpha3` `Release` resources and maintains Flux image resources used for release discovery:

- creates/patches `ImageRepository`
- creates/patches `ImagePolicy`
- updates `Release.status` with discovered versions
- for Talos installer releases, computes latest installer URL using image factory host and optional annotations:
  - `talos.dockyards.io/platform-name`
  - `talos.dockyards.io/schematic-id`

## Webhook

Optional webhook (`webhooks/dockyardsnodepool_webhook.go`) validates NodePool memory requirements.

- NodeClass `status.resources.memory`, when present, is authoritative per-node capacity and must be at least `2Gi`. Explicitly specified NodePool memory must match that capacity.
- Without NodeClass memory capacity, NodePools must specify at least `2Gi` in `spec.resources.memory`, including when a NodeClass supplies only scheduling settings.
- Exception: a NodeClass with `spec.openstack` is provider-sized. Missing `status.resources.memory` is rejected rather than falling back to requests. Wait for the OpenStack controller to populate capacity before retrying. Talos does not convert raw OpenStack flavor metadata.
- NodeClass references default to the NodePool namespace unless an explicit namespace is provided. The webhook reads NodeClasses directly from the API server and requires `get` permission.
- These checks apply to both NodePool creation and updates. Validation never copies discovered resources into the NodePool spec.

For rollout, install the backend NodeClass CRD supporting `status.resources`, then update `dockyards-openstack-v2` and verify existing NodeClasses have capacity populated, before deploying this webhook and its NodeClass read permissions. The consumer reads unstructured objects while the new backend API module is unpublished, so no local Go module replacement is required.

## Manifests

Main manifest directories:

- `config/base`
- `config/rbac`
- `config/crd`
- `config/webhook`

Top-level kustomization artifact generation is driven by `hack/kustomization.cue` and includes base, CRD, RBAC, and webhook resources.

## Reusable Go modules

[`pkg/kernelmodules`](pkg/kernelmodules) is an independent Go module for safely
configuring and loading caller-selected kernel modules on Talos 1.14+ nodes.
It has its own dependencies and tests; see its README for usage and publishing.

## Development

```bash
go mod tidy
go test ./...
go build ./cmd/... ./controllers ./internal/... ./api/... ./webhooks
```
