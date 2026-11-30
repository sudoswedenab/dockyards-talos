# registryauth

Standalone Go module for applying node-wide `RegistryAuthConfig` credentials to
Talos **1.14+** nodes. No Kubernetes or Cluster API dependencies.

```go
applier := &registryauth.Applier{}
changed, err := applier.EnsureAuth(ctx, nodeIP, talosconfigBytes,
    "jcr.corp.example",
    registryauth.Credentials{Username: "talos-puller", Password: token},
)
```

Import `github.com/sudoswedenab/dockyards-talos/pkg/registryauth`.
The module is independently tagged as `pkg/registryauth/vX.Y.Z`. The repository's
root module uses a local replacement so development and container builds use the
same source without requiring an unpublished remote version.

## Contract

- Registry names are endpoint hostnames/IPs, optionally with a port—not URLs,
  repository paths, or upstream registry names when authenticating to a mirror.
- Supply exactly one method: `Username` + `Password`, `Auth` (base64
  `username:password`), or `IdentityToken`. For JCR access tokens, normally use
  the registry account name and the token as `Password`.
- Connects directly to the supplied node IP on TCP 50000 using the supplied
  Talos API credentials.
- Reads the current machine configuration and replaces only the named registry
  authentication document. Mirrors, TLS settings, other registries, and all
  unrelated documents are preserved. Switching methods clears stale auth fields.
- Unchanged credentials cause no application or CRI restart.
- Uses `NO_REBOOT`; Talos 1.14 restarts CRI when its configuration changes.
  This is **not** a guarantee of zero runtime disruption.
- Refuses to overwrite differing active/persistent (staged or TRY) configuration.
- Default operation timeout is one minute; callers may override `Timeout`.
- Errors exclude configuration contents, credentials, and raw server messages.
- Success means Talos accepted configuration. It does not verify registry login,
  successful image pulls, or completion of the asynchronous CRI restart.
- No credential removal, token issuance, or automatic refresh is performed.

**Callers must serialize the entire read/modify/apply operation with every other
configuration writer for that node.** The package cannot provide a cross-process
lock itself. The component's controllers use shared per-Dockyards-Node Kubernetes
Leases in the management cluster, owned by the corresponding Dockyards Node.
External consumers, including `pkg/kernelmodules`, must coordinate with that
protocol if operating on the same nodes.

```sh
go test -race ./...
go vet ./...
```
