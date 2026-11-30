// SPDX-License-Identifier: AGPL-3.0-only

package config

import (
	"strings"
	"testing"
)

func TestDomainVerificationIsRequiredByDefault(t *testing.T) {
	var c DNSOperator
	SetObjectDefaults_DNSOperator(&c)
	zones := c.Controllers.DNSZoneReplicator
	if !zones.DomainVerificationRequired() {
		t.Error("domain verification is off by default")
	}
	if err := zones.Validate(); err != nil {
		t.Errorf("the default config is invalid: %v", err)
	}
	if !(DNSZoneReplicatorControllerConfig{}).DomainVerificationRequired() {
		t.Error("an unset requireDomainVerification turns verification off")
	}
}

func TestServingBeforeVerificationRequiresZoneClaims(t *testing.T) {
	off := false
	err := DNSZoneReplicatorControllerConfig{RequireDomainVerification: &off}.Validate()
	if err == nil {
		t.Fatal("requireDomainVerification: false was accepted with zone claims off")
	}
	for _, field := range []string{"requireDomainVerification", "zoneClaims.enabled"} {
		if !strings.Contains(err.Error(), field) {
			t.Errorf("the error does not name %s: %v", field, err)
		}
	}

	on := DNSZoneReplicatorControllerConfig{
		RequireDomainVerification: &off,
		ZoneClaims:                ZoneClaimsConfig{Enabled: true, MaxEntries: 256},
	}
	if err := on.Validate(); err != nil {
		t.Errorf("requireDomainVerification: false was refused with zone claims on: %v", err)
	}
}

func TestDNSZoneReplicatorValidatesZoneClaims(t *testing.T) {
	c := DNSZoneReplicatorControllerConfig{ZoneClaims: ZoneClaimsConfig{Enabled: true}}
	if err := c.Validate(); err == nil {
		t.Error("an invalid zone claims config was accepted")
	}
}
