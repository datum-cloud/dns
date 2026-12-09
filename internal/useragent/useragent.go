// SPDX-License-Identifier: AGPL-3.0-only

// Package useragent builds the User-Agent the binaries that call the control
// plane on a person's behalf identify themselves with.
package useragent

import (
	"fmt"
	"runtime"
	"strings"
)

// fallbackVersion stands in for a build that was not stamped with a version.
const fallbackVersion = "dev"

// String returns "<product>/<version> (<GOOS>/<GOARCH>)". The control plane
// attributes a request to a client by the product token alone, so version is
// reduced to characters that cannot end the token or start another one.
func String(product, version string) string {
	return fmt.Sprintf("%s/%s (%s/%s)", product, sanitizeVersion(version), runtime.GOOS, runtime.GOARCH)
}

func sanitizeVersion(version string) string {
	version = strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= 'A' && r <= 'Z', r >= '0' && r <= '9':
			return r
		case strings.ContainsRune("._+-", r):
			return r
		}
		return -1
	}, version)
	if version == "" {
		return fallbackVersion
	}
	return version
}
