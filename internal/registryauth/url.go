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
	"errors"
	"net/url"
	"strings"
)

// RegistryFromURL converts an oci:// registry URL to Talos' hostname[:port] key.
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
