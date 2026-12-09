// SPDX-License-Identifier: AGPL-3.0-only

package config

import (
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestZoneClaimsDefaultToOff(t *testing.T) {
	var c DNSOperator
	SetObjectDefaults_DNSOperator(&c)
	claims := c.Controllers.DNSZoneReplicator.ZoneClaims
	if claims.Enabled {
		t.Error("zone claims are on by default")
	}
	if claims.MaxEntries != 256 {
		t.Errorf("maxEntries defaults to %d, want 256", claims.MaxEntries)
	}
	if err := claims.Validate(); err != nil {
		t.Errorf("the default config is invalid: %v", err)
	}
}

func TestZoneClaimsRefuseACapTheSchemaCannotHold(t *testing.T) {
	for _, n := range []int{0, -1, MaxZoneClaimEntries + 1} {
		if err := (ZoneClaimsConfig{Enabled: true, MaxEntries: n}).Validate(); err == nil {
			t.Errorf("maxEntries %d was accepted", n)
		}
	}
	if err := (ZoneClaimsConfig{Enabled: true, MaxEntries: MaxZoneClaimEntries}).Validate(); err != nil {
		t.Errorf("maxEntries %d was refused: %v", MaxZoneClaimEntries, err)
	}
}

func TestZoneClaimsIgnoreTheCapWhileOff(t *testing.T) {
	if err := (ZoneClaimsConfig{MaxEntries: MaxZoneClaimEntries + 1}).Validate(); err != nil {
		t.Errorf("a disabled config was refused: %v", err)
	}
}

func TestZoneClaimsReservationPeriod(t *testing.T) {
	var c DNSOperator
	SetObjectDefaults_DNSOperator(&c)
	if p := c.Controllers.DNSZoneReplicator.ZoneClaims.ReservationPeriod.Duration; p != 0 {
		t.Errorf("reservationPeriod defaults to %s, want 0", p)
	}
	claims := ZoneClaimsConfig{Enabled: true, MaxEntries: 1, ReservationPeriod: metav1.Duration{Duration: -time.Second}}
	if err := claims.Validate(); err == nil {
		t.Error("a negative reservationPeriod was accepted")
	}
	claims.Enabled = false
	if err := claims.Validate(); err != nil {
		t.Errorf("a disabled config was refused: %v", err)
	}
	claims = ZoneClaimsConfig{Enabled: true, MaxEntries: 1, ReservationPeriod: metav1.Duration{Duration: 24 * time.Hour}}
	if err := claims.Validate(); err != nil {
		t.Errorf("a positive reservationPeriod was refused: %v", err)
	}
}
