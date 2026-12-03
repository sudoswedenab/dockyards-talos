// Copyright 2026 Sudo Sweden AB
// SPDX-License-Identifier: Apache-2.0

package registryauth

import (
	"strings"
	"testing"
)

func TestRegistryFromURL(t *testing.T) {
	for _, scheme := range []string{"oci", "docker", "https"} {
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
		"", "ghcr.io", "http://ghcr.io", "ftp://ghcr.io", "helm-oci://ghcr.io",
	} {
		if _, err := RegistryFromURL(input, false); err == nil || strings.Contains(err.Error(), "SUPER-SECRET") {
			t.Errorf("expected sanitized rejection for %q: %v", input, err)
		}
	}
}
