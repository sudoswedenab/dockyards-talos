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

package registrymirror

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
name: registry.k8s.io
endpoints:
  - url: https://other.example
skipFallback: true
`

func testMirror() Mirror {
	return Mirror{
		Endpoints: []Endpoint{
			{URL: "https://jcr.example/v2/docker", OverridePath: true},
			{URL: "http://backup.example:5000"},
		},
		SkipFallback: true,
	}
}

func TestReconcile(t *testing.T) {
	for _, registry := range []string{"docker.io", "*"} {
		t.Run(registry, func(t *testing.T) {
			mirror := testMirror()
			body, changed, err := reconcile([]byte(testConfig), registry, mirror)
			if err != nil || !changed {
				t.Fatalf("first reconcile: changed=%v err=%v", changed, err)
			}
			cfg, err := configloader.NewFromBytes(body)
			if err != nil {
				t.Fatal(err)
			}
			got := cfg.RegistryMirrorConfigs()[registry]
			if !got.SkipFallback() || len(got.Endpoints()) != 2 ||
				got.Endpoints()[0].Endpoint() != mirror.Endpoints[0].URL || !got.Endpoints()[0].OverridePath() {
				t.Fatal("mirror did not round-trip")
			}
			if cfg.RegistryAuthConfigs()["jcr.example"].IdentityToken() != "keep-me" ||
				!cfg.RegistryMirrorConfigs()["registry.k8s.io"].SkipFallback() || cfg.Machine().Type().String() != "worker" {
				t.Fatal("unrelated configuration was changed")
			}
			again, changed, err := reconcile(body, registry, mirror)
			if err != nil || changed || !bytes.Equal(body, again) {
				t.Fatal("reconciliation is not idempotent")
			}
			// Endpoint order matters.
			mirror.Endpoints[0], mirror.Endpoints[1] = mirror.Endpoints[1], mirror.Endpoints[0]
			body, changed, err = reconcile(body, registry, mirror)
			if err != nil || !changed {
				t.Fatal("endpoint reordering was not applied")
			}
			mirror.SkipFallback = false
			mirror.Endpoints = []Endpoint{{URL: "https://replacement.example"}}
			body, changed, err = reconcile(body, registry, mirror)
			if err != nil || !changed {
				t.Fatalf("update failed: changed=%v err=%v", changed, err)
			}
			cfg, err = configloader.NewFromBytes(body)
			if err != nil {
				t.Fatal(err)
			}
			got = cfg.RegistryMirrorConfigs()[registry]
			if got.SkipFallback() || len(got.Endpoints()) != 1 || got.Endpoints()[0].OverridePath() ||
				got.Endpoints()[0].Endpoint() != "https://replacement.example" {
				t.Fatal("update retained stale mirror fields")
			}
		})
	}
}

func TestEnsureMirrorSafety(t *testing.T) {
	matching, _, err := reconcile([]byte(testConfig), "docker.io", testMirror())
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
			changed, err := ensureMirror(t.Context(), st, func(_ context.Context, request *machineapi.ApplyConfigurationRequest) error {
				called = true
				if request.Mode != machineapi.ApplyConfigurationRequest_NO_REBOOT {
					t.Fatal("application could reboot the node")
				}
				if tc.applyError {
					return errors.New("server error including SUPER-SECRET")
				}
				return nil
			}, "docker.io", testMirror())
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
	for _, endpoint := range []string{"https://mirror.example", "http://mirror.example:5000/v2/docker/", "https://[2001:db8::1]:443/path"} {
		if err := (Mirror{Endpoints: []Endpoint{{URL: endpoint}}}).Validate("*"); err != nil {
			t.Errorf("rejected %q: %v", endpoint, err)
		}
	}
	for _, endpoint := range []string{
		"", "mirror.example", "ftp://mirror.example", "https:///path",
		"https://user:SUPER-SECRET@mirror.example", "https://mirror.example?token=SUPER-SECRET",
		"https://mirror.example#", "https://mirror.example?", "https://mirror.example:0",
		"https://mirror.example:70000", "https://mirror.example:", "https://mirror.example\n",
	} {
		if err := (Mirror{Endpoints: []Endpoint{{URL: endpoint}}}).Validate("docker.io"); err == nil || strings.Contains(err.Error(), "SUPER-SECRET") {
			t.Errorf("expected sanitized error for %q: %v", endpoint, err)
		}
	}
	if err := (Mirror{}).Validate("docker.io"); err == nil {
		t.Fatal("accepted empty endpoint list")
	}
	for _, registry := range []string{"", "https://docker.io", "docker.io/path"} {
		if testMirror().Validate(registry) == nil {
			t.Fatalf("accepted invalid upstream %q", registry)
		}
	}
}

func TestApplierRejectsInvalidInput(t *testing.T) {
	a := &Applier{}
	for _, tc := range []struct {
		address, registry string
		config            []byte
	}{
		{address: "bad", registry: "docker.io"},
		{address: "10.0.0.1", registry: "https://bad"},
		{address: "10.0.0.1", registry: "docker.io", config: []byte("invalid: [SUPER-SECRET")},
	} {
		if _, err := a.EnsureMirror(t.Context(), tc.address, tc.config, tc.registry, testMirror()); err == nil || strings.Contains(err.Error(), "SUPER-SECRET") {
			t.Fatal("expected a sanitized input error")
		}
	}
}
