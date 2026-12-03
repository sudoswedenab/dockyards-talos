# Dockyards Talos

`dockyards-talos` is a controller-runtime based component for Talos-related control-plane tasks in Dockyards.

It currently bundles six main areas of functionality:

- `Release` reconciliation for Dockyards release metadata (`dockyards.io/v1alpha3`)
- `LinkConfig` reconciliation for Talos node routes (`talos.dockyards.io/v1alpha3`)
- `RegistryAuthConfig` reconciliation for registry credentials on label-selected Nodes
- `RegistryMirrorConfig` reconciliation for registry mirrors on label-selected Nodes
- `DiscoveryServiceConfig` reconciliation for discovery services on label-selected Nodes
- optional Talos discovery gRPC service

## What This Component Runs

Primary manager binary:

- `cmd/dockyards-talos/main.go`
  - runs the controller manager
  - runs `DockyardsReleaseReconciler`
  - runs `LinkConfigReconciler`
  - runs `RegistryAuthConfigReconciler`
  - runs `RegistryMirrorConfigReconciler`
  - runs `DiscoveryServiceConfigReconciler`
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

## Registry Authentication Reconciler

`RegistryAuthConfig` is a namespaced `talos.dockyards.io/v1alpha1` resource.
`machineSelector` selects **Dockyards Nodes**, not CAPI Machines, using their labels.
An explicit `machineSelector: {}` selects every non-deleting Node in the namespace,
including Nodes in different clusters. Configs have no automatic cluster owner.

### Dockyards Node connectivity

Both registry reconcilers use **Dockyards Nodes directly** for selection,
connectivity, cluster association, and configuration lock identity. They do not
read or watch CAPI Machine or Cluster objects:

- Read the first valid IP from the Node's `status.addresses` list and contact its
  Talos API directly on TCP port 50000. IPv4 and IPv6 are supported; empty or
  invalid entries are skipped. Addresses are tried in list order, without
  reachability-based failover to later entries.
- Use the Node's `dockyards.io/cluster-name` label to resolve the Dockyards Cluster
  and `<cluster>-talosconfig` Secret in the **same namespace**.
- Watch Node updates, including address and label changes, to reconcile again
  when connectivity information becomes available or changes.

Configuration is applied directly through the Talos API, without modifying the
Node or bootstrap configuration. Selected Nodes without a valid IP, cluster
label, Dockyards Cluster, or Talos credentials remain pending and are retried.
There is no CAPI fallback. Install the Dockyards Node CRD supporting
`status.addresses` and ensure its producer populates addresses and cluster labels.

### Registry authentication example

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: corporate-jcr
  namespace: org-a
type: Opaque
stringData:
  username: talos-puller
  password: "<JCR access token>"
---
apiVersion: talos.dockyards.io/v1alpha1
kind: RegistryAuthConfig
metadata:
  name: production-jcr
  namespace: org-a
spec:
  machineSelector:
    matchLabels:
      dockyards.io/cluster-name: production
  url: oci://jcr.corp.example
  secretRef:
    name: corporate-jcr
```

The URL uses **`oci://`, `docker://` or `https://` and the endpoint hostname**,
optionally including a port, without a repository path, credentials, query, or fragment. With
`RegistryMirrorConfig`, use the JCR mirror hostname here, not the upstream
`docker.io` name. The schemes declare registry intent: `oci://` for OCI/Docker-compatible
images, `docker://` for explicit Docker registry intent, or `https://` for a registry
without an image-format distinction. They are aliases, stripped before writing Talos
documents; they do not enforce image formats or configure transport. Mirror endpoints
control HTTP(S) transport. Registry TLS configuration is not managed by this controller.
Helm chart downloads by clients/controllers are not redirected by node registry mirrors.

- To select a node pool, use `matchLabels: {dockyards.io/node-pool-name: my-pool}`.
  Standard `matchExpressions` selectors are also supported.
- Requires Talos **1.14+** for automatic CRI restarts after auth changes.
- Targets matching Nodes, including both control planes and workers. New nodes
  are reconciled once their Node IP, cluster label, and Talos API credentials are available.
- Watches the credential and Talos API Secrets. Rotate a token by updating the
  credential Secret; there is no CAPI bootstrap/template mutation or node rollout.
- Accepts exactly one Secret authentication method: `username` + `password`,
  `auth` (base64 `username:password`), or `identityToken`.
- Overlapping selectors for the same registry conflict on the shared Nodes;
  conflicting Nodes are not written. Disjoint Nodes continue reconciling.
  URLs are immutable; selectors and Secret references can change.
- Checks for drift every five minutes and retries failures every 30 seconds.
  Paused Nodes and Dockyards Clusters are not modified
  (`cluster.x-k8s.io/paused` annotation); deleting Nodes are excluded and deleting
  Dockyards Clusters are not modified.
- `Ready`, targeted/applied counts, observed generation, and the attempted
  credential Secret UID/resourceVersion are visible in status. `Ready=True` means
  all currently targeted nodes accepted the config—not a successful login/image
  pull or verification that CRI's asynchronous restart has completed.
- No credentials or raw Talos errors are stored in status, annotations, or logs.
- **Deletion or deselection retains credentials on existing nodes.** There is no cleanup
  finalizer, avoiding blocked cluster deletion when nodes are unreachable.
  Revoke tokens at JCR when access must be removed.
- Does not issue/renew tokens or solve bootstrap access to private registries.
  Provisioning still needs working credentials if registry access is required
  before the Talos API becomes reachable.

```sh
kubectl -n org-a get registryauthconfigs
kubectl -n org-a describe registryauthconfig production-jcr
```

Registry auth, mirror, and route controllers share per-Dockyards-Node Kubernetes Leases for
read/modify/apply safety across controllers and manager replicas. Operations are
bounded to 90 seconds inside a 120-second lease. Other Talos configuration writers
must participate in the same protocol; it cannot protect against uncoordinated
external writes.

Leases live in the management cluster, in the Dockyards Node's namespace, and
are owned by that Node. Their names are `talos-node-config-` followed by the first
20 bytes of SHA-256 of `<namespace>/<node-name>`, encoded as lowercase hex.
Registry reconcilers lock the selected Dockyards Node directly. The route
controller still resolves its Dockyards Node using the Machine's namespace and
`spec.infrastructureRef.name`, matching `dockyards-cluster-api`. Missing or
deleting Dockyards Nodes are not written; there is no Machine-based lock fallback.

This protocol differs from the previous per-Machine leases. Stop old controller
replicas before starting Node-locking replicas; mixed versions do not coordinate.

## Registry Mirror Reconciler

`RegistryMirrorConfig` uses the same namespace-scoped Dockyards Node selection
model as `RegistryAuthConfig`, without automatic cluster ownership. It also shares
the [Dockyards Node connectivity model](#dockyards-node-connectivity)
described above.

```yaml
apiVersion: talos.dockyards.io/v1alpha1
kind: RegistryMirrorConfig
metadata:
  name: production-docker
  namespace: org-a
spec:
  machineSelector:
    matchLabels:
      dockyards.io/cluster-name: production
  url: oci://docker.io
  endpoints:
    - url: https://jcr.corp.example/v2/docker
      overridePath: true
    - url: https://backup.corp.example
  skipFallback: true
```

- `url` identifies the **upstream** registry using `oci://`, `docker://` or `https://`,
  optionally with a port. All three normalize to the same hostname[:port] key.
  Use `oci://*`, `docker://*` or `https://*` for wildcard mirrors.
  Wildcard and registry-specific resources may coexist.
- Endpoints are tried in order and must be HTTP(S) URLs. `overridePath` prevents
  Talos from appending `/v2/`; `skipFallback` disables fallback to the upstream.
  Both flags default to false.
- URLs are immutable, including their scheme. Existing `oci://` resources remain valid.
  Selectors, endpoints and fallback settings can be updated.
  Overlapping selectors for the same upstream conflict on shared Nodes only,
  even when their URLs use different schemes or hostname casing.
- Requires Talos **1.14+**. Applies `RegistryMirrorConfig` machine-config
  documents with `NO_REBOOT`, preserving auth, other mirrors, and unrelated
  configuration. Unchanged settings do not trigger an apply.
- Uses the shared node locks described above and refuses to overwrite temporary
  or staged Talos configuration. No bootstrap/template mutations or node rollout.
- Watches Dockyards Nodes (including address and label changes), Dockyards Clusters, peer mirror
  resources, and Talos Secrets for all selected clusters.
  Checks drift every five minutes and retries failures every 30 seconds.
  Paused Nodes and Dockyards Clusters are not modified.
- Status exposes `Ready`, observed generation, and targeted/applied counts.
  Ready means all targeted nodes accepted the configuration, not a tested pull.
- **Deletion or deselection retains mirrors on existing nodes**, with no cleanup finalizer.
  To stop using a mirror, update the configuration before deleting the resource.
- Authentication is configured separately with `RegistryAuthConfig`, targeting
  the mirror endpoint OCI URL, without a repository path. TLS configuration is not managed here.

```sh
kubectl -n org-a get registrymirrorconfigs
kubectl -n org-a describe registrymirrorconfig production-docker
```

## Discovery Service Reconciler

`DiscoveryServiceConfig` uses the same namespace-scoped Dockyards Node
`machineSelector`, connectivity, and shared configuration locks as the registry
controllers. It configures clients of a discovery service; it does not deploy
the discovery server.

```yaml
apiVersion: talos.dockyards.io/v1alpha1
kind: DiscoveryServiceConfig
metadata:
  name: production-discovery
  namespace: org-a
spec:
  machineSelector:
    matchLabels:
      dockyards.io/cluster-name: production
  name: primary
  endpoint: https://discovery.corp.example/
```

- Requires Talos **1.14+**. Applies a named `DiscoveryServiceConfig` machine-config
  document with `NO_REBOOT`, preserving other discovery services, registry
  configuration, and unrelated documents. Unchanged settings do not trigger an apply.
- `name` is the immutable Talos document name, independent of `metadata.name`.
  `endpoint` accepts `http://`, `https://`, or `grpc://` URLs without credentials,
  queries, or fragments. The endpoint and selector can be updated.
- Different service names may coexist. Overlapping selectors for the same service
  name conflict on shared Nodes only, even if the endpoints are identical.
- Legacy `cluster.discovery` blocks are incompatible with discovery service
  documents in Talos. Migrate them before using this controller; it will not remove
  or convert legacy discovery settings automatically.
- Watches Nodes, Clusters, Talos Secrets, and peer discovery configurations in the
  namespace. Retries unavailable or failed Nodes every 30 seconds and checks drift
  every five minutes. Paused Nodes and Clusters are not modified, and staged or
  temporary Talos configuration is never overwritten.
- Status reports `Ready`, observed generation, and targeted/applied counts.
  Ready means Talos accepted the configuration, not tested discovery connectivity.
- **Deletion or deselection retains configuration on existing Nodes**.
  No cleanup finalizer, bootstrap/template mutation, or node rollout is performed.

```sh
kubectl -n org-a get discoveryserviceconfigs
kubectl -n org-a describe discoveryserviceconfig production-discovery
```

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

Registry authentication and mirror helpers live in
[`internal/registryauth`](internal/registryauth) and
[`internal/registrymirror`](internal/registrymirror). They are implementation
details of this component, covered by root-module tests and CI rather than
separate modules or releases.

## Development

```bash
go mod tidy
go test ./...
go build ./cmd/... ./controllers ./internal/... ./api/... ./webhooks
```
