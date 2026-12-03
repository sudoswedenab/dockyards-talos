// Copyright 2026 Sudo Sweden AB
// SPDX-License-Identifier: Apache-2.0

// Package discoveryservice updates named Talos discovery services. Callers must
// serialize the entire operation with other machine configuration writers.
package discoveryservice

import (
	"bytes"
	"context"
	"errors"
	"net"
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
	"github.com/siderolabs/talos/pkg/machinery/config/types/cluster"
	"github.com/siderolabs/talos/pkg/machinery/config/types/v1alpha1"
	configres "github.com/siderolabs/talos/pkg/machinery/resources/config"
	"github.com/sudoswedenab/dockyards-talos/internal/registryauth"
)

// Service describes one named discovery service.
type Service struct {
	Name     string
	Endpoint string
}

// Validate rejects invalid configuration without exposing endpoint values.
func (s Service) Validate() error {
	if strings.TrimSpace(s.Name) == "" || len(s.Name) > 253 {
		return errors.New("discovery service name must be non-empty and at most 253 bytes")
	}
	u, err := url.Parse(s.Endpoint)
	if err != nil || u == nil {
		return errors.New("invalid discovery service endpoint")
	}
	if err := cluster.ValidateDiscoveryServiceEndpoint(u); err != nil {
		return errors.New("discovery endpoint must be an HTTP(S) or gRPC URL with a host")
	}
	if u.User != nil || u.RawQuery != "" || u.ForceQuery || strings.Contains(s.Endpoint, "#") {
		return errors.New("discovery endpoint must not contain credentials, queries, or fragments")
	}
	if err := registryauth.ValidateRegistry(u.Host); err != nil {
		return errors.New("discovery endpoint must have a valid hostname or IP and optional port")
	}

	return nil
}

// Applier connects directly to a node's Talos API. Its zero value is usable.
type Applier struct {
	// Timeout bounds connection, reads, and application. Default: 60 seconds.
	Timeout time.Duration
}

// EnsureService replaces only the named discovery document, using NO_REBOOT.
func (a *Applier) EnsureService(ctx context.Context, address string, talosConfig []byte, service Service) (bool, error) {
	if err := service.Validate(); err != nil {
		return false, err
	}
	if net.ParseIP(address) == nil {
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

	return ensureService(ctx, c.COSI, func(ctx context.Context, request *machineapi.ApplyConfigurationRequest) error {
		_, err := c.ApplyConfiguration(ctx, request)

		return err
	}, service)
}

var errConfigNotFound = errors.New("talos machine configuration not found")

func ensureService(ctx context.Context, st state.CoreState, apply func(context.Context, *machineapi.ApplyConfigurationRequest) error, service Service) (bool, error) {
	active, err := readConfig(ctx, st, configres.ActiveID)
	if err != nil {
		return false, err
	}
	body, err := active.Provider().Bytes()
	if err != nil {
		return false, errors.New("could not encode active machine configuration")
	}
	updated, changed, err := reconcile(body, service)
	if err != nil {
		return false, err
	}
	// Never persist temporary TRY changes or overwrite staged configuration,
	// even if the active discovery document already matches.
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
		return false, errors.New("talos discovery service configuration application failed")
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

func reconcile(body []byte, service Service) ([]byte, bool, error) {
	if err := service.Validate(); err != nil {
		return nil, false, err
	}
	cfg, err := configloader.NewFromBytes(body)
	if err != nil {
		return nil, false, errors.New("could not parse Talos machine configuration")
	}
	// Talos forbids combining discovery documents with any legacy discovery
	// block. Refuse rather than silently removing unrelated discovery settings.
	for _, doc := range cfg.Documents() {
		if legacy, ok := doc.(*v1alpha1.Config); ok && legacy.ClusterConfig != nil &&
			legacy.ClusterConfig.ClusterDiscoveryConfig != nil { //nolint:staticcheck // Detect legacy config without modifying it.
			return nil, false, errors.New("legacy cluster.discovery must be migrated before applying discovery service documents")
		}
	}
	endpoint, _ := url.Parse(service.Endpoint) // Validated above.
	desired := cluster.NewDiscoveryServiceConfigV1Alpha1(service.Name, endpoint)
	var documents []configdoc.Document
	for _, doc := range cfg.Documents() {
		if current, ok := doc.(*cluster.DiscoveryServiceConfigV1Alpha1); ok && current.Name() == service.Name {
			if current.Endpoint() != nil && current.Endpoint().String() == endpoint.String() {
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
