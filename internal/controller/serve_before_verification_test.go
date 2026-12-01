// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"testing"

	networkingv1alpha "go.datum.net/network-services-operator/api/v1alpha"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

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

func TestAZoneDemotedWhileCreatingItsShadowWithdrawsWhileTheGateIsOff(t *testing.T) {
	h := newHandoff(t, "p1", "p2")
	h.zones.ServeBeforeVerification = true
	h.createZone("p1", "apex", "example.net")
	h.createZone("p2", "sub", "sub.example.net")
	h.createZone("p1", "deep", "a.sub.example.net")
	h.admitted("p1", "apex")
	h.refused("p2", "sub")

	raced := false
	racing := interceptor.NewClient(h.downstream.(client.WithWatch), interceptor.Funcs{
		Create: func(ctx context.Context, c client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
			if _, ok := obj.(*dnsv1alpha1.DNSZone); ok && obj.GetName() == "deep" && !raced {
				raced = true
				h.deleteZone("p1", "apex")
				h.reconcileZone("p2", "sub")
			}
			return c.Create(ctx, obj, opts...)
		},
	})
	h.zones.DownstreamClient = racing
	h.zones.ZoneClaims.Reader = racing
	h.zones.ZoneClaims.Writer = racing

	h.reconcileZone("p1", "deep")
	if !raced {
		t.Fatal("p1/deep never created its shadow")
	}
	if h.shadowExists("p1", "deep") && h.shadowExists("p2", "sub") {
		t.Error("p1 and p2 both serve overlapping names")
	}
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
	if isServedBeforeVerification(h.p1Shadow("com")) {
		t.Error("a verified zone kept the served-before-verification annotation after serving with the gate on")
	}
}

func TestAZoneVerifiedAfterTheGateReturnsKeepsItsShadowOnALapse(t *testing.T) {
	h := newHandoff(t, "p1")
	h.zones.ServeBeforeVerification = true
	h.createZone("p1", "apex", "example.com")
	h.admitted("p1", "apex")

	h.zones.ServeBeforeVerification = false
	h.admitted("p1", "apex")
	h.unverify("p1", "example.com")
	h.reconcileZone("p1", "apex")
	if !h.shadowExists("p1", "apex") {
		t.Error("a zone that served verified with the gate on lost its shadow when its domain lapsed")
	}
}

func TestAZoneWaitingOnAnotherProjectStopsServingUnverifiedWhenTheGateReturns(t *testing.T) {
	h := newHandoff(t, "p1", "p2")
	h.zones.ServeBeforeVerification = true
	h.createZone("p1", "net", "example.net")
	h.createZone("p2", "sub", "sub.example.net")
	h.admitted("p1", "net")
	h.refused("p2", "sub")
	delete(h.mgr.clusters, "p2")

	h.zones.ServeBeforeVerification = false
	h.reconcileZone("p1", "net")
	if h.shadowExists("p1", "net") {
		t.Error("an unverified zone waiting on another project's zone kept its shadow after the gate returned")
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

func TestRecordSetsAreNotMirroredIntoAWithdrawnShadow(t *testing.T) {
	h := newHandoff(t, "p1")
	ctx := context.Background()
	h.zones.ServeBeforeVerification = true
	h.createZone("p1", "net", "example.net")
	h.admitted("p1", "net")

	shadow := h.p1Shadow("net")
	shadow.Finalizers = append(shadow.Finalizers, downstreamZoneFinalizer)
	if err := h.downstream.Update(ctx, shadow); err != nil {
		t.Fatal(err)
	}
	rs := &dnsv1alpha1.DNSRecordSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "www", UID: "p1-www"},
		Spec: dnsv1alpha1.DNSRecordSetSpec{
			DNSZoneRef: corev1.LocalObjectReference{Name: "net"},
			RecordType: dnsv1alpha1.RRTypeA,
			Records:    []dnsv1alpha1.RecordEntry{{Name: "www", A: &dnsv1alpha1.ARecordSpec{Content: "192.0.2.1"}}},
		},
	}
	if err := h.client("p1").Create(ctx, rs); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		h.reconcileRecordSet("p1", "www")
	}
	mirrored := &dnsv1alpha1.DNSRecordSet{ObjectMeta: metav1.ObjectMeta{Namespace: h.shadowNamespace("p1"), Name: "www"}}
	if err := h.downstream.Get(ctx, client.ObjectKeyFromObject(mirrored), mirrored); err != nil {
		t.Fatalf("the record set was not mirrored while the zone served: %v", err)
	}

	h.zones.ServeBeforeVerification = false
	h.reconcileZone("p1", "net")
	if h.p1Shadow("net").DeletionTimestamp.IsZero() {
		t.Fatal("turning the gate back on did not delete the zone's shadow")
	}
	if err := h.downstream.Delete(ctx, mirrored); err != nil {
		t.Fatal(err)
	}

	for range 3 {
		if res := h.reconcileRecordSet("p1", "www"); res.RequeueAfter == 0 {
			t.Errorf("record set under a withdrawn shadow does not requeue")
		}
	}
	if err := h.downstream.Get(ctx, client.ObjectKeyFromObject(mirrored), &dnsv1alpha1.DNSRecordSet{}); !apierrors.IsNotFound(err) {
		t.Errorf("the record set was mirrored into a terminating shadow zone: %v", err)
	}
}

func TestRecordSetsAreMirroredIntoATerminatingShadowWithoutZoneClaims(t *testing.T) {
	h := newHandoff(t, "p1")
	ctx := context.Background()
	h.createZone("p1", "com", "example.com")
	h.admitted("p1", "com")
	h.records.ZoneClaims = false

	shadow := h.p1Shadow("com")
	shadow.Finalizers = append(shadow.Finalizers, downstreamZoneFinalizer)
	if err := h.downstream.Update(ctx, shadow); err != nil {
		t.Fatal(err)
	}
	if err := h.downstream.Delete(ctx, shadow); err != nil {
		t.Fatal(err)
	}
	if h.p1Shadow("com").DeletionTimestamp.IsZero() {
		t.Fatal("the zone's shadow is not terminating")
	}
	rs := &dnsv1alpha1.DNSRecordSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "www", UID: "p1-www"},
		Spec: dnsv1alpha1.DNSRecordSetSpec{
			DNSZoneRef: corev1.LocalObjectReference{Name: "com"},
			RecordType: dnsv1alpha1.RRTypeA,
			Records:    []dnsv1alpha1.RecordEntry{{Name: "www", A: &dnsv1alpha1.ARecordSpec{Content: "192.0.2.1"}}},
		},
	}
	if err := h.client("p1").Create(ctx, rs); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		h.reconcileRecordSet("p1", "www")
	}
	mirrored := client.ObjectKey{Namespace: h.shadowNamespace("p1"), Name: "www"}
	if err := h.downstream.Get(ctx, mirrored, &dnsv1alpha1.DNSRecordSet{}); err != nil {
		t.Errorf("without zone claims the record set was not mirrored: %v", err)
	}
}

func TestRecordSetsAreNotMirroredIntoAWithdrawnShadowAfterReturningToDefaults(t *testing.T) {
	h := newHandoff(t, "p1")
	ctx := context.Background()
	h.zones.ServeBeforeVerification = true
	h.createZone("p1", "net", "example.net")
	h.admitted("p1", "net")

	shadow := h.p1Shadow("net")
	shadow.Finalizers = append(shadow.Finalizers, downstreamZoneFinalizer)
	if err := h.downstream.Update(ctx, shadow); err != nil {
		t.Fatal(err)
	}
	rs := &dnsv1alpha1.DNSRecordSet{
		ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "www", UID: "p1-www"},
		Spec: dnsv1alpha1.DNSRecordSetSpec{
			DNSZoneRef: corev1.LocalObjectReference{Name: "net"},
			RecordType: dnsv1alpha1.RRTypeA,
			Records:    []dnsv1alpha1.RecordEntry{{Name: "www", A: &dnsv1alpha1.ARecordSpec{Content: "192.0.2.1"}}},
		},
	}
	if err := h.client("p1").Create(ctx, rs); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		h.reconcileRecordSet("p1", "www")
	}
	mirrored := &dnsv1alpha1.DNSRecordSet{ObjectMeta: metav1.ObjectMeta{Namespace: h.shadowNamespace("p1"), Name: "www"}}
	if err := h.downstream.Get(ctx, client.ObjectKeyFromObject(mirrored), mirrored); err != nil {
		t.Fatalf("the record set was not mirrored while the zone served: %v", err)
	}

	h.zones.ServeBeforeVerification = false
	h.zones.ZoneClaims = nil
	h.records.ZoneClaims = false
	h.reconcileZone("p1", "net")
	if h.p1Shadow("net").DeletionTimestamp.IsZero() {
		t.Fatal("returning to the defaults did not delete the unverified zone's shadow")
	}
	if err := h.downstream.Delete(ctx, mirrored); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		h.reconcileRecordSet("p1", "www")
	}
	if err := h.downstream.Get(ctx, client.ObjectKeyFromObject(mirrored), &dnsv1alpha1.DNSRecordSet{}); !apierrors.IsNotFound(err) {
		t.Errorf("the record set was mirrored back into the withdrawn shadow, so its finalizer never finishes: %v", err)
	}
}
