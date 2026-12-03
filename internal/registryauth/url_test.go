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
	"strings"
	"testing"
)

func TestRegistryFromURL(t *testing.T) {
	for _, scheme := range []string{"oci"} {
		for authority, want := range map[string]string{
			"ghcr.io": "ghcr.io", "GHCR.IO": "ghcr.io",
			"registry.example:5000": "registry.example:5000",
			"[2001:db8::1]:443":     "[2001:db8::1]:443",
		} {
			input := scheme + "://" + authority
			got, err := RegistryFromURL(input, false)
			if err != nil || got != want {
				t.Errorf("%q: got %q err=%v", input, got, err)
			}
		}
		for _, suffix := range []string{
			"", "ghcr.io/", "ghcr.io/repo", "user:SUPER-SECRET@ghcr.io",
			"ghcr.io?token=SUPER-SECRET", "ghcr.io?", "ghcr.io#",
			"ghcr.io:0", "ghcr.io:65536", "ghcr.io:", "ghcr.io\n", "*.example",
		} {
			input := scheme + "://" + suffix
			if _, err := RegistryFromURL(input, true); err == nil || strings.Contains(err.Error(), "SUPER-SECRET") {
				t.Errorf("expected sanitized rejection for %q: %v", input, err)
			}
		}
		wildcard := scheme + "://*"
		if got, err := RegistryFromURL(wildcard, true); err != nil || got != "*" {
			t.Errorf("wildcard mirror rejected: %q %v", got, err)
		}
		if _, err := RegistryFromURL(wildcard, false); err == nil {
			t.Errorf("wildcard auth URL accepted: %q", wildcard)
		}
	}
	for _, input := range []string{
		"", "ghcr.io", "http://ghcr.io", "https://ghcr.io", "docker://ghcr.io", "ftp://ghcr.io", "helm-oci://ghcr.io",
	} {
		if _, err := RegistryFromURL(input, false); err == nil || strings.Contains(err.Error(), "SUPER-SECRET") {
			t.Errorf("expected sanitized rejection for %q: %v", input, err)
		}
	}
}
