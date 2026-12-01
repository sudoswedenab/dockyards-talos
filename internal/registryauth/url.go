// Copyright 2026 Sudo Sweden AB
// SPDX-License-Identifier: Apache-2.0

package registryauth

import (
	"errors"
	"net/url"
	"strings"
)

// RegistryFromURL converts the public OCI URL to Talos' hostname[:port] key.
// Wildcards are permitted only for mirror configurations.
func RegistryFromURL(raw string, allowWildcard bool) (string, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "oci" || u.Opaque != "" || u.User != nil ||
		u.Host == "" || u.Path != "" || u.RawQuery != "" || u.ForceQuery ||
		u.Fragment != "" || strings.Contains(raw, "#") {
		return "", errors.New("url must be oci://hostname with an optional port, without credentials, path, query, or fragment")
	}
	if u.Host == "*" {
		if allowWildcard {
			return "*", nil
		}

		return "", errors.New("wildcard registry URLs are only supported for mirrors")
	}
	if strings.Contains(u.Host, "*") {
		return "", errors.New("registry hostname must not contain wildcards")
	}
	if err := ValidateRegistry(u.Host); err != nil {
		return "", err
	}

	return strings.ToLower(u.Host), nil
}
