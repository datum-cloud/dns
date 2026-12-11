// SPDX-License-Identifier: AGPL-3.0-only

package webhook

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/validation/field"
	"sigs.k8s.io/controller-runtime/pkg/client"
	logf "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
	mcmanager "sigs.k8s.io/multicluster-runtime/pkg/manager"

	dnsv1alpha1 "go.miloapis.com/dns/api/v1alpha1"
	"go.miloapis.com/dns/internal/cmd/dns/rdata"
	"go.miloapis.com/dns/internal/dns/ownername"
)

// +kubebuilder:webhook:path=/validate-dns-networking-miloapis-com-v1alpha1-dnsrecordset,mutating=false,failurePolicy=ignore,sideEffects=None,groups=dns.networking.miloapis.com,resources=dnsrecordsets,verbs=create;update;delete,versions=v1alpha1,name=vdnsrecordset.kb.io,admissionReviewVersions=v1

const (
	minRecordTTL            int64 = 60
	maxRecordTTL            int64 = 86400
	maxTXTContentCharacters       = 2048
)

type DNSRecordSetValidator struct {
	Manager mcmanager.Manager
	Client  client.Client
}

var _ admission.Validator[*dnsv1alpha1.DNSRecordSet] = &DNSRecordSetValidator{}

func (v *DNSRecordSetValidator) ValidateCreate(ctx context.Context, rs *dnsv1alpha1.DNSRecordSet) (admission.Warnings, error) {
	if err := refuseWildcardAlias(nil, rs); err != nil {
		return nil, err
	}
	if err := refuseOutOfBoundsValues(nil, rs); err != nil {
		return nil, err
	}
	return nil, v.refuseClaimedOwnerNames(ctx, nil, rs)
}

func (v *DNSRecordSetValidator) ValidateUpdate(ctx context.Context, oldRS, newRS *dnsv1alpha1.DNSRecordSet) (admission.Warnings, error) {
	if err := refuseWildcardAlias(oldRS, newRS); err != nil {
		return nil, err
	}
	if err := refuseOutOfBoundsValues(oldRS, newRS); err != nil {
		return nil, err
	}
	if err := v.refusePlatformRecordEdit(ctx, oldRS, newRS); err != nil {
		return nil, err
	}
	return nil, v.refuseClaimedOwnerNames(ctx, oldRS, newRS)
}

func (v *DNSRecordSetValidator) ValidateDelete(ctx context.Context, rs *dnsv1alpha1.DNSRecordSet) (admission.Warnings, error) {
	return nil, v.refusePlatformRecordDelete(ctx, rs)
}

type storedTTL struct {
	ownerName string
	ttl       int64
}

type storedTXT struct {
	ownerName string
	content   string
}

func refuseOutOfBoundsValues(oldRS, rs *dnsv1alpha1.DNSRecordSet) error {
	ttls := map[storedTTL]struct{}{}
	txts := map[storedTXT]struct{}{}
	if oldRS != nil && oldRS.Spec.RecordType == rs.Spec.RecordType {
		for _, rec := range oldRS.Spec.Records {
			if rec.TTL != nil {
				ttls[storedTTL{rec.Name, *rec.TTL}] = struct{}{}
			}
			if rec.TXT != nil {
				txts[storedTXT{rec.Name, rec.TXT.Content}] = struct{}{}
			}
		}
	}

	var errs field.ErrorList
	for i, rec := range rs.Spec.Records {
		path := field.NewPath("spec", "records").Index(i)
		if rec.TTL != nil && (*rec.TTL < minRecordTTL || *rec.TTL > maxRecordTTL) {
			if _, ok := ttls[storedTTL{rec.Name, *rec.TTL}]; !ok {
				errs = append(errs, field.Invalid(path.Child("ttl"), *rec.TTL,
					fmt.Sprintf("TTL must be between %d and %d seconds; omit it to use the default", minRecordTTL, maxRecordTTL)))
			}
		}
		if rs.Spec.RecordType == dnsv1alpha1.RRTypeTXT && rec.TXT != nil &&
			utf8.RuneCountInString(rdata.TXTContentFromAPI(rec.TXT.Content)) > maxTXTContentCharacters {
			if _, ok := txts[storedTXT{rec.Name, rec.TXT.Content}]; !ok {
				errs = append(errs, field.TooLongCharacters(path.Child("txt", "content"), rec.TXT.Content, maxTXTContentCharacters))
			}
		}
	}
	if len(errs) == 0 {
		return nil
	}
	return apierrors.NewInvalid(
		dnsv1alpha1.GroupVersion.WithKind("DNSRecordSet").GroupKind(), rs.Name, errs)
}

func isPlatformRecordType(t dnsv1alpha1.RRType) bool {
	return t == dnsv1alpha1.RRTypeSOA || t == dnsv1alpha1.RRTypeNS
}

func platformRecords(rs *dnsv1alpha1.DNSRecordSet, zoneDomainName string) []dnsv1alpha1.RecordEntry {
	switch rs.Spec.RecordType {
	case dnsv1alpha1.RRTypeSOA:
		return rs.Spec.Records
	case dnsv1alpha1.RRTypeNS:
		apex := ownername.Qualify("@", zoneDomainName)
		var out []dnsv1alpha1.RecordEntry
		for _, rec := range rs.Spec.Records {
			if ownername.Qualify(rec.Name, zoneDomainName) == apex {
				out = append(out, rec)
			}
		}
		return out
	default:
		return nil
	}
}

func sameRecords(a, b []dnsv1alpha1.RecordEntry) bool {
	if len(a) != len(b) {
		return false
	}
	remaining := make(map[string]int, len(a))
	for _, rec := range a {
		remaining[recordKey(rec)]++
	}
	for _, rec := range b {
		k := recordKey(rec)
		if remaining[k] == 0 {
			return false
		}
		remaining[k]--
	}
	return true
}

func recordKey(rec dnsv1alpha1.RecordEntry) string {
	b, _ := json.Marshal(rec)
	return string(b)
}

func platformRecordsManaged(t dnsv1alpha1.RRType, zone string) string {
	if t == dnsv1alpha1.RRTypeSOA {
		return fmt.Sprintf("the SOA record of %s is managed by the platform", zone)
	}
	return fmt.Sprintf("the apex NS records of %s are managed by the platform", zone)
}

func (v *DNSRecordSetValidator) referencedZone(ctx context.Context, rs *dnsv1alpha1.DNSRecordSet) (*dnsv1alpha1.DNSZone, error) {
	cl := clusterClient(ctx, v.Manager, v.Client)
	var zone dnsv1alpha1.DNSZone
	key := types.NamespacedName{Namespace: rs.Namespace, Name: rs.Spec.DNSZoneRef.Name}
	if err := cl.Get(ctx, key, &zone); err != nil {
		return nil, err
	}
	return &zone, nil
}

func (v *DNSRecordSetValidator) refusePlatformRecordEdit(ctx context.Context, oldRS, rs *dnsv1alpha1.DNSRecordSet) error {
	if !isPlatformRecordType(oldRS.Spec.RecordType) && !isPlatformRecordType(rs.Spec.RecordType) {
		return nil
	}
	if equality.Semantic.DeepEqual(oldRS.Spec, rs.Spec) {
		return nil
	}

	zone, err := v.referencedZone(ctx, oldRS)
	if apierrors.IsNotFound(err) {
		return nil
	}
	domainName, zoneLabel := "", oldRS.Spec.DNSZoneRef.Name
	if err != nil {
		logf.FromContext(ctx).V(1).Info("checking platform records without the zone domain; DNSZone lookup failed",
			"zone", oldRS.Spec.DNSZoneRef.Name, "error", err)
	} else {
		domainName, zoneLabel = zone.Spec.DomainName, zone.Spec.DomainName
	}

	stored := platformRecords(oldRS, domainName)
	if len(stored) == 0 {
		return nil
	}
	if oldRS.Spec.DNSZoneRef == rs.Spec.DNSZoneRef && sameRecords(stored, platformRecords(rs, domainName)) {
		return nil
	}

	detail := platformRecordsManaged(oldRS.Spec.RecordType, zoneLabel) + " and cannot be changed"
	if oldRS.Spec.RecordType == dnsv1alpha1.RRTypeNS {
		detail += "; subdomain delegations in this record set can still be edited"
	}
	return apierrors.NewInvalid(
		dnsv1alpha1.GroupVersion.WithKind("DNSRecordSet").GroupKind(), rs.Name,
		field.ErrorList{field.Forbidden(field.NewPath("spec"), detail)})
}

func (v *DNSRecordSetValidator) refusePlatformRecordDelete(ctx context.Context, rs *dnsv1alpha1.DNSRecordSet) error {
	if !isPlatformRecordType(rs.Spec.RecordType) {
		return nil
	}

	zone, err := v.referencedZone(ctx, rs)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return apierrors.NewServiceUnavailable(fmt.Sprintf(
			"cannot confirm whether DNSZone %q is being deleted: %v", rs.Spec.DNSZoneRef.Name, err))
	}
	if !zone.DeletionTimestamp.IsZero() || len(platformRecords(rs, zone.Spec.DomainName)) == 0 {
		return nil
	}

	return apierrors.NewForbidden(
		dnsv1alpha1.GroupVersion.WithResource("dnsrecordsets").GroupResource(), rs.Name,
		fmt.Errorf("%s; delete DNSZone %q to remove the zone and its records",
			platformRecordsManaged(rs.Spec.RecordType, zone.Spec.DomainName), zone.Name))
}

func refuseWildcardAlias(oldRS, rs *dnsv1alpha1.DNSRecordSet) error {
	if rs.Spec.RecordType != dnsv1alpha1.RRTypeALIAS {
		return nil
	}

	stored := map[string]struct{}{}
	if oldRS != nil && oldRS.Spec.RecordType == dnsv1alpha1.RRTypeALIAS {
		for _, rec := range oldRS.Spec.Records {
			stored[rec.Name] = struct{}{}
		}
	}

	var errs field.ErrorList
	for i, rec := range rs.Spec.Records {
		if !isWildcardName(rec.Name) {
			continue
		}
		if _, ok := stored[rec.Name]; ok {
			continue
		}
		errs = append(errs, field.Invalid(
			field.NewPath("spec", "records").Index(i).Child("name"),
			rec.Name,
			fmt.Sprintf("ALIAS records cannot be used at wildcard names; use a CNAME for %q", rec.Name),
		))
	}
	if len(errs) == 0 {
		return nil
	}
	return apierrors.NewInvalid(
		dnsv1alpha1.GroupVersion.WithKind("DNSRecordSet").GroupKind(), rs.Name, errs)
}

func isWildcardName(name string) bool {
	return name == "*" || strings.HasPrefix(name, "*.")
}

func (v *DNSRecordSetValidator) refuseClaimedOwnerNames(ctx context.Context, oldRS, rs *dnsv1alpha1.DNSRecordSet) error {
	if rs.Spec.DNSZoneRef.Name == "" || len(rs.Spec.Records) == 0 {
		return nil
	}

	logger := logf.FromContext(ctx)
	cl := clusterClient(ctx, v.Manager, v.Client)

	var zone dnsv1alpha1.DNSZone
	key := types.NamespacedName{Namespace: rs.Namespace, Name: rs.Spec.DNSZoneRef.Name}
	if err := cl.Get(ctx, key, &zone); err != nil {
		logger.V(1).Info("skipping owner name conflict check; DNSZone lookup failed",
			"zone", key.String(), "error", err)
		return nil
	}

	claims := newOwnerClaims(rs, zone.Spec.DomainName)
	if oldRS != nil &&
		oldRS.Spec.RecordType == rs.Spec.RecordType &&
		oldRS.Spec.DNSZoneRef.Name == rs.Spec.DNSZoneRef.Name {
		for _, rec := range oldRS.Spec.Records {
			delete(claims, ownername.Qualify(rec.Name, zone.Spec.DomainName))
		}
	}
	if len(claims) == 0 {
		return nil
	}

	var list dnsv1alpha1.DNSRecordSetList
	if err := cl.List(ctx, &list, client.InNamespace(rs.Namespace)); err != nil {
		logger.V(1).Info("skipping owner name conflict check; DNSRecordSet list failed",
			"namespace", rs.Namespace, "error", err)
		return nil
	}

	holders := map[string]*dnsv1alpha1.DNSRecordSet{}
	for i := range list.Items {
		other := &list.Items[i]
		if other.Name == rs.Name || !other.DeletionTimestamp.IsZero() {
			continue
		}
		if other.Spec.DNSZoneRef.Name != rs.Spec.DNSZoneRef.Name ||
			!typesShareName(other.Spec.RecordType, rs.Spec.RecordType) {
			continue
		}
		for _, rec := range other.Spec.Records {
			k := ownername.Qualify(rec.Name, zone.Spec.DomainName)
			if _, wanted := claims[k]; !wanted {
				continue
			}
			if held, ok := holders[k]; !ok || firstClaimant(held, other) == other {
				holders[k] = other
			}
		}
	}
	if len(holders) == 0 {
		return nil
	}

	contested := make([]string, 0, len(holders))
	for k := range holders {
		contested = append(contested, k)
	}
	sort.Slice(contested, func(i, j int) bool {
		return claims[contested[i]].recordIndex < claims[contested[j]].recordIndex
	})

	var errs field.ErrorList
	for _, k := range contested {
		claim := claims[k]
		holder := holders[k]
		reason := "a name is held by one DNSRecordSet only, so this record would never be published"
		if holder.Spec.RecordType != rs.Spec.RecordType {
			reason = "a CNAME cannot share its name with any other record type, so this record would never be published"
		}
		errs = append(errs, field.Invalid(
			field.NewPath("spec", "records").Index(claim.recordIndex).Child("name"),
			claim.ownerName,
			fmt.Sprintf(
				"owner name %q is already claimed by DNSRecordSet %q for record type %s in zone %q; %s",
				k, holder.Name, holder.Spec.RecordType, rs.Spec.DNSZoneRef.Name, reason),
		))
	}

	return apierrors.NewInvalid(
		dnsv1alpha1.GroupVersion.WithKind("DNSRecordSet").GroupKind(), rs.Name, errs)
}

// typesShareName reports whether record sets of types a and b contend for one
// owner name. Two sets of one type do, and so does a CNAME with any other type,
// since PowerDNS refuses any RRset beside a CNAME. ALIAS is not exclusive in
// PowerDNS 5.1, which accepts it beside every type except CNAME.
func typesShareName(a, b dnsv1alpha1.RRType) bool {
	return a == b || a == dnsv1alpha1.RRTypeCNAME || b == dnsv1alpha1.RRTypeCNAME
}

type ownerClaim struct {
	recordIndex int
	ownerName   string
}

func newOwnerClaims(rs *dnsv1alpha1.DNSRecordSet, zoneDomainName string) map[string]ownerClaim {
	claims := make(map[string]ownerClaim, len(rs.Spec.Records))
	for i, rec := range rs.Spec.Records {
		if rec.Name == "" {
			continue
		}
		k := ownername.Qualify(rec.Name, zoneDomainName)
		if _, ok := claims[k]; ok {
			continue
		}
		claims[k] = ownerClaim{recordIndex: i, ownerName: rec.Name}
	}
	return claims
}

func firstClaimant(a, b *dnsv1alpha1.DNSRecordSet) *dnsv1alpha1.DNSRecordSet {
	if a.CreationTimestamp.Equal(&b.CreationTimestamp) {
		if a.Name <= b.Name {
			return a
		}
		return b
	}
	if a.CreationTimestamp.Before(&b.CreationTimestamp) {
		return a
	}
	return b
}
