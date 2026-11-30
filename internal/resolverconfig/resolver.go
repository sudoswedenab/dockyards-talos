// Copyright 2026 Sudo Sweden AB
// SPDX-License-Identifier: Apache-2.0

// Package resolverconfig reconciles Talos resolver documents. Callers must
// serialize the entire read/modify/apply operation with other node config writers.
package resolverconfig

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"time"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/state"
	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	talosclient "github.com/siderolabs/talos/pkg/machinery/client"
	talosconfig "github.com/siderolabs/talos/pkg/machinery/client/config"
	configdoc "github.com/siderolabs/talos/pkg/machinery/config/config"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	"github.com/siderolabs/talos/pkg/machinery/config/container"
	netcfg "github.com/siderolabs/talos/pkg/machinery/config/types/network"
	"github.com/siderolabs/talos/pkg/machinery/config/types/v1alpha1"
	configres "github.com/siderolabs/talos/pkg/machinery/resources/config"
	"k8s.io/apimachinery/pkg/util/validation"
)

// Settings is the complete desired DNS configuration. Empty lists restore the
// corresponding Talos defaults; this is not an additive merge.
type Settings struct {
	Nameservers    []string
	SearchDomains  []string
	DisableDefault bool
}

// Validate rejects invalid resolver settings before contacting any node.
func (s Settings) Validate() error {
	for _, address := range s.Nameservers {
		ip, err := netip.ParseAddr(address)
		if err != nil || ip.Zone() != "" {
			return fmt.Errorf("nameserver %q must be an IPv4 or IPv6 address without a zone", address)
		}
	}
	for _, domain := range s.SearchDomains {
		if errs := validation.IsDNS1123Subdomain(domain); len(errs) != 0 {
			return fmt.Errorf("search domain %q must be a lowercase DNS domain", domain)
		}
	}

	return nil
}

// Applier connects directly to a node's Talos API on port 50000.
type Applier struct {
	// Timeout bounds the entire operation. Default: 60 seconds.
	Timeout time.Duration
}

// EnsureResolver replaces only resolver settings, migrates legacy resolver
// fields, and preserves all unrelated documents. Applies use NO_REBOOT.
// Success means Talos accepted the configuration, not that DNS is reachable.
func (a *Applier) EnsureResolver(ctx context.Context, address string, credentials []byte, settings Settings) (bool, error) {
	if err := settings.Validate(); err != nil {
		return false, err
	}
	if net.ParseIP(address) == nil {
		return false, errors.New("node address must be an IP")
	}
	cfg, err := talosconfig.FromBytes(credentials)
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

	return ensureResolver(ctx, c.COSI, func(ctx context.Context, req *machineapi.ApplyConfigurationRequest) error {
		_, err := c.ApplyConfiguration(ctx, req)

		return err
	}, settings)
}

func readConfig(ctx context.Context, st state.CoreState, id string) (*configres.MachineConfig, error) {
	res, err := st.Get(ctx, resource.NewMetadata(configres.NamespaceName, configres.MachineConfigType, id, resource.VersionUndefined))
	if err != nil {
		return nil, err
	}
	cfg, ok := res.(*configres.MachineConfig)
	if !ok {
		return nil, errors.New("unexpected Talos machine configuration resource")
	}

	return cfg, nil
}

func ensureResolver(ctx context.Context, st state.CoreState, apply func(context.Context, *machineapi.ApplyConfigurationRequest) error, settings Settings) (bool, error) {
	active, err := readConfig(ctx, st, configres.ActiveID)
	if err != nil {
		return false, errors.New("could not read active Talos machine configuration")
	}
	body, err := active.Provider().Bytes()
	if err != nil {
		return false, errors.New("could not encode active Talos machine configuration")
	}
	updated, changed, err := reconcile(body, settings)
	if err != nil {
		return false, err
	}
	// Never commit temporary TRY changes or overwrite staged changes. This
	// safety check is not a replacement for serialization of config writes.
	persistent, err := readConfig(ctx, st, configres.PersistentID)
	if err != nil {
		if !state.IsNotFoundError(err) || active.Metadata().Version().Value() != 1 {
			return false, errors.New("persistent Talos configuration unavailable; resolve staged or temporary changes first")
		}
	} else {
		persistentBody, err := persistent.Provider().Bytes()
		if err != nil || !bytes.Equal(body, persistentBody) {
			return false, errors.New("active and persistent Talos configurations differ; resolve staged or temporary changes first")
		}
	}
	if !changed {
		return false, nil
	}
	if err := apply(ctx, &machineapi.ApplyConfigurationRequest{
		Data: updated, Mode: machineapi.ApplyConfigurationRequest_NO_REBOOT,
	}); err != nil {
		// Do not expose server payloads that could include unrelated secrets.
		return false, errors.New("talos resolver configuration application failed")
	}

	return true, nil
}

func reconcile(body []byte, settings Settings) ([]byte, bool, error) {
	if err := settings.Validate(); err != nil {
		return nil, false, err
	}
	cfg, err := configloader.NewFromBytes(body)
	if err != nil {
		return nil, false, errors.New("could not parse Talos machine configuration")
	}
	desired := netcfg.NewResolverConfigV1Alpha1()
	for _, address := range settings.Nameservers {
		desired.ResolverNameservers = append(desired.ResolverNameservers, netcfg.NameserverConfig{
			Address: netcfg.Addr{Addr: netip.MustParseAddr(address)},
		})
	}
	desired.ResolverSearchDomains.SearchDomains = slices.Clone(settings.SearchDomains)
	if settings.DisableDefault {
		disabled := true
		desired.ResolverSearchDomains.SearchDisableDefault = &disabled
	}

	legacy := false
	// Clone before clearing deprecated fields: container.New rejects configs
	// containing both legacy DNS fields and a ResolverConfig document.
	if raw := cfg.RawV1Alpha1(); raw != nil && raw.MachineConfig != nil && raw.MachineConfig.MachineNetwork != nil {
		network := raw.MachineConfig.MachineNetwork
		legacy = network.NameServers != nil || network.Searches != nil || network.NetworkDisableSearchDomain != nil //nolint:staticcheck // Detect deprecated fields to migrate them.
	}
	var documents []configdoc.Document
	for _, doc := range cfg.Documents() {
		if resolver, ok := doc.(*netcfg.ResolverConfigV1Alpha1); ok {
			if !legacy && slices.Equal(resolver.Resolvers(), desired.Resolvers()) &&
				slices.Equal(resolver.SearchDomains(), desired.SearchDomains()) &&
				resolver.DisableSearchDomain() == desired.DisableSearchDomain() {
				return body, false, nil
			}

			continue
		}
		cloned := doc.Clone()
		if raw, ok := cloned.(*v1alpha1.Config); ok && raw.MachineConfig != nil && raw.MachineConfig.MachineNetwork != nil {
			network := raw.MachineConfig.MachineNetwork
			network.NameServers = nil                //nolint:staticcheck // Migrate deprecated fields to ResolverConfig.
			network.Searches = nil                   //nolint:staticcheck // Migrate deprecated fields to ResolverConfig.
			network.NetworkDisableSearchDomain = nil //nolint:staticcheck // Migrate deprecated fields to ResolverConfig.
		}
		documents = append(documents, cloned)
	}
	documents = append(documents, desired)
	updated, err := container.New(documents...)
	if err != nil {
		return nil, false, errors.New("could not construct Talos resolver configuration")
	}
	data, err := updated.Bytes()
	if err != nil {
		return nil, false, errors.New("could not encode Talos resolver configuration")
	}

	return data, true, nil
}
