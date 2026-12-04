// SPDX-License-Identifier: AGPL-3.0-only

package main

import (
	"strings"
	"testing"
)

func TestLoadServerConfigRefusesServingUnverifiedWithoutSafeguards(t *testing.T) {
	const header = "apiVersion: dns.networking.miloapis.com/v1alpha1\nkind: DNSOperator\n"
	const gateOff = "controllers:\n  dnsZoneReplicator:\n    requireDomainVerification: false\n"
	const claimsOn = gateOff + "    zoneClaims:\n      enabled: true\n"
	for _, tc := range []struct {
		name   string
		config string
		field  string
	}{
		{"claims off", gateOff, "zoneClaims.enabled"},
		{"reservations off", claimsOn, "zoneClaims.reservationPeriod"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := loadServerConfig([]byte(header + tc.config))
			if err == nil || !strings.Contains(err.Error(), tc.field) {
				t.Errorf("loadServerConfig() error = %v, want one naming %s", err, tc.field)
			}
		})
	}

	c, err := loadServerConfig([]byte(header + claimsOn + "      reservationPeriod: 24h\n"))
	if err != nil {
		t.Fatalf("a config with claims and reservations on was refused: %v", err)
	}
	if c.Controllers.DNSZoneReplicator.ZoneClaims.MaxEntries == 0 {
		t.Error("defaults were not applied")
	}
}
