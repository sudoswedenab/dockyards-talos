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

package registryauth

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/cosi-project/runtime/pkg/state"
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
kind: RegistryMirrorConfig
name: docker.io
endpoints:
  - url: https://jcr.example
skipFallback: true
---
apiVersion: v1alpha1
kind: RegistryAuthConfig
name: other.example
identityToken: keep-me
`

func TestReconcile(t *testing.T) {
	credentials := Credentials{Username: "robot", Password: "token: \"quoted\"\nnewline"}
	body, changed, err := reconcile([]byte(testConfig), "jcr.example", credentials)
	if err != nil || !changed {
		t.Fatalf("first reconcile: changed=%v err=%v", changed, err)
	}
	cfg, err := configloader.NewFromBytes(body)
	if err != nil {
		t.Fatal(err)
	}
	if cfg.RegistryAuthConfigs()["jcr.example"].Password() != credentials.Password {
		t.Fatal("credentials did not round-trip")
	}
	if cfg.RegistryAuthConfigs()["other.example"].IdentityToken() != "keep-me" ||
		!cfg.RegistryMirrorConfigs()["docker.io"].SkipFallback() || cfg.Machine().Type().String() != "worker" {
		t.Fatal("unrelated configuration was changed")
	}
	again, changed, err := reconcile(body, "jcr.example", credentials)
	if err != nil || changed || !bytes.Equal(body, again) {
		t.Fatal("reconciliation is not idempotent")
	}
	rotated, changed, err := reconcile(body, "jcr.example", Credentials{IdentityToken: "new-token"})
	if err != nil || !changed {
		t.Fatalf("rotation failed: changed=%v err=%v", changed, err)
	}
	cfg, err = configloader.NewFromBytes(rotated)
	if err != nil {
		t.Fatal(err)
	}
	auth := cfg.RegistryAuthConfigs()["jcr.example"]
	if auth.Username() != "" || auth.Password() != "" || auth.IdentityToken() != "new-token" {
		t.Fatal("rotation retained stale auth fields")
	}
}

func TestEnsureAuthSafety(t *testing.T) {
	for _, tc := range []struct {
		name       string
		persistent string
		applyError bool
		wantError  bool
	}{
		{name: "matching persistent", persistent: testConfig},
		{name: "initial active only"},
		{name: "staged config", persistent: testConfig + "---\napiVersion: v1alpha1\nkind: HostnameConfig\nhostname: staged\n", wantError: true},
		{name: "apply rejected", persistent: testConfig, applyError: true, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := inmem.NewState(configres.NamespaceName)
			cfg, err := configloader.NewFromBytes([]byte(testConfig))
			if err != nil {
				t.Fatal(err)
			}
			if err := st.Create(t.Context(), configres.NewMachineConfig(cfg)); err != nil {
				t.Fatal(err)
			}
			if tc.persistent != "" {
				cfg, err = configloader.NewFromBytes([]byte(tc.persistent))
				if err != nil {
					t.Fatal(err)
				}
				if err := st.Create(t.Context(), configres.NewMachineConfigWithID(cfg, configres.PersistentID)); err != nil {
					t.Fatal(err)
				}
			}
			called := false
			changed, err := ensureAuth(t.Context(), st, func(_ context.Context, request *machineapi.ApplyConfigurationRequest) error {
				called = true
				if request.Mode != machineapi.ApplyConfigurationRequest_NO_REBOOT {
					t.Fatal("application could reboot the node")
				}
				if tc.applyError {
					return errors.New("server error including SUPER-SECRET")
				}
				return nil
			}, "jcr.example", Credentials{Username: "robot", Password: "SUPER-SECRET"})
			if (err != nil) != tc.wantError || changed == tc.wantError {
				t.Fatalf("unexpected result: changed=%v err=%v", changed, err)
			}
			if err != nil && strings.Contains(err.Error(), "SUPER-SECRET") {
				t.Fatal("error leaked credentials")
			}
			if tc.name == "staged config" && called {
				t.Fatal("overwrote staged configuration")
			}
		})
	}
}

func TestEnsureAuthSkipsUnchanged(t *testing.T) {
	credentials := Credentials{Username: "robot", Password: "token"}
	body, _, err := reconcile([]byte(testConfig), "jcr.example", credentials)
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := configloader.NewFromBytes(body)
	if err != nil {
		t.Fatal(err)
	}
	st := inmem.NewState(configres.NamespaceName)
	if err := st.Create(t.Context(), configres.NewMachineConfig(cfg)); err != nil {
		t.Fatal(err)
	}
	changed, err := ensureAuth(t.Context(), st, func(context.Context, *machineapi.ApplyConfigurationRequest) error {
		t.Fatal("unchanged credentials caused an apply")
		return nil
	}, "jcr.example", credentials)
	if changed || err != nil {
		t.Fatalf("unexpected result: changed=%v err=%v", changed, err)
	}
}

func TestEnsureAuthRefusesNonInitialActiveWithoutPersistent(t *testing.T) {
	st := inmem.NewState(configres.NamespaceName)
	cfg, err := configloader.NewFromBytes([]byte(testConfig))
	if err != nil {
		t.Fatal(err)
	}
	active := configres.NewMachineConfig(cfg)
	if err := st.Create(t.Context(), active); err != nil {
		t.Fatal(err)
	}
	// Increment the active resource version, as for an unpersisted TRY update.
	if err := st.Update(t.Context(), active); err != nil {
		t.Fatal(err)
	}
	_, err = ensureAuth(t.Context(), st, func(context.Context, *machineapi.ApplyConfigurationRequest) error {
		t.Fatal("overwrote potentially temporary configuration")
		return nil
	}, "jcr.example", Credentials{IdentityToken: "token"})
	if err == nil {
		t.Fatal("expected missing persistent configuration to block the write")
	}
}

func TestEnsureAuthDoesNotReportTemporaryCredentialsAsPersisted(t *testing.T) {
	st := inmem.NewState(configres.NamespaceName)
	credentials := Credentials{IdentityToken: "new-token"}
	body, _, err := reconcile([]byte(testConfig), "jcr.example", credentials)
	if err != nil {
		t.Fatal(err)
	}
	for id, content := range map[string][]byte{
		configres.ActiveID: body, configres.PersistentID: []byte(testConfig),
	} {
		cfg, err := configloader.NewFromBytes(content)
		if err != nil {
			t.Fatal(err)
		}
		if err := st.Create(t.Context(), configres.NewMachineConfigWithID(cfg, id)); err != nil {
			t.Fatal(err)
		}
	}
	_, err = ensureAuth(t.Context(), st, func(context.Context, *machineapi.ApplyConfigurationRequest) error {
		t.Fatal("overwrote staged configuration")
		return nil
	}, "jcr.example", credentials)
	if err == nil {
		t.Fatal("reported temporarily matching credentials as durably applied")
	}
}

func TestValidation(t *testing.T) {
	for _, registry := range []string{"jcr.example", "jcr.example:5000", "127.0.0.1:443", "[2001:db8::1]:443"} {
		if err := ValidateRegistry(registry); err != nil {
			t.Errorf("rejected %q: %v", registry, err)
		}
	}
	for _, registry := range []string{"", "https://jcr.example", "jcr.example/repo", "user@jcr.example", "jcr.example:0", "jcr.example:70000", "jcr.example:", "jcr.example?x=y", "jcr.example\n"} {
		if err := ValidateRegistry(registry); err == nil {
			t.Errorf("accepted invalid registry %q", registry)
		}
	}
	for _, credentials := range []Credentials{
		{}, {Username: "robot"}, {Password: "token"}, {Auth: "invalid"},
		{Username: "robot", Password: "token", IdentityToken: "token"},
		{Auth: "dTpw", IdentityToken: "token"},
	} {
		if credentials.Validate() == nil {
			t.Fatal("accepted invalid credentials")
		}
	}
	for _, credentials := range []Credentials{
		{Username: "robot", Password: "token"}, {Auth: "dTpw"}, {IdentityToken: "token"},
	} {
		if err := credentials.Validate(); err != nil {
			t.Fatal(err)
		}
	}
}

func TestApplierRejectsInvalidInput(t *testing.T) {
	a := &Applier{}
	for _, tc := range []struct {
		address, registry string
		config            []byte
	}{
		{address: "bad", registry: "jcr.example"},
		{address: "10.0.0.1", registry: "https://bad"},
		{address: "10.0.0.1", registry: "jcr.example", config: []byte("invalid: [SUPER-SECRET")},
	} {
		if _, err := a.EnsureAuth(t.Context(), tc.address, tc.config, tc.registry, Credentials{IdentityToken: "token"}); err == nil || strings.Contains(err.Error(), "SUPER-SECRET") {
			t.Fatal("expected a sanitized input error")
		}
	}
}

// Ensure the test state exercises the same interface as a Talos COSI client.
var _ state.CoreState = inmem.NewState(configres.NamespaceName)
