// SPDX-License-Identifier: AGPL-3.0-only

package webhook

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/cluster"
	mccontext "sigs.k8s.io/multicluster-runtime/pkg/context"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"

	dnsv1alpha1 "go.miloapis.com/dns/api/v1alpha1"
	"go.miloapis.com/dns/internal/cmd/dns/rdata"
)

var errClusterNotEngaged = errors.New("cluster not engaged")

func validatorScheme(t *testing.T) *runtime.Scheme {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := dnsv1alpha1.AddToScheme(scheme); err != nil {
		t.Fatalf("AddToScheme: %v", err)
	}
	return scheme
}

func txtRecordSet(name string, created time.Time, owners ...string) *dnsv1alpha1.DNSRecordSet {
	return recordSet(name, "my-zone", dnsv1alpha1.RRTypeTXT, created, owners...)
}

func recordSet(
	name, zoneRef string,
	rrType dnsv1alpha1.RRType,
	created time.Time,
	owners ...string,
) *dnsv1alpha1.DNSRecordSet {
	records := make([]dnsv1alpha1.RecordEntry, 0, len(owners))
	for _, owner := range owners {
		records = append(records, dnsv1alpha1.RecordEntry{
			Name: owner,
			TXT:  &dnsv1alpha1.TXTRecordSpec{Content: "v=spf1 -all"},
		})
	}
	return &dnsv1alpha1.DNSRecordSet{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         "default",
			CreationTimestamp: metav1.NewTime(created),
		},
		Spec: dnsv1alpha1.DNSRecordSetSpec{
			DNSZoneRef: corev1.LocalObjectReference{Name: zoneRef},
			RecordType: rrType,
			Records:    records,
		},
	}
}

func TestDNSRecordSetValidator_ValidateCreate(t *testing.T) {
	t.Parallel()

	scheme := validatorScheme(t)
	zone := &dnsv1alpha1.DNSZone{
		ObjectMeta: metav1.ObjectMeta{Name: "my-zone", Namespace: "default"},
		Spec:       dnsv1alpha1.DNSZoneSpec{DomainName: "example.com"},
	}
	otherZone := &dnsv1alpha1.DNSZone{
		ObjectMeta: metav1.ObjectMeta{Name: "other-zone", Namespace: "default"},
		Spec:       dnsv1alpha1.DNSZoneSpec{DomainName: "example.net"},
	}
	base := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	incumbent := txtRecordSet("incumbent", base, "www")

	tests := []struct {
		name        string
		stored      []runtime.Object
		rs          *dnsv1alpha1.DNSRecordSet
		wantRefused bool
		wantIn      []string
	}{
		{
			name:   "uncontested name is accepted",
			stored: []runtime.Object{zone, incumbent},
			rs:     txtRecordSet("newcomer", base.Add(time.Hour), "mail"),
		},
		{
			name:        "name held by another set is refused",
			stored:      []runtime.Object{zone, incumbent},
			rs:          txtRecordSet("newcomer", base.Add(time.Hour), "www"),
			wantRefused: true,
			wantIn:      []string{"www.example.com.", "incumbent", "spec.records[0].name"},
		},
		{
			name:        "fqdn spelling of a held relative name is refused",
			stored:      []runtime.Object{zone, incumbent},
			rs:          txtRecordSet("newcomer", base.Add(time.Hour), "www.example.com."),
			wantRefused: true,
			wantIn:      []string{"www.example.com.", "incumbent"},
		},
		{
			name:        "apex spellings collide",
			stored:      []runtime.Object{zone, txtRecordSet("apex-owner", base, "@")},
			rs:          txtRecordSet("newcomer", base.Add(time.Hour), "example.com."),
			wantRefused: true,
			wantIn:      []string{"example.com.", "apex-owner"},
		},
		{
			name:        "case differences collide",
			stored:      []runtime.Object{zone, incumbent},
			rs:          txtRecordSet("newcomer", base.Add(time.Hour), "WWW"),
			wantRefused: true,
			wantIn:      []string{"www.example.com.", "incumbent"},
		},
		{
			name:   "same name under a different record type is accepted",
			stored: []runtime.Object{zone, incumbent},
			rs:     recordSet("newcomer", "my-zone", dnsv1alpha1.RRTypeA, base.Add(time.Hour), "www"),
		},
		{
			name:        "CNAME at a name another type holds is refused",
			stored:      []runtime.Object{zone, incumbent},
			rs:          recordSet("newcomer", "my-zone", dnsv1alpha1.RRTypeCNAME, base.Add(time.Hour), "www"),
			wantRefused: true,
			wantIn:      []string{"www.example.com.", "incumbent", "record type TXT", "CNAME cannot share"},
		},
		{
			name: "any type at a name a CNAME holds is refused",
			stored: []runtime.Object{
				zone,
				recordSet("cname-owner", "my-zone", dnsv1alpha1.RRTypeCNAME, base, "www"),
			},
			rs:          txtRecordSet("newcomer", base.Add(time.Hour), "www"),
			wantRefused: true,
			wantIn:      []string{"www.example.com.", "cname-owner", "record type CNAME"},
		},
		{
			name: "ALIAS at a name a CNAME holds is refused",
			stored: []runtime.Object{
				zone,
				recordSet("cname-owner", "my-zone", dnsv1alpha1.RRTypeCNAME, base, "www"),
			},
			rs:          recordSet("newcomer", "my-zone", dnsv1alpha1.RRTypeALIAS, base.Add(time.Hour), "www"),
			wantRefused: true,
			wantIn:      []string{"cname-owner"},
		},
		{
			name: "ALIAS beside a non-CNAME type is accepted",
			stored: []runtime.Object{
				zone,
				recordSet("a-owner", "my-zone", dnsv1alpha1.RRTypeA, base, "@"),
			},
			rs: recordSet("newcomer", "my-zone", dnsv1alpha1.RRTypeALIAS, base.Add(time.Hour), "@"),
		},
		{
			name: "CNAME at an unclaimed name beside other types is accepted",
			stored: []runtime.Object{
				zone,
				incumbent,
			},
			rs: recordSet("newcomer", "my-zone", dnsv1alpha1.RRTypeCNAME, base.Add(time.Hour), "shop"),
		},
		{
			name:   "same name in a different zone is accepted",
			stored: []runtime.Object{zone, otherZone, incumbent},
			rs:     recordSet("newcomer", "other-zone", dnsv1alpha1.RRTypeTXT, base.Add(time.Hour), "www"),
		},
		{
			name:        "only the contested name of several is named",
			stored:      []runtime.Object{zone, incumbent},
			rs:          txtRecordSet("newcomer", base.Add(time.Hour), "mail", "www", "ftp"),
			wantRefused: true,
			wantIn:      []string{"spec.records[1].name", "www.example.com.", "incumbent"},
		},
		{
			name: "oldest claimant is named as the holder",
			stored: []runtime.Object{
				zone,
				txtRecordSet("younger", base.Add(2*time.Hour), "www"),
				incumbent,
			},
			rs:          txtRecordSet("newcomer", base.Add(3*time.Hour), "www"),
			wantRefused: true,
			wantIn:      []string{"incumbent"},
		},
		{
			name:   "a deleting claimant does not hold the name",
			stored: []runtime.Object{zone, deleting(txtRecordSet("incumbent", base, "www"))},
			rs:     txtRecordSet("newcomer", base.Add(time.Hour), "www"),
		},
		{
			name:   "missing zone is not refused",
			stored: []runtime.Object{incumbent},
			rs:     txtRecordSet("newcomer", base.Add(time.Hour), "www"),
		},
		{
			name:        "creation older than the holder is still refused",
			stored:      []runtime.Object{zone, incumbent},
			rs:          txtRecordSet("newcomer", base.Add(-time.Hour), "www"),
			wantRefused: true,
			wantIn:      []string{"incumbent"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			v := &DNSRecordSetValidator{
				Client: fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(tc.stored...).Build(),
			}
			_, err := v.ValidateCreate(context.Background(), tc.rs)
			assertRefusal(t, err, tc.wantRefused, tc.wantIn)
		})
	}
}

func TestDNSRecordSetValidator_WildcardAlias(t *testing.T) {
	t.Parallel()

	scheme := validatorScheme(t)
	zone := &dnsv1alpha1.DNSZone{
		ObjectMeta: metav1.ObjectMeta{Name: "my-zone", Namespace: "default"},
		Spec:       dnsv1alpha1.DNSZoneSpec{DomainName: "example.com"},
	}
	base := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	rs := func(rrType dnsv1alpha1.RRType, owners ...string) *dnsv1alpha1.DNSRecordSet {
		return recordSet("set", "my-zone", rrType, base, owners...)
	}
	const hint = "use a CNAME for"

	tests := []struct {
		name        string
		oldRS       *dnsv1alpha1.DNSRecordSet
		newRS       *dnsv1alpha1.DNSRecordSet
		wantRefused bool
		wantIn      []string
	}{
		{name: "ALIAS at bare wildcard is refused on create", newRS: rs(dnsv1alpha1.RRTypeALIAS, "*"), wantRefused: true, wantIn: []string{hint, `"*"`, "spec.records[0].name"}},
		{name: "ALIAS at nested wildcard is refused on create", newRS: rs(dnsv1alpha1.RRTypeALIAS, "*.app"), wantRefused: true, wantIn: []string{hint, `"*.app"`}},
		{name: "ALIAS at fqdn wildcard is refused on create", newRS: rs(dnsv1alpha1.RRTypeALIAS, "*.example.com."), wantRefused: true, wantIn: []string{hint}},
		{name: "wildcard among valid names is refused with its index", newRS: rs(dnsv1alpha1.RRTypeALIAS, "www", "*.app"), wantRefused: true, wantIn: []string{"spec.records[1].name"}},
		{name: "CNAME at wildcard is accepted", newRS: rs(dnsv1alpha1.RRTypeCNAME, "*.app")},
		{name: "A at wildcard is accepted", newRS: rs(dnsv1alpha1.RRTypeA, "*")},
		{name: "AAAA at wildcard is accepted", newRS: rs(dnsv1alpha1.RRTypeAAAA, "*.app")},
		{name: "ALIAS at apex is accepted", newRS: rs(dnsv1alpha1.RRTypeALIAS, "@")},
		{name: "ALIAS at exact name is accepted", newRS: rs(dnsv1alpha1.RRTypeALIAS, "www")},
		{name: "ALIAS with a star inside a label is accepted", newRS: rs(dnsv1alpha1.RRTypeALIAS, "a*b")},
		{name: "adding a wildcard ALIAS on update is refused", oldRS: rs(dnsv1alpha1.RRTypeALIAS, "www"), newRS: rs(dnsv1alpha1.RRTypeALIAS, "www", "*"), wantRefused: true, wantIn: []string{hint, "spec.records[1].name"}},
		{name: "changing type to ALIAS at a wildcard is refused", oldRS: rs(dnsv1alpha1.RRTypeCNAME, "*.app"), newRS: rs(dnsv1alpha1.RRTypeALIAS, "*.app"), wantRefused: true, wantIn: []string{hint}},
		{name: "a stored wildcard ALIAS stays editable", oldRS: rs(dnsv1alpha1.RRTypeALIAS, "*.app"), newRS: rs(dnsv1alpha1.RRTypeALIAS, "*.app", "www")},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			v := &DNSRecordSetValidator{
				Client: fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(zone).Build(),
			}
			var err error
			if tc.oldRS == nil {
				_, err = v.ValidateCreate(context.Background(), tc.newRS)
			} else {
				_, err = v.ValidateUpdate(context.Background(), tc.oldRS, tc.newRS)
			}
			assertRefusal(t, err, tc.wantRefused, tc.wantIn)
		})
	}
}

func TestDNSRecordSetValidator_ValidateUpdate(t *testing.T) {
	t.Parallel()

	scheme := validatorScheme(t)
	zone := &dnsv1alpha1.DNSZone{
		ObjectMeta: metav1.ObjectMeta{Name: "my-zone", Namespace: "default"},
		Spec:       dnsv1alpha1.DNSZoneSpec{DomainName: "example.com"},
	}
	base := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	incumbent := txtRecordSet("incumbent", base, "www")

	tests := []struct {
		name        string
		stored      []runtime.Object
		oldRS       *dnsv1alpha1.DNSRecordSet
		newRS       *dnsv1alpha1.DNSRecordSet
		wantRefused bool
		wantIn      []string
	}{
		{
			name:        "adding a held name is refused",
			stored:      []runtime.Object{zone, incumbent},
			oldRS:       txtRecordSet("newcomer", base.Add(time.Hour), "mail"),
			newRS:       txtRecordSet("newcomer", base.Add(time.Hour), "mail", "www"),
			wantRefused: true,
			wantIn:      []string{"spec.records[1].name", "www.example.com.", "incumbent"},
		},
		{
			name:   "a set that already holds the contested name stays editable",
			stored: []runtime.Object{zone, incumbent},
			oldRS:  txtRecordSet("conflicted", base.Add(time.Hour), "www"),
			newRS:  withContent(txtRecordSet("conflicted", base.Add(time.Hour), "www"), "v=spf1 include:a -all"),
		},
		{
			name:   "a conflicted set can drop other records",
			stored: []runtime.Object{zone, incumbent},
			oldRS:  txtRecordSet("conflicted", base.Add(time.Hour), "www", "mail"),
			newRS:  txtRecordSet("conflicted", base.Add(time.Hour), "www"),
		},
		{
			name:   "a conflicted set can drop the contested record",
			stored: []runtime.Object{zone, incumbent},
			oldRS:  txtRecordSet("conflicted", base.Add(time.Hour), "www", "mail"),
			newRS:  txtRecordSet("conflicted", base.Add(time.Hour), "mail"),
		},
		{
			name:   "respelling a name the set already holds is accepted",
			stored: []runtime.Object{zone, incumbent},
			oldRS:  txtRecordSet("conflicted", base.Add(time.Hour), "www"),
			newRS:  txtRecordSet("conflicted", base.Add(time.Hour), "www.example.com."),
		},
		{
			name:   "unchanged spec is accepted",
			stored: []runtime.Object{zone, incumbent},
			oldRS:  txtRecordSet("incumbent", base, "www"),
			newRS:  txtRecordSet("incumbent", base, "www"),
		},
		{
			name:        "changing record type onto a held name is refused",
			stored:      []runtime.Object{zone, recordSet("a-owner", "my-zone", dnsv1alpha1.RRTypeA, base, "www")},
			oldRS:       txtRecordSet("mover", base.Add(time.Hour), "www"),
			newRS:       recordSet("mover", "my-zone", dnsv1alpha1.RRTypeA, base.Add(time.Hour), "www"),
			wantRefused: true,
			wantIn:      []string{"a-owner", "www.example.com."},
		},
		{
			name:        "changing record type to CNAME onto a name another type holds is refused",
			stored:      []runtime.Object{zone, recordSet("a-owner", "my-zone", dnsv1alpha1.RRTypeA, base, "www")},
			oldRS:       txtRecordSet("mover", base.Add(time.Hour), "mail"),
			newRS:       recordSet("mover", "my-zone", dnsv1alpha1.RRTypeCNAME, base.Add(time.Hour), "www"),
			wantRefused: true,
			wantIn:      []string{"a-owner", "record type A"},
		},
		{
			name: "a CNAME set already beside another type stays editable",
			stored: []runtime.Object{
				zone,
				incumbent,
			},
			oldRS: recordSet("conflicted", "my-zone", dnsv1alpha1.RRTypeCNAME, base.Add(time.Hour), "www"),
			newRS: recordSet("conflicted", "my-zone", dnsv1alpha1.RRTypeCNAME, base.Add(time.Hour), "www", "shop"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			v := &DNSRecordSetValidator{
				Client: fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(tc.stored...).Build(),
			}
			_, err := v.ValidateUpdate(context.Background(), tc.oldRS, tc.newRS)
			assertRefusal(t, err, tc.wantRefused, tc.wantIn)
		})
	}
}

func TestDNSRecordSetValidator_ValidateDelete(t *testing.T) {
	t.Parallel()

	scheme := validatorScheme(t)
	zone := &dnsv1alpha1.DNSZone{
		ObjectMeta: metav1.ObjectMeta{Name: "my-zone", Namespace: "default"},
		Spec:       dnsv1alpha1.DNSZoneSpec{DomainName: "example.com"},
	}
	base := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)

	v := &DNSRecordSetValidator{
		Client: fake.NewClientBuilder().WithScheme(scheme).
			WithRuntimeObjects(zone, txtRecordSet("incumbent", base, "www")).Build(),
	}
	if _, err := v.ValidateDelete(context.Background(), txtRecordSet("conflicted", base.Add(time.Hour), "www")); err != nil {
		t.Fatalf("ValidateDelete refused a conflicted set: %v", err)
	}
}

func TestDNSRecordSetValidator_projectClusterClient(t *testing.T) {
	t.Parallel()

	scheme := validatorScheme(t)
	base := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	projectClient := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(
		&dnsv1alpha1.DNSZone{
			ObjectMeta: metav1.ObjectMeta{Name: "my-zone", Namespace: "default"},
			Spec:       dnsv1alpha1.DNSZoneSpec{DomainName: "project.example.com"},
		},
		txtRecordSet("incumbent", base, "www"),
	).Build()
	localClient := fake.NewClientBuilder().WithScheme(scheme).Build()

	newcomer := txtRecordSet("newcomer", base.Add(time.Hour), "www")

	t.Run("conflict in the project control plane is refused", func(t *testing.T) {
		t.Parallel()
		v := &DNSRecordSetValidator{
			Manager: &fakeMCManager{
				clusters: map[multicluster.ClusterName]cluster.Cluster{
					"/proj-1": &fakeCluster{client: projectClient},
				},
			},
			Client: localClient,
		}
		ctx := mccontext.WithCluster(context.Background(), "proj-1")
		_, err := v.ValidateCreate(ctx, newcomer.DeepCopy())
		assertRefusal(t, err, true, []string{"www.project.example.com.", "incumbent"})
	})

	t.Run("unreachable cluster does not refuse the write", func(t *testing.T) {
		t.Parallel()
		v := &DNSRecordSetValidator{
			Manager: &fakeMCManager{err: errClusterNotEngaged},
			Client:  localClient,
		}
		ctx := mccontext.WithCluster(context.Background(), "proj-1")
		if _, err := v.ValidateCreate(ctx, newcomer.DeepCopy()); err != nil {
			t.Fatalf("ValidateCreate: %v", err)
		}
	})
}

func assertRefusal(t *testing.T, err error, wantRefused bool, wantIn []string) {
	t.Helper()
	if !wantRefused {
		if err != nil {
			t.Fatalf("write refused unexpectedly: %v", err)
		}
		return
	}
	if err == nil {
		t.Fatal("write accepted, want refusal")
	}
	for _, want := range wantIn {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("refusal %q does not mention %q", err.Error(), want)
		}
	}
}

func deleting(rs *dnsv1alpha1.DNSRecordSet) *dnsv1alpha1.DNSRecordSet {
	now := metav1.Now()
	rs.DeletionTimestamp = &now
	rs.Finalizers = []string{"dns.networking.miloapis.com/test"}
	return rs
}

func withContent(rs *dnsv1alpha1.DNSRecordSet, content string) *dnsv1alpha1.DNSRecordSet {
	for i := range rs.Spec.Records {
		rs.Spec.Records[i].TXT = &dnsv1alpha1.TXTRecordSpec{Content: content}
	}
	return rs
}

func withTTL(rs *dnsv1alpha1.DNSRecordSet, ttl int64) *dnsv1alpha1.DNSRecordSet {
	for i := range rs.Spec.Records {
		rs.Spec.Records[i].TTL = &ttl
	}
	return rs
}

func TestDNSRecordSetValidator_RecordBounds(t *testing.T) {
	t.Parallel()

	scheme := validatorScheme(t)
	zone := &dnsv1alpha1.DNSZone{
		ObjectMeta: metav1.ObjectMeta{Name: "my-zone", Namespace: "default"},
		Spec:       dnsv1alpha1.DNSZoneSpec{DomainName: "example.com"},
	}
	base := time.Date(2026, 8, 1, 0, 0, 0, 0, time.UTC)
	set := func(owners ...string) *dnsv1alpha1.DNSRecordSet {
		return txtRecordSet("records", base, owners...)
	}
	legacy := withTTL(set("www"), 172800)
	legacy.Spec.Records = append(legacy.Spec.Records, dnsv1alpha1.RecordEntry{
		Name: "mail",
		TXT:  &dnsv1alpha1.TXTRecordSpec{Content: "v=spf1 -all"},
	})
	legacyEdited := legacy.DeepCopy()
	legacyEdited.Spec.Records[1].TXT.Content = "v=spf1 include:a -all"

	tests := []struct {
		name        string
		oldRS       *dnsv1alpha1.DNSRecordSet
		newRS       *dnsv1alpha1.DNSRecordSet
		wantRefused bool
		wantIn      []string
	}{
		{name: "omitted TTL is accepted", newRS: set("www")},
		{name: "minimum TTL is accepted", newRS: withTTL(set("www"), 60)},
		{name: "maximum TTL is accepted", newRS: withTTL(set("www"), 86400)},
		{
			name:        "TTL below the minimum is refused",
			newRS:       withTTL(set("www"), 59),
			wantRefused: true,
			wantIn:      []string{"spec.records[0].ttl", "between 60 and 86400"},
		},
		{
			name:        "zero TTL is refused",
			newRS:       withTTL(set("www"), 0),
			wantRefused: true,
			wantIn:      []string{"spec.records[0].ttl"},
		},
		{
			name:        "TTL above the maximum is refused",
			newRS:       withTTL(set("www"), 86401),
			wantRefused: true,
			wantIn:      []string{"spec.records[0].ttl"},
		},
		{
			name:  "a stored out of range TTL survives an unrelated edit",
			oldRS: legacy,
			newRS: legacyEdited,
		},
		{
			name:        "a stored out of range TTL cannot move to another out of range value",
			oldRS:       legacy,
			newRS:       withTTL(legacy.DeepCopy(), 172801),
			wantRefused: true,
			wantIn:      []string{"spec.records[0].ttl", "spec.records[1].ttl"},
		},
		{
			name:        "a stored out of range TTL does not carry to a new owner name",
			oldRS:       withTTL(set("www"), 172800),
			newRS:       withTTL(set("www", "shop"), 172800),
			wantRefused: true,
			wantIn:      []string{"spec.records[1].ttl"},
		},
		{
			name:        "a stored out of range TTL does not carry across record types",
			oldRS:       withTTL(set("www"), 30),
			newRS:       withTTL(recordSet("records", "my-zone", dnsv1alpha1.RRTypeA, base, "www"), 30),
			wantRefused: true,
			wantIn:      []string{"spec.records[0].ttl"},
		},
		{
			name:  "TXT data at the limit is accepted",
			newRS: withContent(set("www"), strings.Repeat("a", 2048)),
		},
		{
			name:        "TXT data over the limit is refused",
			newRS:       withContent(set("www"), strings.Repeat("a", 2049)),
			wantRefused: true,
			wantIn:      []string{"spec.records[0].txt.content", "2048 characters"},
		},
		{
			name:  "TXT data split into 255 byte strings is measured as one value",
			newRS: withContent(set("www"), rdata.TXTContentForAPI(strings.Repeat("a;b\"c", 409)+"abc")),
		},
		{
			name:        "split TXT data over the limit is refused",
			newRS:       withContent(set("www"), rdata.TXTContentForAPI(strings.Repeat("a", 2049))),
			wantRefused: true,
			wantIn:      []string{"spec.records[0].txt.content"},
		},
		{
			name:  "TXT data is counted in characters",
			newRS: withContent(set("www"), strings.Repeat("é", 2048)),
		},
		{
			name:  "stored TXT data over the limit survives an unchanged write",
			oldRS: withContent(set("www"), strings.Repeat("a", 3000)),
			newRS: withTTL(withContent(set("www"), strings.Repeat("a", 3000)), 300),
		},
		{
			name:        "stored TXT data over the limit cannot be replaced by other long data",
			oldRS:       withContent(set("www"), strings.Repeat("a", 3000)),
			newRS:       withContent(set("www"), strings.Repeat("b", 3000)),
			wantRefused: true,
			wantIn:      []string{"spec.records[0].txt.content"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			v := &DNSRecordSetValidator{
				Client: fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(zone).Build(),
			}
			var err error
			if tc.oldRS == nil {
				_, err = v.ValidateCreate(context.Background(), tc.newRS)
			} else {
				_, err = v.ValidateUpdate(context.Background(), tc.oldRS, tc.newRS)
			}
			assertRefusal(t, err, tc.wantRefused, tc.wantIn)
		})
	}
}

func soaRecordSet() *dnsv1alpha1.DNSRecordSet {
	rs := recordSet("my-zone-soa", "my-zone", dnsv1alpha1.RRTypeSOA, time.Time{})
	rs.Spec.Records = []dnsv1alpha1.RecordEntry{{
		Name: "@",
		SOA: &dnsv1alpha1.SOARecordSpec{
			MName:   "ns1.example.net.",
			RName:   "hostmaster.example.com.",
			Refresh: 10800,
			Retry:   3600,
			Expire:  604800,
			TTL:     3600,
		},
	}}
	return rs
}

func nsRecordSet(entries ...[2]string) *dnsv1alpha1.DNSRecordSet {
	rs := recordSet("my-zone-ns", "my-zone", dnsv1alpha1.RRTypeNS, time.Time{})
	rs.Spec.Records = nil
	for _, e := range entries {
		rs.Spec.Records = append(rs.Spec.Records, dnsv1alpha1.RecordEntry{
			Name: e[0],
			NS:   &dnsv1alpha1.NSRecordSpec{Content: e[1]},
		})
	}
	return rs
}

func TestDNSRecordSetValidator_PlatformRecordEdits(t *testing.T) {
	t.Parallel()

	scheme := validatorScheme(t)
	zone := &dnsv1alpha1.DNSZone{
		ObjectMeta: metav1.ObjectMeta{Name: "my-zone", Namespace: "default"},
		Spec:       dnsv1alpha1.DNSZoneSpec{DomainName: "example.com"},
	}
	ns1 := [2]string{"@", "ns1.example.net."}
	ns2 := [2]string{"@", "ns2.example.net."}
	delegation := [2]string{"sub", "ns1.other.example."}

	soaEdited := soaRecordSet()
	soaEdited.Spec.Records[0].SOA.RName = "someone.example.com."
	soaRelabelled := soaRecordSet()
	soaRelabelled.Labels = map[string]string{"team": "dns"}
	soaFinalized := soaRecordSet()
	soaFinalized.Finalizers = []string{"dns.networking.miloapis.com/finalize-dnsrecordset"}
	nsMoved := nsRecordSet(ns1, ns2)
	nsMoved.Spec.DNSZoneRef.Name = "other-zone"
	nsRetyped := nsRecordSet(ns1, ns2)
	nsRetyped.Spec.RecordType = dnsv1alpha1.RRTypeTXT

	tests := []struct {
		name        string
		oldRS       *dnsv1alpha1.DNSRecordSet
		newRS       *dnsv1alpha1.DNSRecordSet
		getErr      error
		wantRefused bool
		wantIn      []string
	}{
		{
			name:        "an unreadable zone refuses the edit for a retry",
			oldRS:       soaRecordSet(),
			newRS:       soaEdited,
			getErr:      errors.New("etcd unavailable"),
			wantRefused: true,
			wantIn:      []string{"etcd unavailable"},
		},
		{
			name:   "an unchanged platform set never looks the zone up",
			oldRS:  soaRecordSet(),
			newRS:  soaRelabelled,
			getErr: errors.New("etcd unavailable"),
		},
		{
			name:        "editing the SOA is refused",
			oldRS:       soaRecordSet(),
			newRS:       soaEdited,
			wantRefused: true,
			wantIn:      []string{"SOA record of example.com", "managed by the platform"},
		},
		{name: "labelling the SOA is accepted", oldRS: soaRecordSet(), newRS: soaRelabelled},
		{name: "a finalizer on the SOA is accepted", oldRS: soaRecordSet(), newRS: soaFinalized},
		{
			name:        "changing an apex nameserver is refused",
			oldRS:       nsRecordSet(ns1, ns2),
			newRS:       nsRecordSet(ns1, [2]string{"@", "ns.elsewhere.example."}),
			wantRefused: true,
			wantIn:      []string{"apex NS records of example.com", "delegations"},
		},
		{
			name:        "removing an apex nameserver is refused",
			oldRS:       nsRecordSet(ns1, ns2),
			newRS:       nsRecordSet(ns1),
			wantRefused: true,
		},
		{
			name:        "respelling the apex as the zone name is refused",
			oldRS:       nsRecordSet(ns1, ns2),
			newRS:       nsRecordSet([2]string{"example.com.", ns1[1]}, ns2),
			wantRefused: true,
		},
		{
			name:        "an apex stored as the zone name is still protected",
			oldRS:       nsRecordSet([2]string{"example.com.", ns1[1]}, ns2),
			newRS:       nsRecordSet(ns2),
			wantRefused: true,
		},
		{
			name:        "retyping the NS set is refused",
			oldRS:       nsRecordSet(ns1, ns2),
			newRS:       nsRetyped,
			wantRefused: true,
		},
		{
			name:        "moving the NS set to another zone is refused",
			oldRS:       nsRecordSet(ns1, ns2),
			newRS:       nsMoved,
			wantRefused: true,
		},
		{name: "adding a delegation beside the apex is accepted", oldRS: nsRecordSet(ns1, ns2), newRS: nsRecordSet(ns1, ns2, delegation)},
		{name: "removing a delegation beside the apex is accepted", oldRS: nsRecordSet(ns1, delegation, ns2), newRS: nsRecordSet(ns1, ns2)},
		{name: "reordering the apex nameservers is accepted", oldRS: nsRecordSet(ns1, ns2), newRS: nsRecordSet(ns2, ns1)},
		{name: "a delegation-only NS set stays editable", oldRS: nsRecordSet(delegation), newRS: nsRecordSet([2]string{"sub", "ns2.other.example."})},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			builder := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(zone)
			if tc.getErr != nil {
				builder = builder.WithInterceptorFuncs(interceptor.Funcs{
					Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
						return tc.getErr
					},
				})
			}
			v := &DNSRecordSetValidator{Client: builder.Build()}
			_, err := v.ValidateUpdate(context.Background(), tc.oldRS, tc.newRS)
			assertRefusal(t, err, tc.wantRefused, tc.wantIn)
		})
	}
}

func TestDNSRecordSetValidator_PlatformRecordDeletes(t *testing.T) {
	t.Parallel()

	scheme := validatorScheme(t)
	live := &dnsv1alpha1.DNSZone{
		ObjectMeta: metav1.ObjectMeta{Name: "my-zone", Namespace: "default"},
		Spec:       dnsv1alpha1.DNSZoneSpec{DomainName: "example.com"},
	}
	dying := live.DeepCopy()
	now := metav1.Now()
	dying.DeletionTimestamp = &now
	dying.Finalizers = []string{"dns.networking.miloapis.com/finalize-dnszone"}
	apex := [2]string{"@", "ns1.example.net."}

	tests := []struct {
		name        string
		stored      []runtime.Object
		getErr      error
		rs          *dnsv1alpha1.DNSRecordSet
		wantRefused bool
		wantIn      []string
	}{
		{
			name:        "deleting the SOA of a live zone is refused",
			stored:      []runtime.Object{live},
			rs:          soaRecordSet(),
			wantRefused: true,
			wantIn:      []string{"SOA record of example.com", `DNSZone "my-zone"`},
		},
		{
			name:        "deleting the apex NS of a live zone is refused",
			stored:      []runtime.Object{live},
			rs:          nsRecordSet(apex, [2]string{"sub", "ns1.other.example."}),
			wantRefused: true,
			wantIn:      []string{"apex NS records of example.com"},
		},
		{name: "the SOA goes with a deleting zone", stored: []runtime.Object{dying}, rs: soaRecordSet()},
		{name: "the apex NS goes with a deleting zone", stored: []runtime.Object{dying}, rs: nsRecordSet(apex)},
		{name: "records of a deleted zone are collected", rs: soaRecordSet()},
		{
			name:   "a delegation-only NS set can be deleted",
			stored: []runtime.Object{live},
			rs:     nsRecordSet([2]string{"sub", "ns1.other.example."}),
		},
		{
			name:        "an unreadable zone refuses the delete for a retry",
			stored:      []runtime.Object{live},
			getErr:      errors.New("etcd unavailable"),
			rs:          soaRecordSet(),
			wantRefused: true,
			wantIn:      []string{"etcd unavailable"},
		},
		{
			name:   "other record types never look the zone up",
			getErr: errors.New("etcd unavailable"),
			rs:     txtRecordSet("records", time.Time{}, "www"),
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			builder := fake.NewClientBuilder().WithScheme(scheme).WithRuntimeObjects(tc.stored...)
			if tc.getErr != nil {
				builder = builder.WithInterceptorFuncs(interceptor.Funcs{
					Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
						return tc.getErr
					},
				})
			}
			v := &DNSRecordSetValidator{Client: builder.Build()}
			_, err := v.ValidateDelete(context.Background(), tc.rs)
			assertRefusal(t, err, tc.wantRefused, tc.wantIn)
		})
	}
}
