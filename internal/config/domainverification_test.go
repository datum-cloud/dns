// SPDX-License-Identifier: AGPL-3.0-only

package config

import (
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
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
		ZoneClaims:                ZoneClaimsConfig{Enabled: true, MaxEntries: 256, ReservationPeriod: metav1.Duration{Duration: time.Hour}},
	}
	if err := on.Validate(); err != nil {
		t.Errorf("requireDomainVerification: false was refused with zone claims on: %v", err)
	}
}

func TestServingBeforeVerificationRequiresReservations(t *testing.T) {
	off := false
	err := DNSZoneReplicatorControllerConfig{
		RequireDomainVerification: &off,
		ZoneClaims:                ZoneClaimsConfig{Enabled: true, MaxEntries: 256},
	}.Validate()
	if err == nil {
		t.Fatal("requireDomainVerification: false was accepted with reservations off")
	}
	for _, field := range []string{"requireDomainVerification", "zoneClaims.reservationPeriod"} {
		if !strings.Contains(err.Error(), field) {
			t.Errorf("the error does not name %s: %v", field, err)
		}
	}
}

func TestDNSZoneReplicatorValidatesZoneClaims(t *testing.T) {
	c := DNSZoneReplicatorControllerConfig{ZoneClaims: ZoneClaimsConfig{Enabled: true}}
	if err := c.Validate(); err == nil {
		t.Error("an invalid zone claims config was accepted")
	}
}

func TestServeBeforeVerification(t *testing.T) {
	on, off := true, false
	for _, tc := range []struct {
		name    string
		require *bool
		want    bool
	}{
		{"unset", nil, false},
		{"required", &on, false},
		{"not required", &off, true},
	} {
		c := DNSZoneReplicatorControllerConfig{RequireDomainVerification: tc.require}
		if got := c.ServeBeforeVerification(); got != tc.want {
			t.Errorf("%s: ServeBeforeVerification() = %v, want %v", tc.name, got, tc.want)
		}
	}
}
