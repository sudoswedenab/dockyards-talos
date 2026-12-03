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

// Package registryauth updates node-wide registry credentials on Talos 1.14+.
// Callers must serialize the entire operation with other machine configuration
// writers for the node, including writers running in other processes.
package registryauth

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/state"
	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	talosclient "github.com/siderolabs/talos/pkg/machinery/client"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/client/config"
	configdoc "github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/container"
	"github.com/siderolabs/talos/pkg/machinery/config/types/cri"
	configres "github.com/siderolabs/talos/pkg/machinery/resources/config"
)

// Credentials contains exactly one authentication method. It must never be logged.
type Credentials struct {
	Username      string
	Password      string
	Auth          string
	IdentityToken string
}

// Validate rejects empty or ambiguous credentials without including their values.
func (c Credentials) Validate() error {
	methods := 0
	if c.Username != "" || c.Password != "" {
		if c.Username == "" || c.Password == "" {
			return errors.New("both username and password are required")
		}
		methods++
	}
	if c.Auth != "" {
		decoded, err := base64.StdEncoding.DecodeString(c.Auth)
		if err != nil || !bytes.Contains(decoded, []byte(":")) {
			return errors.New("auth must be base64-encoded username:password")
		}
		methods++
	}
	if c.IdentityToken != "" {
		methods++
	}
	if methods != 1 {
		return errors.New("exactly one of username/password, auth, or identityToken is required")
	}

	return nil
}

// ValidateRegistry requires an endpoint hostname (or IP), optionally with a port,
// not an image reference, URL, or repository path.
func ValidateRegistry(registry string) error {
	u, err := url.Parse("https://" + registry)
	if err != nil || registry == "" || strings.TrimSpace(registry) != registry ||
		u.Host != registry || u.Hostname() == "" || u.User != nil ||
		u.Path != "" || u.RawQuery != "" || u.Fragment != "" ||
		strings.ContainsAny(registry, " \t\r\n/@\\") || strings.HasSuffix(registry, ":") {
		return errors.New("registry must be a hostname or IP with an optional port, without scheme or path")
	}
	if port := u.Port(); port != "" {
		n, err := strconv.Atoi(port)
		if err != nil || n < 1 || n > 65535 {
			return errors.New("registry port must be between 1 and 65535")
		}
	}

	return nil
}

// Applier connects directly to the node's Talos API on port 50000.
// Its zero value is usable.
type Applier struct {
	// Timeout bounds connection, reads, and application. Default: 60 seconds.
	Timeout time.Duration
}

var errConfigNotFound = errors.New("talos machine configuration not found")

// EnsureAuth replaces only this registry's authentication document, preserving
// all other documents. It returns true only when configuration was changed.
// Unchanged credentials are a no-op, avoiding unnecessary CRI restarts.
//
// Apply uses NO_REBOOT. Talos 1.14 automatically restarts CRI when its auth
// configuration changes. Success confirms configuration application, not a
// successful registry login or image pull. Credentials and server error payloads
// are intentionally excluded from returned errors.
func (a *Applier) EnsureAuth(ctx context.Context, address string, talosConfig []byte, registry string, credentials Credentials) (bool, error) {
	if err := ValidateRegistry(registry); err != nil {
		return false, err
	}
	if err := credentials.Validate(); err != nil {
		return false, err
	}
	if _, err := netip.ParseAddr(address); err != nil {
		return false, errors.New("node address must be an IP")
	}
	cfg, err := talosconfig.FromBytes(talosConfig)
	if err != nil {
		return false, errors.New("invalid talosconfig")
	}
	timeout := a.Timeout
	if timeout <= 0 {
		timeout = time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	c, err := talosclient.New(ctx, talosclient.WithConfig(cfg), talosclient.WithEndpoints(net.JoinHostPort(address, "50000")))
	if err != nil {
		return false, errors.New("could not create Talos client")
	}
	defer c.Close()

	return ensureAuth(ctx, c.COSI, func(ctx context.Context, request *machineapi.ApplyConfigurationRequest) error {
		_, err := c.ApplyConfiguration(ctx, request)

		return err
	}, registry, credentials)
}

func ensureAuth(ctx context.Context, st state.CoreState, apply func(context.Context, *machineapi.ApplyConfigurationRequest) error, registry string, credentials Credentials) (bool, error) {
	active, err := readConfig(ctx, st, configres.ActiveID)
	if err != nil {
		return false, err
	}
	body, err := active.Provider().Bytes()
	if err != nil {
		return false, errors.New("could not encode active machine configuration")
	}
	updated, changed, err := reconcile(body, registry, credentials)
	if err != nil {
		return false, err
	}

	// Do not accidentally commit a temporary TRY change or overwrite staged
	// configuration. This safety check does not replace per-node locking.
	persistent, err := readConfig(ctx, st, configres.PersistentID)
	if err != nil {
		if !errors.Is(err, errConfigNotFound) || active.Metadata().Version().Value() != 1 {
			return false, errors.New("persistent machine configuration is unavailable; refusing to overwrite staged or temporary configuration")
		}
	} else {
		persistentBody, err := persistent.Provider().Bytes()
		if err != nil || !bytes.Equal(body, persistentBody) {
			return false, errors.New("active and persistent machine configurations differ; resolve staged or temporary changes first")
		}
	}
	if !changed {
		return false, nil
	}
	if err := apply(ctx, &machineapi.ApplyConfigurationRequest{
		Data: updated, Mode: machineapi.ApplyConfigurationRequest_NO_REBOOT,
	}); err != nil {
		return false, errors.New("talos registry authentication configuration application failed")
	}

	return true, nil
}

func readConfig(ctx context.Context, st state.CoreState, id string) (*configres.MachineConfig, error) {
	res, err := st.Get(ctx, resource.NewMetadata(configres.NamespaceName, configres.MachineConfigType, id, resource.VersionUndefined))
	if err != nil {
		// Preserve NotFound classification, but never expose config/server text.
		if state.IsNotFoundError(err) {
			return nil, errConfigNotFound
		}

		return nil, errors.New("could not read Talos machine configuration")
	}
	cfg, ok := res.(*configres.MachineConfig)
	if !ok {
		return nil, errors.New("unexpected Talos machine configuration resource")
	}

	return cfg, nil
}

func reconcile(body []byte, registry string, credentials Credentials) ([]byte, bool, error) {
	cfg, err := configloader.NewFromBytes(body)
	if err != nil {
		return nil, false, errors.New("could not parse Talos machine configuration")
	}
	desired := cri.NewRegistryAuthConfigV1Alpha1(registry)
	desired.RegistryUsername = credentials.Username
	desired.RegistryPassword = credentials.Password
	desired.RegistryAuth = credentials.Auth
	desired.RegistryIdentityToken = credentials.IdentityToken

	var documents []configdoc.Document
	for _, doc := range cfg.Documents() {
		if auth, ok := doc.(*cri.RegistryAuthConfigV1Alpha1); ok && auth.Name() == registry {
			if auth.RegistryUsername == desired.RegistryUsername &&
				auth.RegistryPassword == desired.RegistryPassword &&
				auth.RegistryAuth == desired.RegistryAuth &&
				auth.RegistryIdentityToken == desired.RegistryIdentityToken {
				return body, false, nil
			}

			continue
		}
		documents = append(documents, doc)
	}
	documents = append(documents, desired)
	updated, err := container.New(documents...)
	if err != nil {
		return nil, false, errors.New("could not construct Talos machine configuration")
	}
	data, err := updated.Bytes()
	if err != nil {
		return nil, false, errors.New("could not encode Talos machine configuration")
	}

	return data, true, nil
}
