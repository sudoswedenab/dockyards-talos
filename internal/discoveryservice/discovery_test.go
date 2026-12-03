// Copyright 2026 Sudo Sweden AB
// SPDX-License-Identifier: Apache-2.0

package discoveryservice

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/cosi-project/runtime/pkg/state/impl/inmem"
	machineapi "github.com/siderolabs/talos/pkg/machinery/api/machine"
	"github.com/siderolabs/talos/pkg/machinery/config/configloader"
	configres "github.com/siderolabs/talos/pkg/machinery/resources/config"
)

const testConfig = `version: v1alpha1
machine:
  type: worker
---
apiVersion: v1alpha1
kind: RegistryAuthConfig
name: jcr.example
identityToken: keep-me
---
apiVersion: v1alpha1
kind: RegistryMirrorConfig
name: docker.io
endpoints:
  - url: https://mirror.example
skipFallback: true
---
apiVersion: v1alpha1
kind: DiscoveryServiceConfig
name: secondary
endpoint: https://other.example/
`

func testService() Service {
	return Service{Name: "primary", Endpoint: "https://discovery.example/"}
}

func TestReconcile(t *testing.T) {
	service := testService()
	body, changed, err := reconcile([]byte(testConfig), service)
	if err != nil || !changed {
		t.Fatalf("first reconcile: changed=%v err=%v", changed, err)
	}
	for _, endpoint := range []string{service.Endpoint, "http://replacement.example:8080/", "grpc://[2001:db8::1]:443"} {
		service.Endpoint = endpoint
		body, _, err = reconcile(body, service)
		if err != nil {
			t.Fatal(err)
		}
		cfg, err := configloader.NewFromBytes(body)
		if err != nil {
			t.Fatal(err)
		}
		services := map[string]string{}
		for _, s := range cfg.DiscoveryServiceConfigs() {
			services[s.Name()] = s.Endpoint().String()
		}
		if len(services) != 2 || services["primary"] != endpoint || services["secondary"] != "https://other.example/" {
			t.Fatalf("unexpected services: %v", services)
		}
		if cfg.RegistryAuthConfigs()["jcr.example"].IdentityToken() != "keep-me" ||
			!cfg.RegistryMirrorConfigs()["docker.io"].SkipFallback() || cfg.Machine().Type().String() != "worker" {
			t.Fatal("unrelated configuration was changed")
		}
		again, changed, err := reconcile(body, service)
		if err != nil || changed || !bytes.Equal(body, again) {
			t.Fatal("reconciliation is not idempotent")
		}
	}
}

func TestLegacyDiscoveryIsNotOverwritten(t *testing.T) {
	for _, discovery := range []string{"{}", "{enabled: false}", "{enabled: true, registries: {service: {endpoint: https://old.example}}}"} {
		body := []byte("version: v1alpha1\ncluster:\n  discovery: " + discovery + "\n")
		if _, _, err := reconcile(body, testService()); err == nil {
			t.Fatalf("accepted legacy discovery: %s", discovery)
		}
	}
}

func TestEnsureServiceSafety(t *testing.T) {
	matching, _, err := reconcile([]byte(testConfig), testService())
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name                       string
		active, persistent         []byte
		applyError, bumpVersion    bool
		wantError, wantApplication bool
	}{
		{name: "matching persistent", persistent: []byte(testConfig), wantApplication: true},
		{name: "initial active only", wantApplication: true},
		{name: "staged config", persistent: matching, wantError: true},
		{name: "apply rejected", persistent: []byte(testConfig), applyError: true, wantError: true, wantApplication: true},
		{name: "unchanged", active: matching},
		{name: "temporary match", active: matching, persistent: []byte(testConfig), wantError: true},
		{name: "missing persistent after update", bumpVersion: true, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := inmem.NewState(configres.NamespaceName)
			if tc.active == nil {
				tc.active = []byte(testConfig)
			}
			cfg, err := configloader.NewFromBytes(tc.active)
			if err != nil {
				t.Fatal(err)
			}
			active := configres.NewMachineConfig(cfg)
			if err := st.Create(t.Context(), active); err != nil {
				t.Fatal(err)
			}
			if tc.bumpVersion {
				if err := st.Update(t.Context(), active); err != nil {
					t.Fatal(err)
				}
			}
			if tc.persistent != nil {
				cfg, err = configloader.NewFromBytes(tc.persistent)
				if err != nil {
					t.Fatal(err)
				}
				if err := st.Create(t.Context(), configres.NewMachineConfigWithID(cfg, configres.PersistentID)); err != nil {
					t.Fatal(err)
				}
			}
			called := false
			changed, err := ensureService(t.Context(), st, func(_ context.Context, request *machineapi.ApplyConfigurationRequest) error {
				called = true
				if request.Mode != machineapi.ApplyConfigurationRequest_NO_REBOOT {
					t.Fatal("application could reboot the node")
				}
				if _, err := configloader.NewFromBytes(request.Data); err != nil {
					t.Fatalf("invalid application payload: %v", err)
				}
				if tc.applyError {
					return errors.New("server error including SUPER-SECRET")
				}

				return nil
			}, testService())
			if (err != nil) != tc.wantError || called != tc.wantApplication || changed != (called && !tc.applyError) {
				t.Fatalf("unexpected result: changed=%v called=%v err=%v", changed, called, err)
			}
			if err != nil && strings.Contains(err.Error(), "SUPER-SECRET") {
				t.Fatal("error leaked machine configuration")
			}
		})
	}
}

func TestValidation(t *testing.T) {
	for _, endpoint := range []string{
		"https://discovery.example/", "http://discovery.example:8080", "grpc://discovery.example",
		"https://[2001:db8::1]:443/",
	} {
		if err := (Service{Name: "primary", Endpoint: endpoint}).Validate(); err != nil {
			t.Errorf("rejected %q: %v", endpoint, err)
		}
	}
	for _, endpoint := range []string{
		"", "discovery.example", "ftp://discovery.example", "https:///path",
		"https://user:SUPER-SECRET@discovery.example", "https://discovery.example?token=SUPER-SECRET",
		"https://discovery.example#", "https://discovery.example?", "https://discovery.example:0",
		"https://discovery.example:70000", "https://discovery.example:", "https://discovery.example\n",
	} {
		if err := (Service{Name: "primary", Endpoint: endpoint}).Validate(); err == nil || strings.Contains(err.Error(), "SUPER-SECRET") {
			t.Errorf("expected sanitized error for %q: %v", endpoint, err)
		}
	}
	for _, name := range []string{"", "  ", strings.Repeat("x", 254)} {
		if (Service{Name: name, Endpoint: "https://discovery.example"}).Validate() == nil {
			t.Errorf("accepted invalid name %q", name)
		}
	}
	if _, _, err := reconcile([]byte("invalid: [SUPER-SECRET"), testService()); err == nil || strings.Contains(err.Error(), "SUPER-SECRET") {
		t.Fatal("expected sanitized parsing error")
	}
}

func TestApplierRejectsInvalidInput(t *testing.T) {
	a := &Applier{}
	for _, tc := range []struct {
		address string
		config  []byte
		service Service
	}{
		{address: "bad", service: testService()},
		{address: "10.0.0.1"},
		{address: "10.0.0.1", service: testService(), config: []byte("invalid: [SUPER-SECRET")},
	} {
		if _, err := a.EnsureService(t.Context(), tc.address, tc.config, tc.service); err == nil || strings.Contains(err.Error(), "SUPER-SECRET") {
			t.Fatal("expected a sanitized input error")
		}
	}
}
