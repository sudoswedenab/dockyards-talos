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

// Package registrymirror updates node-wide Talos registry mirrors. Callers must
// serialize the entire operation with other machine configuration writers.
package registrymirror

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/netip"
	"net/url"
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
	"github.com/siderolabs/talos/pkg/machinery/config/types/meta"
	configres "github.com/siderolabs/talos/pkg/machinery/resources/config"
	"github.com/sudoswedenab/dockyards-talos/internal/registryauth"
)

// Endpoint is one mirror URL, in preference order.
type Endpoint struct {
	URL          string
	OverridePath bool
}

// Mirror describes the mirrors for an upstream registry.
type Mirror struct {
	Endpoints    []Endpoint
	SkipFallback bool
}

// Validate rejects invalid upstreams and URLs, without exposing endpoint values.
func (m Mirror) Validate(registry string) error {
	if registry != "*" {
		if err := registryauth.ValidateRegistry(registry); err != nil {
			return err
		}
	}
	if len(m.Endpoints) == 0 {
		return errors.New("at least one mirror endpoint is required")
	}
	for _, endpoint := range m.Endpoints {
		u, err := url.Parse(endpoint.URL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") ||
			u.Host == "" || u.User != nil || u.RawQuery != "" || u.ForceQuery ||
			u.Fragment != "" || strings.Contains(endpoint.URL, "#") {
			return errors.New("mirror endpoints must be HTTP(S) URLs without credentials, queries, or fragments")
		}
		if err := registryauth.ValidateRegistry(u.Host); err != nil {
			return errors.New("mirror endpoint must have a valid hostname or IP and optional port")
		}
	}

	return nil
}

// Applier connects directly to a node's Talos API. Its zero value is usable.
type Applier struct {
	// Timeout bounds connection, reads, and application. Default: 60 seconds.
	Timeout time.Duration
}

// EnsureMirror replaces only this registry's mirror document, preserving all other
// documents. Unchanged mirrors are a no-op. Application uses NO_REBOOT; success
// means Talos accepted configuration, not that an image pull has been tested.
func (a *Applier) EnsureMirror(ctx context.Context, address string, talosConfig []byte, registry string, mirror Mirror) (bool, error) {
	if err := mirror.Validate(registry); err != nil {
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

	return ensureMirror(ctx, c.COSI, func(ctx context.Context, request *machineapi.ApplyConfigurationRequest) error {
		_, err := c.ApplyConfiguration(ctx, request)

		return err
	}, registry, mirror)
}

var errConfigNotFound = errors.New("talos machine configuration not found")

func ensureMirror(ctx context.Context, st state.CoreState, apply func(context.Context, *machineapi.ApplyConfigurationRequest) error, registry string, mirror Mirror) (bool, error) {
	active, err := readConfig(ctx, st, configres.ActiveID)
	if err != nil {
		return false, err
	}
	body, err := active.Provider().Bytes()
	if err != nil {
		return false, errors.New("could not encode active machine configuration")
	}
	updated, changed, err := reconcile(body, registry, mirror)
	if err != nil {
		return false, err
	}
	// Do not commit temporary TRY changes or overwrite staged configuration,
	// even when the active mirror already matches. This does not replace locking.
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
		// A server error may contain unrelated credentials from the full config.
		return false, errors.New("talos registry mirror configuration application failed")
	}

	return true, nil
}

func readConfig(ctx context.Context, st state.CoreState, id string) (*configres.MachineConfig, error) {
	res, err := st.Get(ctx, resource.NewMetadata(configres.NamespaceName, configres.MachineConfigType, id, resource.VersionUndefined))
	if err != nil {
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

func reconcile(body []byte, registry string, mirror Mirror) ([]byte, bool, error) {
	if err := mirror.Validate(registry); err != nil {
		return nil, false, err
	}
	cfg, err := configloader.NewFromBytes(body)
	if err != nil {
		return nil, false, errors.New("could not parse Talos machine configuration")
	}
	desired := cri.NewRegistryMirrorConfigV1Alpha1(registry)
	desired.RegistrySkipFallback = &mirror.SkipFallback
	for _, endpoint := range mirror.Endpoints {
		u, _ := url.Parse(endpoint.URL) // Validated above.
		desired.RegistryEndpoints = append(desired.RegistryEndpoints, cri.RegistryEndpoint{
			EndpointURL: meta.URL{URL: u}, EndpointOverridePath: &endpoint.OverridePath,
		})
	}
	var documents []configdoc.Document
	for _, doc := range cfg.Documents() {
		if current, ok := doc.(*cri.RegistryMirrorConfigV1Alpha1); ok && current.Name() == registry {
			equal := current.SkipFallback() == mirror.SkipFallback && len(current.RegistryEndpoints) == len(mirror.Endpoints)
			if equal {
				for i, endpoint := range current.RegistryEndpoints {
					if endpoint.Endpoint() != desired.RegistryEndpoints[i].Endpoint() ||
						endpoint.OverridePath() != mirror.Endpoints[i].OverridePath {
						equal = false

						break
					}
				}
			}
			if equal {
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
