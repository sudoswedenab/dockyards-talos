// Copyright 2026 Sudo Sweden AB
// SPDX-License-Identifier: Apache-2.0

package registryauth

import (
	"strings"
	"testing"
)

func TestRegistryFromURL(t *testing.T) {
	for input, want := range map[string]string{
		"oci://ghcr.io": "ghcr.io", "oci://GHCR.IO": "ghcr.io",
		"oci://registry.example:5000": "registry.example:5000",
		"oci://[2001:db8::1]:443":     "[2001:db8::1]:443",
	} {
		got, err := RegistryFromURL(input, false)
		if err != nil || got != want {
			t.Errorf("%q: got %q err=%v", input, got, err)
		}
	}
	for _, input := range []string{
		"", "ghcr.io", "https://ghcr.io", "oci://", "oci://ghcr.io/",
		"oci://ghcr.io/repo", "oci://user:SUPER-SECRET@ghcr.io", "oci://ghcr.io?token=SUPER-SECRET",
		"oci://ghcr.io?", "oci://ghcr.io#", "oci://ghcr.io:0", "oci://ghcr.io:65536",
		"oci://ghcr.io:", "oci://ghcr.io\n", "oci://*", "oci://*.example",
	} {
		if _, err := RegistryFromURL(input, false); err == nil || strings.Contains(err.Error(), "SUPER-SECRET") {
			t.Errorf("expected sanitized rejection for %q: %v", input, err)
		}
	}
	if got, err := RegistryFromURL("oci://*", true); err != nil || got != "*" {
		t.Fatalf("wildcard mirror rejected: %q %v", got, err)
	}
}
