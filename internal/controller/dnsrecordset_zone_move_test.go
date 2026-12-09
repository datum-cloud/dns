// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/util/workqueue"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	mcreconcile "sigs.k8s.io/multicluster-runtime/pkg/reconcile"

	dnsv1alpha1 "go.miloapis.com/dns/api/v1alpha1"
)

type schemedCluster struct {
	isolationCluster
	scheme *runtime.Scheme
}

func (c *schemedCluster) GetScheme() *runtime.Scheme { return c.scheme }

type zoneMoveFixture struct {
	scheme     *runtime.Scheme
	upstream   client.Client
	downstream client.Client
	record     *dnsv1alpha1.DNSRecordSet
	shadowKey  client.ObjectKey
	oldZone    *dnsv1alpha1.DNSZone
	newZone    *dnsv1alpha1.DNSZone
	gatewayRef metav1.OwnerReference
}

func newZoneMoveFixture(t *testing.T, newZoneMutate func(*dnsv1alpha1.DNSZone), funcs interceptor.Funcs) *zoneMoveFixture {
	t.Helper()
	scheme := newTestScheme(t)
	namespace := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "project", UID: "project-uid"}}
	oldZone := &dnsv1alpha1.DNSZone{
		ObjectMeta: metav1.ObjectMeta{Name: "example-com", Namespace: namespace.Name, UID: "zone-a-uid"},
		Spec:       dnsv1alpha1.DNSZoneSpec{DomainName: "example.com"},
	}
	newZone := &dnsv1alpha1.DNSZone{
		ObjectMeta: metav1.ObjectMeta{Name: "sub-example-com", Namespace: namespace.Name, UID: "zone-b-uid"},
		Spec:       dnsv1alpha1.DNSZoneSpec{DomainName: "sub.example.com"},
	}
	if newZoneMutate != nil {
		newZoneMutate(newZone)
	}
	gatewayRef := metav1.OwnerReference{
		APIVersion: "gateway.networking.k8s.io/v1",
		Kind:       "Gateway",
		Name:       "gw",
		UID:        "gateway-uid",
	}
	isController := true
	record := &dnsv1alpha1.DNSRecordSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:       "app",
			Namespace:  namespace.Name,
			UID:        "record-uid",
			Finalizers: []string{rsFinalizer},
			OwnerReferences: []metav1.OwnerReference{
				gatewayRef,
				{
					APIVersion:         dnsv1alpha1.GroupVersion.String(),
					Kind:               "DNSZone",
					Name:               oldZone.Name,
					UID:                oldZone.UID,
					Controller:         &isController,
					BlockOwnerDeletion: &isController,
				},
			},
		},
		Spec: dnsv1alpha1.DNSRecordSetSpec{
			DNSZoneRef: corev1.LocalObjectReference{Name: newZone.Name},
			RecordType: dnsv1alpha1.RRTypeCNAME,
			Records: []dnsv1alpha1.RecordEntry{{
				Name:  "app",
				CNAME: &dnsv1alpha1.CNAMERecordSpec{Content: "gw.example.net."},
			}},
		},
	}
	shadow := record.DeepCopy()
	shadow.Namespace = "ns-project-uid"
	shadow.Finalizers = nil
	shadow.OwnerReferences = nil
	shadow.UID = ""
	shadow.Spec.DNSZoneRef.Name = oldZone.Name
	shadow.Spec.Records[0].Name = "app.sub"
	anchor := &corev1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: "anchor-" + string(record.UID), Namespace: shadow.Namespace, CreationTimestamp: metav1.Now()}}

	return &zoneMoveFixture{
		scheme: scheme,
		upstream: fake.NewClientBuilder().WithScheme(scheme).
			WithObjects(namespace, oldZone, newZone, record).
			WithStatusSubresource(&dnsv1alpha1.DNSRecordSet{}).
			WithInterceptorFuncs(funcs).
			Build(),
		downstream: fake.NewClientBuilder().WithScheme(scheme).WithObjects(shadow, anchor).Build(),
		record:     record,
		shadowKey:  client.ObjectKeyFromObject(shadow),
		oldZone:    oldZone,
		newZone:    newZone,
		gatewayRef: gatewayRef,
	}
}

func (f *zoneMoveFixture) reconcile(t *testing.T, zoneClaims bool, times int) error {
	t.Helper()
	r := &DNSRecordSetReplicator{
		mgr:              &isolationManager{upstream: &schemedCluster{isolationCluster{client: f.upstream}, f.scheme}},
		DownstreamClient: f.downstream,
		ZoneClaims:       zoneClaims,
	}
	req := mcreconcile.Request{ClusterName: "project", Request: ctrl.Request{NamespacedName: client.ObjectKeyFromObject(f.record)}}
	for range times {
		if _, err := r.Reconcile(context.Background(), req); err != nil {
			return err
		}
	}
	return nil
}

func (f *zoneMoveFixture) get(t *testing.T) (dnsv1alpha1.DNSRecordSet, dnsv1alpha1.DNSRecordSet) {
	t.Helper()
	var record, shadow dnsv1alpha1.DNSRecordSet
	if err := f.upstream.Get(context.Background(), client.ObjectKeyFromObject(f.record), &record); err != nil {
		t.Fatal(err)
	}
	if err := f.downstream.Get(context.Background(), f.shadowKey, &shadow); err != nil {
		t.Fatal(err)
	}
	return record, shadow
}

func hasOwnerRef(refs []metav1.OwnerReference, want metav1.OwnerReference) bool {
	for _, ref := range refs {
		if ref == want {
			return true
		}
	}
	return false
}

func TestDNSRecordSetReplicator_ZoneRefMoveReplacesStaleController(t *testing.T) {
	for _, zoneClaims := range []bool{false, true} {
		f := newZoneMoveFixture(t, nil, interceptor.Funcs{})

		if err := f.reconcile(t, zoneClaims, 3); err != nil {
			t.Fatalf("zoneClaims=%v: reconcile after dnsZoneRef move: %v", zoneClaims, err)
		}

		record, shadow := f.get(t)
		if !metav1.IsControlledBy(&record, f.newZone) {
			t.Fatalf("zoneClaims=%v: record set not controlled by new zone: %+v", zoneClaims, record.OwnerReferences)
		}
		for _, ref := range record.OwnerReferences {
			if ref.UID == f.oldZone.UID {
				t.Fatalf("zoneClaims=%v: owner reference to old zone retained: %+v", zoneClaims, record.OwnerReferences)
			}
		}
		if !hasOwnerRef(record.OwnerReferences, f.gatewayRef) {
			t.Fatalf("zoneClaims=%v: owner reference from another kind dropped: %+v", zoneClaims, record.OwnerReferences)
		}
		if shadow.Spec.DNSZoneRef.Name != f.newZone.Name || shadow.Spec.Records[0].Name != "app" {
			t.Fatalf("zoneClaims=%v: shadow still targets the old zone: %+v", zoneClaims, shadow.Spec)
		}
	}
}

func TestDNSRecordSetReplicator_ZoneRefMoveRejectsStaleResourceVersion(t *testing.T) {
	lateRef := metav1.OwnerReference{APIVersion: "v1", Kind: "ConfigMap", Name: "late", UID: "late-uid"}
	var raced bool
	f := newZoneMoveFixture(t, nil, interceptor.Funcs{
		Patch: func(ctx context.Context, c client.WithWatch, obj client.Object, patch client.Patch, opts ...client.PatchOption) error {
			if _, ok := obj.(*dnsv1alpha1.DNSRecordSet); ok && !raced {
				raced = true
				var current dnsv1alpha1.DNSRecordSet
				if err := c.Get(ctx, client.ObjectKeyFromObject(obj), &current); err != nil {
					return err
				}
				current.OwnerReferences = append(current.OwnerReferences, lateRef)
				if err := c.Update(ctx, &current); err != nil {
					return err
				}
			}
			return c.Patch(ctx, obj, patch, opts...)
		},
	})

	if err := f.reconcile(t, false, 1); !apierrors.IsConflict(err) {
		t.Fatalf("owner reference patch over a stale read: got %v, want conflict", err)
	}

	record, _ := f.get(t)
	if !hasOwnerRef(record.OwnerReferences, lateRef) {
		t.Fatalf("concurrently added owner reference lost: %+v", record.OwnerReferences)
	}
}

func TestDNSRecordSetReplicator_ZoneRefMoveToRefusedZoneKeepsShadow(t *testing.T) {
	f := newZoneMoveFixture(t, func(z *dnsv1alpha1.DNSZone) {
		z.Status.Conditions = []metav1.Condition{{
			Type:   CondAccepted,
			Status: metav1.ConditionFalse,
			Reason: ReasonDNSZoneInUse,
		}}
	}, interceptor.Funcs{})

	if err := f.reconcile(t, true, 3); err != nil {
		t.Fatal(err)
	}

	record, shadow := f.get(t)
	if metav1.IsControlledBy(&record, f.newZone) {
		t.Fatalf("record set adopted by a refused zone: %+v", record.OwnerReferences)
	}
	if shadow.Spec.DNSZoneRef.Name != f.oldZone.Name {
		t.Fatalf("shadow moved into a refused zone: %+v", shadow.Spec)
	}
}

func TestDNSRecordSetReplicator_ZoneRefMoveBackRestoresOriginalZone(t *testing.T) {
	f := newZoneMoveFixture(t, nil, interceptor.Funcs{})
	if err := f.reconcile(t, true, 3); err != nil {
		t.Fatal(err)
	}

	record, _ := f.get(t)
	record.Spec.DNSZoneRef.Name = f.oldZone.Name
	record.Spec.Records[0].Name = "app.sub"
	if err := f.upstream.Update(context.Background(), &record); err != nil {
		t.Fatal(err)
	}
	if err := f.reconcile(t, true, 3); err != nil {
		t.Fatalf("reconcile after moving back: %v", err)
	}

	record, shadow := f.get(t)
	if !metav1.IsControlledBy(&record, f.oldZone) {
		t.Fatalf("record set not controlled by original zone: %+v", record.OwnerReferences)
	}
	for _, ref := range record.OwnerReferences {
		if ref.UID == f.newZone.UID {
			t.Fatalf("owner reference to intermediate zone retained: %+v", record.OwnerReferences)
		}
	}
	if !hasOwnerRef(record.OwnerReferences, f.gatewayRef) {
		t.Fatalf("owner reference from another kind dropped: %+v", record.OwnerReferences)
	}
	if shadow.Spec.DNSZoneRef.Name != f.oldZone.Name || shadow.Spec.Records[0].Name != "app.sub" {
		t.Fatalf("shadow did not follow the move back: %+v", shadow.Spec)
	}
}

func TestPowerDNSRecordSetHandler_ZoneRefMoveEnqueuesBothZones(t *testing.T) {
	f := newZoneMoveFixture(t, nil, interceptor.Funcs{})
	_, moved := f.get(t)
	old := moved.DeepCopy()
	moved.Spec.DNSZoneRef.Name = f.newZone.Name
	moved.Spec.Records[0].Name = "app"

	q := workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[PowerDNSRecordSetReconcileRequest]())
	defer q.ShutDown()
	powerDNSRecordSetHandler().Update(context.Background(), event.TypedUpdateEvent[*dnsv1alpha1.DNSRecordSet]{ObjectOld: old, ObjectNew: &moved}, q)

	got := map[PowerDNSRecordSetReconcileRequest]bool{}
	for q.Len() > 0 {
		item, _ := q.Get()
		got[item] = true
		q.Done(item)
	}
	for _, want := range []PowerDNSRecordSetReconcileRequest{
		{Request: ctrl.Request{NamespacedName: client.ObjectKey{Namespace: moved.Namespace, Name: f.oldZone.Name}}, RecordSetType: "CNAME", RecordSetName: "app.sub"},
		{Request: ctrl.Request{NamespacedName: client.ObjectKey{Namespace: moved.Namespace, Name: f.newZone.Name}}, RecordSetType: "CNAME", RecordSetName: "app"},
	} {
		if !got[want] {
			t.Errorf("missing request %+v; got %+v", want, got)
		}
	}
}
