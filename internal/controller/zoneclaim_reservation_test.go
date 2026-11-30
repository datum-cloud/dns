// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"testing"
	"time"

	apimeta "k8s.io/apimachinery/pkg/api/meta"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	dnsv1alpha1 "go.miloapis.com/dns/api/v1alpha1"
)

const testReservationPeriod = time.Hour

type claimClock struct{ now metav1.Time }

func (c *claimClock) advance(d time.Duration) { c.now = metav1.NewTime(c.now.Add(d)) }

func reservingClaims(t *testing.T, gone map[string]bool, objs ...client.Object) (*ZoneClaims, client.Client, *claimClock) {
	t.Helper()
	z, cl := newClaimTestClaims(t, gone, objs...)
	clock := &claimClock{now: claimNow}
	z.now = func() metav1.Time { return clock.now }
	z.ReservationPeriod = testReservationPeriod
	return z, cl, clock
}

func admitAs(t *testing.T, z *ZoneClaims, claim dnsv1alpha1.ZoneClaimEntry, want dnsv1alpha1.ZoneClaimState) dnsv1alpha1.ZoneClaimEntry {
	t.Helper()
	got, _, err := z.Admit(context.Background(), claim)
	if err != nil {
		t.Fatal(err)
	}
	if got.State != want {
		t.Fatalf("%s/%s = %+v, want %s", claim.Zone.Cluster, claim.Zone.Name, got, want)
	}
	return got
}

func TestReleaseReservesTheNameForItsProject(t *testing.T) {
	z, cl, clock := reservingClaims(t, nil)
	ctx := context.Background()
	first := claimTestZone("p1", "first", "example.com")
	admitAs(t, z, first, dnsv1alpha1.ZoneClaimActive)
	if err := z.Release(ctx, first); err != nil {
		t.Fatal(err)
	}
	entries := claimSetEntries(t, cl, "example.com")
	wantUntil := metav1.NewTime(claimNow.Add(testReservationPeriod))
	if len(entries) != 1 || entries[0].State != dnsv1alpha1.ZoneClaimReserved || entries[0].Zone != nil ||
		entries[0].ReservedUntil == nil || !entries[0].ReservedUntil.Equal(&wantUntil) {
		t.Fatalf("entries = %+v, want one Reserved entry until %s", entries, wantUntil)
	}

	other := admitAs(t, z, claimTestZone("p2", "other", "example.com"), dnsv1alpha1.ZoneClaimContested)
	if other.Reason != dnsv1alpha1.ZoneClaimClaimedByAnotherProject {
		t.Errorf("other project's reason = %s, want %s", other.Reason, dnsv1alpha1.ZoneClaimClaimedByAnotherProject)
	}
	admitAs(t, z, claimTestZone("p2", "shop", "shop.example.com"), dnsv1alpha1.ZoneClaimContested)

	clock.advance(testReservationPeriod / 2)
	again := claimTestZone("p1", "again", "example.com")
	again.Zone.Namespace = "elsewhere"
	got := admitAs(t, z, again, dnsv1alpha1.ZoneClaimActive)
	if got.ReservedUntil != nil || got.Zone.UID != again.Zone.UID || got.Zone.Namespace != "elsewhere" {
		t.Errorf("recreated zone's entry = %+v, want it bound with no reservedUntil", got)
	}
	entries = claimSetEntries(t, cl, "example.com")
	if len(entries) != 3 || entries[0].Zone == nil || entries[0].Zone.UID != again.Zone.UID {
		t.Fatalf("entries = %+v, want the reserved entry rebound in first place", entries)
	}
}

func TestAReservationExpires(t *testing.T) {
	z, cl, clock := reservingClaims(t, nil)
	first := claimTestZone("p1", "first", "example.com")
	waiting := claimTestZone("p2", "waiting", "example.com")
	admitAs(t, z, first, dnsv1alpha1.ZoneClaimActive)
	admitAs(t, z, waiting, dnsv1alpha1.ZoneClaimContested)
	if err := z.Release(context.Background(), first); err != nil {
		t.Fatal(err)
	}

	clock.advance(testReservationPeriod - time.Second)
	admitAs(t, z, waiting, dnsv1alpha1.ZoneClaimContested)

	clock.advance(time.Second)
	admitAs(t, z, waiting, dnsv1alpha1.ZoneClaimActive)
	if entries := claimSetEntries(t, cl, "example.com"); len(entries) != 1 || entries[0].Zone.UID != waiting.Zone.UID {
		t.Fatalf("entries = %+v, want only the waiting zone", entries)
	}
	admitAs(t, z, claimTestZone("p1", "late", "example.com"), dnsv1alpha1.ZoneClaimContested)
}

func TestReleasingAWaitingZoneReservesNothing(t *testing.T) {
	z, cl, _ := reservingClaims(t, nil)
	ctx := context.Background()
	first := claimTestZone("p1", "first", "example.com")
	waiting := claimTestZone("p2", "waiting", "example.com")
	admitAs(t, z, first, dnsv1alpha1.ZoneClaimActive)
	admitAs(t, z, waiting, dnsv1alpha1.ZoneClaimContested)
	if err := z.Release(ctx, waiting); err != nil {
		t.Fatal(err)
	}
	if entries := claimSetEntries(t, cl, "example.com"); len(entries) != 1 || entries[0].Zone.UID != first.Zone.UID {
		t.Fatalf("entries = %+v, want only the first zone", entries)
	}
	if err := z.Release(ctx, first); err != nil {
		t.Fatal(err)
	}
	admitAs(t, z, claimTestZone("p2", "back", "example.com"), dnsv1alpha1.ZoneClaimContested)
}

func TestReleaseWithoutAReservationPeriodFreesTheName(t *testing.T) {
	z, cl, _ := reservingClaims(t, nil)
	z.ReservationPeriod = 0
	first := claimTestZone("p1", "first", "example.com")
	waiting := claimTestZone("p2", "waiting", "example.com")
	admitAs(t, z, first, dnsv1alpha1.ZoneClaimActive)
	admitAs(t, z, waiting, dnsv1alpha1.ZoneClaimContested)
	if err := z.Release(context.Background(), first); err != nil {
		t.Fatal(err)
	}
	entries := claimSetEntries(t, cl, "example.com")
	if len(entries) != 1 || entries[0].Zone.UID != waiting.Zone.UID || entries[0].State != dnsv1alpha1.ZoneClaimActive {
		t.Fatalf("entries = %+v, want the waiting zone Active alone", entries)
	}
}

func TestAReservationKeepsItsPreexistingOverlap(t *testing.T) {
	parent := claimTestZone("p1", "parent", "example.com")
	child := claimTestZone("p2", "child", "shop.example.com")
	set := &dnsv1alpha1.ZoneClaimSet{}
	set.Namespace = claimTestNS
	set.Name = "example.com"
	for _, e := range []dnsv1alpha1.ZoneClaimEntry{parent, child} {
		e.State = dnsv1alpha1.ZoneClaimActive
		e.PreexistingOverlap = true
		e.Since = claimArrived
		set.Spec.Entries = append(set.Spec.Entries, e)
	}
	z, cl, _ := reservingClaims(t, nil, set)
	if err := z.Release(context.Background(), parent); err != nil {
		t.Fatal(err)
	}
	entries := claimSetEntries(t, cl, "example.com")
	if len(entries) != 2 || entries[0].State != dnsv1alpha1.ZoneClaimReserved || !entries[0].PreexistingOverlap {
		t.Fatalf("parent = %+v, want Reserved with preexistingOverlap", entries[0])
	}
	if entries[1].State != dnsv1alpha1.ZoneClaimActive {
		t.Errorf("child = %+v, want it still Active", entries[1])
	}
}

func TestAdmitReservesTheClaimOfAZoneThatNoLongerExists(t *testing.T) {
	stale := claimTestZone("p1", "first", "example.com")
	z, cl, _ := reservingClaims(t, map[string]bool{stale.Zone.UID: true})
	admitAs(t, z, stale, dnsv1alpha1.ZoneClaimActive)
	admitAs(t, z, claimTestZone("p2", "waiting", "example.com"), dnsv1alpha1.ZoneClaimContested)

	recreated := claimTestZone("p1", "first", "example.com")
	recreated.Zone.UID = "p1-first-recreated"
	admitAs(t, z, recreated, dnsv1alpha1.ZoneClaimActive)
	entries := claimSetEntries(t, cl, "example.com")
	if len(entries) != 2 || entries[0].Zone == nil || entries[0].Zone.UID != recreated.Zone.UID {
		t.Fatalf("entries = %+v, want the recreated zone bound to the first entry", entries)
	}
}

func TestAReservedNameWaitsForItsProjectThroughTheControllers(t *testing.T) {
	h := newHandoff(t, "p1", "p2")
	clock := &claimClock{now: claimNow}
	h.zones.ZoneClaims.now = func() metav1.Time { return clock.now }
	h.zones.ZoneClaims.ReservationPeriod = testReservationPeriod
	h.createZone("p1", "first", "example.com")
	h.createZone("p2", "second", "example.com")
	h.admitted("p1", "first")
	h.refused("p2", "second")

	h.deleteZone("p1", "first")
	h.refused("p2", "second")

	h.createZone("p1", "again", "example.com")
	h.admitted("p1", "again")
	h.refused("p2", "second")
}

func TestAWaitingZoneServesOnceTheReservationExpires(t *testing.T) {
	h := newHandoff(t, "p1", "p2")
	clock := &claimClock{now: claimNow}
	h.zones.ZoneClaims.now = func() metav1.Time { return clock.now }
	h.zones.ZoneClaims.ReservationPeriod = testReservationPeriod
	h.createZone("p1", "first", "example.com")
	h.createZone("p2", "second", "example.com")
	h.admitted("p1", "first")
	h.refused("p2", "second")

	h.deleteZone("p1", "first")
	h.refused("p2", "second")
	clock.advance(testReservationPeriod)
	h.admitted("p2", "second")
}

func TestADeletedWaitingZoneReservesNothingThroughTheControllers(t *testing.T) {
	h := newHandoff(t, "p1", "p2")
	h.zones.ZoneClaims.ReservationPeriod = testReservationPeriod
	h.createZone("p1", "first", "example.com")
	h.createZone("p2", "second", "example.com")
	h.admitted("p1", "first")
	h.refused("p2", "second")

	h.deleteZone("p2", "second")
	entries := claimSetEntries(t, h.downstream, "example.com")
	if len(entries) != 1 || entries[0].Zone == nil || entries[0].Zone.Cluster != "p1" {
		t.Fatalf("entries = %+v, want only p1's zone", entries)
	}
}

func TestADeletedZoneWithASuccessorInItsProjectReservesNothing(t *testing.T) {
	z, cl, _ := reservingClaims(t, nil)
	one := claimTestZone("p1", "one", "example.com")
	two := claimTestZone("p1", "two", "example.com")
	admitAs(t, z, one, dnsv1alpha1.ZoneClaimActive)
	admitAs(t, z, two, dnsv1alpha1.ZoneClaimContested)
	if err := z.Release(context.Background(), one); err != nil {
		t.Fatal(err)
	}
	if entries := claimSetEntries(t, cl, "example.com"); len(entries) != 1 || entries[0].Zone.UID != two.Zone.UID {
		t.Fatalf("entries = %+v, want only the second zone", entries)
	}
	admitAs(t, z, two, dnsv1alpha1.ZoneClaimActive)
	three := admitAs(t, z, claimTestZone("p1", "three", "example.com"), dnsv1alpha1.ZoneClaimContested)
	if three.Reason != dnsv1alpha1.ZoneClaimDuplicateZoneInProject {
		t.Errorf("third zone's reason = %s, want %s", three.Reason, dnsv1alpha1.ZoneClaimDuplicateZoneInProject)
	}
}

func TestANewZoneDoesNotDemoteTheZoneThatTookOverItsProjectsName(t *testing.T) {
	h := newHandoff(t, "p1")
	clock := &claimClock{now: claimNow}
	h.zones.ZoneClaims.now = func() metav1.Time { return clock.now }
	h.zones.ZoneClaims.ReservationPeriod = testReservationPeriod
	h.createZone("p1", "one", "example.com")
	h.createZone("p1", "two", "example.com")
	h.admitted("p1", "one")
	h.refused("p1", "two")

	h.deleteZone("p1", "one")
	h.admitted("p1", "two")

	h.createZone("p1", "three", "example.com")
	h.refused("p1", "three")
	entries := claimSetEntries(t, h.downstream, "example.com")
	if len(entries) != 2 || entries[0].Zone.Name != "two" || entries[0].State != dnsv1alpha1.ZoneClaimActive {
		t.Fatalf("entries = %+v, want two Active ahead of three", entries)
	}
	if !h.shadowExists("p1", "two") {
		t.Error("p1/two lost its shadow, want it still serving")
	}
	if cond := apimeta.FindStatusCondition(h.zone("p1", "three").Status.Conditions, CondAccepted); cond == nil ||
		cond.Message != "Zone default/two in this project already serves example.com." {
		t.Errorf("three Accepted = %+v, want it refused as a duplicate of two", cond)
	}
}

func TestAdmitHandsAGoneZonesNameToTheProjectsWaitingZone(t *testing.T) {
	stale := claimTestZone("p1", "one", "example.com")
	gone := map[string]bool{}
	z, cl, _ := reservingClaims(t, gone)
	two := claimTestZone("p1", "two", "example.com")
	admitAs(t, z, stale, dnsv1alpha1.ZoneClaimActive)
	admitAs(t, z, two, dnsv1alpha1.ZoneClaimContested)
	gone[stale.Zone.UID] = true

	admitAs(t, z, claimTestZone("p1", "three", "example.com"), dnsv1alpha1.ZoneClaimContested)
	entries := claimSetEntries(t, cl, "example.com")
	if len(entries) != 2 || entries[0].Zone.UID != two.Zone.UID || entries[0].State != dnsv1alpha1.ZoneClaimActive {
		t.Fatalf("entries = %+v, want the second zone Active ahead of the third", entries)
	}
}

func TestAdmitKeepsTheClaimOfAGoneZoneWhoseShadowRemains(t *testing.T) {
	deep := claimTestZone("p1", "deep", "a.sub.example.com")
	z, cl, _ := reservingClaims(t, map[string]bool{deep.Zone.UID: true})
	z.ZoneServed = func(context.Context, dnsv1alpha1.ZoneClaimEntry) (bool, error) { return true, nil }
	admitAs(t, z, deep, dnsv1alpha1.ZoneClaimActive)
	admitAs(t, z, claimTestZone("p2", "sub", "sub.example.com"), dnsv1alpha1.ZoneClaimContested)

	entries := claimSetEntries(t, cl, "example.com")
	if len(entries) != 2 || entries[0].Zone == nil || entries[0].Zone.UID != deep.Zone.UID || entries[0].ReservedUntil != nil {
		t.Fatalf("entries = %+v, want p1/deep still bound and unreserved", entries)
	}
}
