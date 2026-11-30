// Copyright 2026 Sudo Sweden AB
// SPDX-License-Identifier: Apache-2.0

package resolverconfig

import (
	"bytes"
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/cosi-project/runtime/pkg/resource"
	"github.com/cosi-project/runtime/pkg/state"
	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	"github.com/cosi-project/runtime/pkg/state/impl/namespaced"
	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	netcfg "github.com/siderolabs/talos/pkg/machinery/config/types/network"
	configres "github.com/siderolabs/talos/pkg/machinery/resources/config"
)

const baseConfig = "version: v1alpha1\nmachine:\n  type: worker\n  nodeLabels:\n    example.com/keep: yes\n"

func TestReconcile(t *testing.T) {
	desired := Settings{
		Nameservers:   []string{"10.0.0.53", "2001:db8::53"},
		SearchDomains: []string{"example.com"}, DisableDefault: true,
	}
	for name, body := range map[string]string{
		"add":             baseConfig,
		"replace":         baseConfig + "---\napiVersion: v1alpha1\nkind: ResolverConfig\nnameservers:\n- address: 8.8.8.8\nsearchDomains:\n  domains:\n  - old.example.com\n",
		"legacy":          baseConfig + "  network:\n    hostname: keep-me\n    nameservers:\n    - 8.8.8.8\n    searchDomains:\n    - old.example.com\n    disableSearchDomain: true\n",
		"other documents": baseConfig + "---\napiVersion: v1alpha1\nkind: HostnameConfig\nhostname: keep-me\n",
	} {
		t.Run(name, func(t *testing.T) {
			data, changed, err := reconcile([]byte(body), desired)
			if err != nil || !changed {
				t.Fatalf("reconcile: changed=%v err=%v", changed, err)
			}
			cfg, err := configloader.NewFromBytes(data)
			if err != nil {
				t.Fatal(err)
			}
			var found int
			for _, doc := range cfg.Documents() {
				if resolver, ok := doc.(*netcfg.ResolverConfigV1Alpha1); ok {
					found++
					if len(resolver.Resolvers()) != 2 || resolver.Resolvers()[0].String() != desired.Nameservers[0] ||
						!slices.Equal(resolver.SearchDomains(), desired.SearchDomains) || !resolver.DisableSearchDomain() {
						t.Fatalf("wrong resolver config: %+v", resolver)
					}
				}
			}
			if found != 1 || cfg.RawV1Alpha1().MachineConfig.MachineNodeLabels["example.com/keep"] != "yes" {
				t.Fatalf("lost unrelated configuration or incorrect resolver count: %d", found)
			}
			if name == "legacy" {
				network := cfg.RawV1Alpha1().MachineConfig.MachineNetwork
				if network.NameServers != nil || network.Searches != nil || network.NetworkDisableSearchDomain != nil || network.NetworkHostname != "keep-me" {
					t.Fatalf("legacy migration changed unrelated fields or left DNS fields: %+v", network)
				}
			}
			if name == "other documents" && !bytes.Contains(data, []byte("hostname: keep-me")) {
				t.Fatal("lost unrelated document")
			}
			again, changed, err := reconcile(data, desired)
			if err != nil || changed || !bytes.Equal(data, again) {
				t.Fatalf("not idempotent: changed=%v err=%v", changed, err)
			}
			cleared, changed, err := reconcile(data, Settings{})
			if err != nil || !changed || bytes.Contains(cleared, []byte("address:")) || bytes.Contains(cleared, []byte("disableDefault: true")) {
				t.Fatalf("failed to clear removed settings: changed=%v err=%v", changed, err)
			}
		})
	}
}

func TestValidation(t *testing.T) {
	for _, address := range []string{"", "dns.example.com", "1.1.1.1:53", "::1%eth0", "bad\n---\nkind: MachineConfig"} {
		if err := (Settings{Nameservers: []string{address}}).Validate(); err == nil {
			t.Errorf("accepted invalid address %q", address)
		}
	}
	for _, domain := range []string{"", "example..com", "-bad.example", "example.com\n", "*.example.com"} {
		if err := (Settings{SearchDomains: []string{domain}}).Validate(); err == nil {
			t.Errorf("accepted invalid search domain %q", domain)
		}
	}
	if err := (Settings{Nameservers: []string{"1.1.1.1", "2001:db8::53"}}).Validate(); err != nil {
		t.Fatal(err)
	}
	if _, _, err := reconcile([]byte("invalid: [yaml"), Settings{}); err == nil {
		t.Fatal("accepted invalid machine config")
	}
	a := &Applier{}
	if _, err := a.EnsureResolver(t.Context(), "bad", nil, Settings{}); err == nil {
		t.Fatal("accepted invalid node IP")
	}
	if _, err := a.EnsureResolver(t.Context(), "10.0.0.1", []byte("bad: [yaml"), Settings{}); err == nil {
		t.Fatal("accepted invalid credentials")
	}
}

type failingPersistentState struct{ state.CoreState }

func (s failingPersistentState) Get(ctx context.Context, p resource.Pointer, opts ...state.GetOption) (resource.Resource, error) {
	if p.ID() == configres.PersistentID {
		return nil, errors.New("private server payload")
	}
	return s.CoreState.Get(ctx, p, opts...)
}

func TestEnsureResolver(t *testing.T) {
	settings := Settings{Nameservers: []string{"10.0.0.53"}}
	complete, _, err := reconcile([]byte(baseConfig), settings)
	if err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []string{"apply", "unchanged", "boot from disk", "staged", "temporary", "persistent read failure", "apply failure", "no active"} {
		t.Run(scenario, func(t *testing.T) {
			st := namespaced.NewState(func(ns resource.Namespace) state.CoreState { return inmem.NewState(ns) })
			body := []byte(baseConfig)
			if scenario == "unchanged" {
				body = complete
			}
			cfg, err := configloader.NewFromBytes(body)
			if err != nil {
				t.Fatal(err)
			}
			if scenario != "no active" {
				active := configres.NewMachineConfig(cfg)
				if err := st.Create(t.Context(), active); err != nil {
					t.Fatal(err)
				}
				if scenario == "temporary" {
					current, err := st.Get(t.Context(), active.Metadata())
					if err != nil {
						t.Fatal(err)
					}
					updated := configres.NewMachineConfig(cfg)
					updated.Metadata().SetVersion(current.Metadata().Version())
					if err := st.Update(t.Context(), updated); err != nil {
						t.Fatal(err)
					}
				}
			}
			if scenario != "boot from disk" && scenario != "temporary" {
				persistent := cfg
				if scenario == "staged" {
					persistent, err = configloader.NewFromBytes(complete)
					if err != nil {
						t.Fatal(err)
					}
				}
				if err := st.Create(t.Context(), configres.NewMachineConfigWithID(persistent, configres.PersistentID)); err != nil {
					t.Fatal(err)
				}
			}
			var input state.CoreState = st
			if scenario == "persistent read failure" {
				input = failingPersistentState{st}
			}
			calls := 0
			changed, err := ensureResolver(t.Context(), input, func(_ context.Context, req *machineapi.ApplyConfigurationRequest) error {
				calls++
				if req.Mode != machineapi.ApplyConfigurationRequest_NO_REBOOT || req.DryRun {
					t.Fatalf("unsafe apply mode: %+v", req)
				}
				if _, changed, err := reconcile(req.Data, settings); err != nil || changed {
					t.Fatalf("incorrect apply payload: changed=%v err=%v", changed, err)
				}
				if scenario == "apply failure" {
					return errors.New("private server payload")
				}
				return nil
			}, settings)
			switch scenario {
			case "apply", "boot from disk":
				if err != nil || !changed || calls != 1 {
					t.Fatalf("expected apply: changed=%v calls=%d err=%v", changed, calls, err)
				}
			case "unchanged":
				if err != nil || changed || calls != 0 {
					t.Fatalf("expected no-op: changed=%v calls=%d err=%v", changed, calls, err)
				}
			default:
				if err == nil || changed || strings.Contains(err.Error(), "private") {
					t.Fatalf("expected safe error: changed=%v err=%v", changed, err)
				}
				if scenario != "apply failure" && calls != 0 {
					t.Fatal("applied despite unsafe configuration")
				}
			}
		})
	}
}
