// SPDX-License-Identifier: AGPL-3.0-only

package useragent

import (
	"runtime"
	"testing"
)

func TestString(t *testing.T) {
	platform := " (" + runtime.GOOS + "/" + runtime.GOARCH + ")"

	tests := []struct {
		name    string
		version string
		want    string
	}{
		{name: "release", version: "v1.2.3", want: "datumctl-dns/v1.2.3" + platform},
		{name: "git describe", version: "v0.4.0-3-gabc1234-dirty", want: "datumctl-dns/v0.4.0-3-gabc1234-dirty" + platform},
		{name: "build metadata", version: "1.2.3+build.5", want: "datumctl-dns/1.2.3+build.5" + platform},
		{name: "unstamped", version: "", want: "datumctl-dns/dev" + platform},
		{name: "nothing usable", version: " /()\n", want: "datumctl-dns/dev" + platform},
		{name: "separators dropped", version: "v1.2.3 (evil/1.0)\r\nX-Header: y", want: "datumctl-dns/v1.2.3evil1.0X-Headery" + platform},
		{name: "non-ascii dropped", version: "v1.2.3-bêta", want: "datumctl-dns/v1.2.3-bta" + platform},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := String("datumctl-dns", tt.version); got != tt.want {
				t.Errorf("String(%q) = %q, want %q", tt.version, got, tt.want)
			}
		})
	}
}
