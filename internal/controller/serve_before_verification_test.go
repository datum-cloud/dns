// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"testing"

	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	dnsv1alpha1 "go.miloapis.com/dns/api/v1alpha1"
)

func (h *handoff) p1Shadow(name string) *dnsv1alpha1.DNSZone {
	h.t.Helper()
	var z dnsv1alpha1.DNSZone
	if err := h.downstream.Get(context.Background(), client.ObjectKey{Namespace: h.shadowNamespace("p1"), Name: name}, &z); err != nil {
		h.t.Fatal(err)
	}
	return &z
}

func (h *handoff) pendingVerification(project, name string) {
	h.t.Helper()
	h.reconcileZone(project, name)
	if h.shadowExists(project, name) {
		h.t.Errorf("%s/%s still has a shadow while its domain is unverified", project, name)
	}
	z := h.zone(project, name)
	cond := apimeta.FindStatusCondition(z.Status.Conditions, CondAccepted)
	if cond == nil || cond.Status != metav1.ConditionFalse || cond.Reason != ReasonPendingDomainVerification {
		h.t.Errorf("%s/%s Accepted = %+v, want False/PendingDomainVerification", project, name, cond)
	}
	if apimeta.IsStatusConditionTrue(z.Status.Conditions, CondProgrammed) {
		h.t.Errorf("%s/%s is still Programmed after losing its shadow", project, name)
	}
}

func (h *handoff) unverify(project, domain string) {
	h.t.Helper()
	ctx := context.Background()
	var d networkingv1alpha.Domain
	if err := h.client(project).Get(ctx, client.ObjectKey{Namespace: "default", Name: domain}, &d); err != nil {
		h.t.Fatal(err)
	}
	apimeta.SetStatusCondition(&d.Status.Conditions, metav1.Condition{Type: networkingv1alpha.DomainConditionVerified, Status: metav1.ConditionFalse, Reason: "Pending"})
	if err := h.client(project).Status().Update(ctx, &d); err != nil {
		h.t.Fatal(err)
	}
}

func (h *handoff) markProgrammed(project, name string) {
	h.t.Helper()
	z := h.zone(project, name)
	base := z.DeepCopy()
	apimeta.SetStatusCondition(&z.Status.Conditions, metav1.Condition{Type: CondProgrammed, Status: metav1.ConditionTrue, Reason: ReasonProgrammed})
	if err := h.client(project).Status().Patch(context.Background(), z, client.MergeFrom(base)); err != nil {
		h.t.Fatal(err)
	}
}

func TestAnUnverifiedZoneServesWhileTheGateIsOff(t *testing.T) {
	h := newHandoff(t, "p1")
	h.zones.ServeBeforeVerification = true
	h.createZone("p1", "net", "example.net")

	h.admitted("p1", "net")
	if !isServedBeforeVerification(h.p1Shadow("net")) {
		t.Error("the shadow of a zone served before verification is not annotated")
	}
	z := h.zone("p1", "net")
	if cond := apimeta.FindStatusCondition(z.Status.Conditions, CondAccepted); cond != nil && cond.Reason == ReasonPendingDomainVerification {
		t.Errorf("Accepted = %+v, want no PendingDomainVerification", cond)
	}
	if z.Status.DomainRef == nil || z.Status.DomainRef.Name != "example.net" {
		t.Errorf("status.domainRef = %+v, want the zone's Domain", z.Status.DomainRef)
	}

	h.admitted("p1", "net")
	if !isServedBeforeVerification(h.p1Shadow("net")) {
		t.Error("a later patch dropped the served-before-verification annotation")
	}
}

func TestARefusedZoneDoesNotServeWhileTheGateIsOff(t *testing.T) {
	h := newHandoff(t, "p1", "p2")
	h.zones.ServeBeforeVerification = true
	h.createZone("p1", "apex", "example.net")
	h.createZone("p2", "sub", "sub.example.net")

	h.admitted("p1", "apex")
	h.refused("p2", "sub")
}

func TestTurningTheGateBackOnStopsOnlyZonesServedBeforeVerification(t *testing.T) {
	h := newHandoff(t, "p1")
	h.zones.ServeBeforeVerification = true
	h.createZone("p1", "net", "example.net")
	h.createZone("p1", "com", "example.com")
	h.admitted("p1", "net")
	h.admitted("p1", "com")
	h.markProgrammed("p1", "net")

	h.zones.ServeBeforeVerification = false
	h.pendingVerification("p1", "net")
	h.admitted("p1", "com")
	if !isServedBeforeVerification(h.p1Shadow("com")) {
		t.Error("a patch with the gate on dropped the served-before-verification annotation")
	}
}

func TestAShadowFromBeforeTheGateWasOffKeepsServing(t *testing.T) {
	h := newHandoff(t, "p1")
	h.createZone("p1", "com", "example.com")
	h.admitted("p1", "com")
	h.unverify("p1", "example.com")

	h.zones.ServeBeforeVerification = true
	h.admitted("p1", "com")
	if isServedBeforeVerification(h.p1Shadow("com")) {
		t.Error("a shadow created with the gate on gained the served-before-verification annotation")
	}

	h.zones.ServeBeforeVerification = false
	h.reconcileZone("p1", "com")
	if !h.shadowExists("p1", "com") {
		t.Error("turning the gate back on removed a shadow it did not create")
	}
}
