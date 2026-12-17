// SPDX-License-Identifier: AGPL-3.0-only

package controller

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	corev1 "k8s.io/api/core/v1"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/util/retry"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"

	dnsv1alpha1 "go.miloapis.com/dns/api/v1alpha1"
	downstreamclient "go.miloapis.com/dns/internal/downstreamclient"
)

const (
	zoneClaimRetryInterval      = time.Minute
	zoneClaimFirstRetryInterval = 5 * time.Second
	zoneWithdrawalRetryInterval = 10 * time.Second
)

var (
	errInvalidDomain = errors.New("zone name has no registered domain")
	errClaimSetFull  = errors.New("claim set is full")
	errImportTooBig  = fmt.Errorf("%w: too many accounting records and platform zones to import", errClaimSetFull)
	errStillServed   = errors.New("an overlapping zone of another project is still served")
)

type ZoneClaims struct {
	// Reader must be uncached: every update is guarded by the resourceVersion
	// it read.
	Reader     client.Reader
	Writer     client.Writer
	Namespace  string
	MaxEntries int

	// Accounting lists the accounting ConfigMaps and the authoritative
	// cluster's zones when a claim set is first built. It must be uncached:
	// which entries count as serving is decided once and never revisited.
	Accounting client.Reader

	// ReservationPeriod is how long a deleted zone's entry keeps the name for
	// its project. Zero removes the entry with the zone.
	ReservationPeriod time.Duration

	// ZoneGone reports whether the zone bound to an entry no longer exists or
	// no longer claims the entry's name. It returns false unless that is
	// definite.
	ZoneGone func(ctx context.Context, entry dnsv1alpha1.ZoneClaimEntry) (bool, error)

	// ZoneServed reports whether the zone bound to an entry still has a shadow
	// serving the entry's name. It returns true unless that shadow is
	// definitely gone.
	ZoneServed func(ctx context.Context, entry dnsv1alpha1.ZoneClaimEntry) (bool, error)

	now func() metav1.Time
}

func (z *ZoneClaims) timeNow() metav1.Time {
	if z.now != nil {
		return z.now()
	}
	return metav1.Now()
}

func zoneClaimFor(cluster string, zone *dnsv1alpha1.DNSZone) dnsv1alpha1.ZoneClaimEntry {
	cluster = zoneOwnerKey(cluster)
	return dnsv1alpha1.ZoneClaimEntry{
		Name:    normalizeDomainName(zone.Spec.DomainName),
		Project: &dnsv1alpha1.ZoneClaimProject{Name: cluster},
		Zone: &dnsv1alpha1.ZoneClaimZone{
			Cluster:   cluster,
			Namespace: zone.Namespace,
			Name:      zone.Name,
			UID:       string(zone.UID),
		},
	}
}

func boundTo(e, claim dnsv1alpha1.ZoneClaimEntry) bool {
	if e.Zone == nil || e.Name != claim.Name {
		return false
	}
	zone := claim.Zone
	if e.Zone.UID != "" {
		return e.Zone.UID == zone.UID
	}
	return e.Zone.Cluster == zone.Cluster && e.Zone.Namespace == zone.Namespace && e.Zone.Name == zone.Name
}

func (z *ZoneClaims) Admit(ctx context.Context, claim dnsv1alpha1.ZoneClaimEntry) (entry dnsv1alpha1.ZoneClaimEntry, blocker *dnsv1alpha1.ZoneClaimEntry, err error) {
	setName, err := registeredDomain(claim.Name)
	if err != nil {
		return entry, nil, fmt.Errorf("%w: %w", errInvalidDomain, err)
	}
	var final []dnsv1alpha1.ZoneClaimEntry
	err = retry.RetryOnConflict(retry.DefaultRetry, func() error {
		set, exists, err := z.get(ctx, setName)
		if err != nil {
			return err
		}
		if !exists {
			if set.Spec.Entries, err = z.importZoneClaims(ctx, setName); err != nil {
				return err
			}
		}
		now := z.timeNow()
		read := set.Spec.Entries
		entries := dropExpiredReservations(read, now)
		i := slices.IndexFunc(entries, func(e dnsv1alpha1.ZoneClaimEntry) bool { return boundTo(e, claim) })
		if i < 0 {
			i = slices.IndexFunc(entries, func(e dnsv1alpha1.ZoneClaimEntry) bool { return reservedFor(e, claim) })
			if i >= 0 {
				entries = bindReserved(entries, i, claim)
			}
		}
		appended := false
		if i < 0 {
			if len(entries) >= z.MaxEntries {
				return errClaimSetFull
			}
			claim.Since = now
			entries = append(slices.Clone(entries), claim)
			i = len(entries) - 1
			appended = true
		} else if entries[i].Zone.UID == "" {
			entries = slices.Clone(entries)
			bound := *entries[i].Zone
			bound.UID = claim.Zone.UID
			entries[i].Zone = &bound
		}
		for {
			entries = evaluateZoneClaims(entries, now)
			b := blockerOf(entries, i)
			if b < 0 || entries[b].Zone == nil || entries[b].OperatorSeeded {
				break
			}
			gone, err := z.ZoneGone(ctx, entries[b])
			if err != nil {
				return err
			}
			if !gone {
				break
			}
			if z.ZoneServed != nil {
				served, err := z.ZoneServed(ctx, entries[b])
				if err != nil {
					return err
				}
				if served {
					log.FromContext(ctx).V(1).Info("keeping the claim of a deleted zone whose shadow remains",
						"claimSet", setName, "name", entries[b].Name, "zone", entries[b].Zone)
					break
				}
			}
			log.FromContext(ctx).Info("releasing the claim of a zone that no longer exists",
				"claimSet", setName, "name", entries[b].Name, "zone", entries[b].Zone)
			if !appended {
				var removed bool
				if entries, removed = z.release(entries, b, now); removed && b < i {
					i--
				}
				continue
			}
			rest, removed := z.release(entries[:i], b, now)
			if !removed && reservedFor(rest[b], claim) {
				entries, i, appended = bindReserved(rest, b, claim), b, false
			} else {
				entries = append(rest, entries[i])
				i = len(entries) - 1
			}
		}
		if !exists || !apiequality.Semantic.DeepEqual(read, entries) {
			set.Spec.Entries = entries
			if err := z.write(ctx, set, exists); err != nil {
				return err
			}
			if !exists && len(read) > 0 {
				log.FromContext(ctx).Info("imported a claim set from the accounting records",
					"claimSet", setName, "entries", len(read))
			}
		}
		observeZoneClaimSet(setName, entries)
		final = entries
		entry = entries[i]
		blocker = nil
		if b := blockerOf(entries, i); b >= 0 {
			blocker = &entries[b]
		}
		return nil
	})
	if err != nil || entry.State != dnsv1alpha1.ZoneClaimActive {
		return entry, blocker, err
	}
	blocker, err = z.stillServed(ctx, entry, final)
	if err == nil && blocker != nil {
		err = errStillServed
	}
	return entry, blocker, err
}

// stillServed returns a zone of another project that overlaps entry, lost its
// claim, and still has a shadow. Entry waits for it so two projects never serve
// overlapping names at once.
func (z *ZoneClaims) stillServed(ctx context.Context, entry dnsv1alpha1.ZoneClaimEntry, entries []dnsv1alpha1.ZoneClaimEntry) (*dnsv1alpha1.ZoneClaimEntry, error) {
	if z.ZoneServed == nil {
		return nil, nil
	}
	for _, e := range entries {
		if e.State == dnsv1alpha1.ZoneClaimActive || e.Zone == nil || e.OperatorSeeded || sameClaimProject(e, entry) {
			continue
		}
		if e.Name != entry.Name && !domainCovers(e.Name, entry.Name) && !domainCovers(entry.Name, e.Name) {
			continue
		}
		served, err := z.ZoneServed(ctx, e)
		if err != nil {
			return nil, err
		}
		if served {
			return &e, nil
		}
	}
	return nil, nil
}

func (z *ZoneClaims) Release(ctx context.Context, claim dnsv1alpha1.ZoneClaimEntry) error {
	setName, err := registeredDomain(claim.Name)
	if err != nil {
		return nil
	}
	return retry.RetryOnConflict(retry.DefaultRetry, func() error {
		set, exists, err := z.get(ctx, setName)
		if err != nil || !exists {
			return err
		}
		i := slices.IndexFunc(set.Spec.Entries, func(e dnsv1alpha1.ZoneClaimEntry) bool { return boundTo(e, claim) })
		if i < 0 {
			return nil
		}
		now := z.timeNow()
		entries, _ := z.release(set.Spec.Entries, i, now)
		set.Spec.Entries = evaluateZoneClaims(dropExpiredReservations(entries, now), now)
		if err := z.write(ctx, set, true); err != nil {
			return err
		}
		observeZoneClaimSet(setName, set.Spec.Entries)
		return nil
	})
}

// release unbinds entries[i] from its deleted zone. An Active entry keeps the
// name for its project for ReservationPeriod, unless another zone of the
// project already holds the name; any other entry is removed, so a waiting
// zone holds no place once it's gone.
func (z *ZoneClaims) release(entries []dnsv1alpha1.ZoneClaimEntry, i int, now metav1.Time) ([]dnsv1alpha1.ZoneClaimEntry, bool) {
	entries = slices.Clone(entries)
	if z.ReservationPeriod <= 0 || entries[i].State != dnsv1alpha1.ZoneClaimActive || heldByAnotherZone(entries, i) {
		return slices.Delete(entries, i, i+1), true
	}
	until := metav1.NewTime(now.Add(z.ReservationPeriod))
	entries[i].Zone = nil
	entries[i].ReservedUntil = &until
	return entries, false
}

func heldByAnotherZone(entries []dnsv1alpha1.ZoneClaimEntry, i int) bool {
	for j, e := range entries {
		if j != i && e.Zone != nil && e.Name == entries[i].Name && sameClaimProject(e, entries[i]) {
			return true
		}
	}
	return false
}

func bindReserved(entries []dnsv1alpha1.ZoneClaimEntry, i int, claim dnsv1alpha1.ZoneClaimEntry) []dnsv1alpha1.ZoneClaimEntry {
	entries = slices.Clone(entries)
	zone := *claim.Zone
	entries[i].Zone = &zone
	entries[i].ReservedUntil = nil
	return entries
}

func reservedFor(e, claim dnsv1alpha1.ZoneClaimEntry) bool {
	return e.Zone == nil && e.ReservedUntil != nil && e.Name == claim.Name && sameClaimProject(e, claim)
}

func dropExpiredReservations(entries []dnsv1alpha1.ZoneClaimEntry, now metav1.Time) []dnsv1alpha1.ZoneClaimEntry {
	expired := func(e dnsv1alpha1.ZoneClaimEntry) bool {
		return e.Zone == nil && e.ReservedUntil != nil && !now.Before(e.ReservedUntil)
	}
	if !slices.ContainsFunc(entries, expired) {
		return entries
	}
	return slices.DeleteFunc(slices.Clone(entries), expired)
}

func (z *ZoneClaims) get(ctx context.Context, name string) (*dnsv1alpha1.ZoneClaimSet, bool, error) {
	set := &dnsv1alpha1.ZoneClaimSet{}
	err := z.Reader.Get(ctx, client.ObjectKey{Namespace: z.Namespace, Name: name}, set)
	if apierrors.IsNotFound(err) {
		set = &dnsv1alpha1.ZoneClaimSet{}
		set.Namespace = z.Namespace
		set.Name = name
		return set, false, nil
	}
	return set, err == nil, err
}

// write creates or updates the set at the resourceVersion it was read with.
// A create that loses a race reports a conflict so the caller reads again.
func (z *ZoneClaims) write(ctx context.Context, set *dnsv1alpha1.ZoneClaimSet, exists bool) error {
	if exists {
		return z.Writer.Update(ctx, set)
	}
	err := z.Writer.Create(ctx, set)
	if apierrors.IsAlreadyExists(err) {
		return apierrors.NewConflict(dnsv1alpha1.GroupVersion.WithResource("zoneclaimsets").GroupResource(), set.Name, err)
	}
	return err
}

// blockerOf returns the index of the earlier entry that left entries[i]
// Contested, or -1.
func blockerOf(entries []dnsv1alpha1.ZoneClaimEntry, i int) int {
	e := entries[i]
	if e.State != dnsv1alpha1.ZoneClaimContested {
		return -1
	}
	for j := range i {
		b := entries[j]
		if b.State == dnsv1alpha1.ZoneClaimContested {
			continue
		}
		switch {
		case e.Reason == dnsv1alpha1.ZoneClaimDuplicateZoneInProject:
			if b.State == dnsv1alpha1.ZoneClaimActive && b.Name == e.Name && sameClaimProject(b, e) {
				return j
			}
		case b.Name == e.BlockedBy && !sameClaimProject(b, e) && (!b.PreexistingOverlap || !e.PreexistingOverlap):
			return j
		}
	}
	return -1
}

// zoneClaimMessage explains a Contested entry without naming the other
// project, so a refusal doesn't reveal who uses a domain.
func zoneClaimMessage(e dnsv1alpha1.ZoneClaimEntry, blocker *dnsv1alpha1.ZoneClaimEntry) string {
	switch e.Reason {
	case dnsv1alpha1.ZoneClaimClaimedByAnotherProject:
		return fmt.Sprintf("%s is claimed by another project.", e.BlockedBy)
	case dnsv1alpha1.ZoneClaimParentClaimedByAnotherProject:
		return fmt.Sprintf("%s, a parent of %s, is claimed by another project.", e.BlockedBy, e.Name)
	case dnsv1alpha1.ZoneClaimChildClaimedByAnotherProject:
		return fmt.Sprintf("%s, under %s, is claimed by another project.", e.BlockedBy, e.Name)
	case dnsv1alpha1.ZoneClaimDuplicateZoneInProject:
		if blocker != nil && blocker.Zone != nil {
			return fmt.Sprintf("Zone %s/%s in this project already serves %s.", blocker.Zone.Namespace, blocker.Zone.Name, e.Name)
		}
		return fmt.Sprintf("Another zone in this project already serves %s.", e.Name)
	}
	return fmt.Sprintf("%s is claimed by another project.", e.Name)
}

// admitZoneClaim reports admitted=false when the zone must not be served, after
// recording why on the zone. The refusal is recorded before the shadow is
// deleted so the record set replicator stops recreating the shadow's record
// sets.
// A zone whose shadow its provider already programmed keeps serving when
// another project's overlapping zone is still served: only a zone not yet
// serving waits for it.
func (r *DNSZoneReplicator) admitZoneClaim(ctx context.Context, c client.Client, strategy downstreamclient.ResourceStrategy, events EventClient, cluster string, upstream *dnsv1alpha1.DNSZone, serving bool) (ctrl.Result, bool, error) {
	entry, blocker, err := r.ZoneClaims.Admit(ctx, zoneClaimFor(cluster, upstream))
	switch {
	case errors.Is(err, errInvalidDomain):
		msg := fmt.Sprintf("%s is a public suffix, so no zone can claim it.", upstream.Spec.DomainName)
		if err := r.refuseZone(ctx, c, events, upstream, ReasonInvalidDomain, msg); err != nil {
			return ctrl.Result{}, false, err
		}
		if _, err := r.deleteShadowZone(ctx, strategy, upstream); err != nil {
			return ctrl.Result{}, false, err
		}
		return ctrl.Result{}, false, nil
	case errors.Is(err, errImportTooBig):
		msg := fmt.Sprintf("The registered domain of %s has more existing zones than its claim set can hold, so claims for it can't be turned on. Zones in it that already serve keep serving. An operator must raise zoneClaims.maxEntries, up to 1024.", upstream.Spec.DomainName)
		if err := r.refuseZone(ctx, c, events, upstream, ReasonClaimSetFull, msg); err != nil {
			return ctrl.Result{}, false, err
		}
		return ctrl.Result{RequeueAfter: zoneClaimRetryAfter(upstream)}, false, nil
	case errors.Is(err, errClaimSetFull):
		msg := fmt.Sprintf("The claim set for %s holds its maximum number of zones.", upstream.Spec.DomainName)
		if err := r.refuseZone(ctx, c, events, upstream, ReasonClaimSetFull, msg); err != nil {
			return ctrl.Result{}, false, err
		}
		return ctrl.Result{RequeueAfter: zoneClaimRetryAfter(upstream)}, false, nil
	case errors.Is(err, errStillServed) && serving:
		log.FromContext(ctx).Info("keeping a serving zone admitted while an overlapping zone of another project is still served",
			"zone", upstream.Name, "overlapping", blocker.Name)
		return ctrl.Result{RequeueAfter: zoneClaimRetryInterval}, true, nil
	case errors.Is(err, errStillServed):
		msg := fmt.Sprintf("Waiting for another project's zone for %s to stop serving.", blocker.Name)
		if _, err := r.patchNotReady(ctx, c, upstream, ReasonPendingPreviousZoneRemoval, msg); err != nil {
			return ctrl.Result{}, false, err
		}
		_, err := r.deleteShadowZone(ctx, strategy, upstream)
		return ctrl.Result{RequeueAfter: zoneWithdrawalRetryInterval}, false, err
	case err != nil:
		return ctrl.Result{}, false, err
	case entry.State != dnsv1alpha1.ZoneClaimActive:
		if err := r.refuseZone(ctx, c, events, upstream, ReasonDNSZoneInUse, zoneClaimMessage(entry, blocker)); err != nil {
			return ctrl.Result{}, false, err
		}
		res := ctrl.Result{RequeueAfter: zoneClaimRetryAfter(upstream)}
		gone, err := r.deleteShadowZone(ctx, strategy, upstream)
		if err != nil || !gone {
			return res, false, err
		}
		owner := fmt.Sprintf("%s/%s/%s", cluster, upstream.Namespace, upstream.Name)
		return res, false, r.cleanupZoneAccounting(ctx, upstream, owner)
	}
	return ctrl.Result{}, true, nil
}

func (r *DNSZoneReplicator) refuseZone(ctx context.Context, c client.Client, events EventClient, upstream *dnsv1alpha1.DNSZone, reason, msg string) error {
	changed, err := r.patchNotReady(ctx, c, upstream, reason, msg)
	if err != nil || !changed {
		return err
	}
	emitZoneEvent(ctx, events,
		ZoneEventData{Zone: upstream, FailReason: msg},
		corev1.EventTypeWarning,
		EventReasonZoneProgrammingFailed,
		ActivityTypeZoneProgrammingFailed,
		"DNSZone %q programming failed: %s",
		upstream.Name, msg,
	)
	return nil
}

func (r *DNSZoneReplicator) patchNotReady(ctx context.Context, c client.Client, upstream *dnsv1alpha1.DNSZone, reason, msg string) (bool, error) {
	base := upstream.DeepCopy()
	changed := false
	for _, t := range []string{CondAccepted, CondProgrammed} {
		if apimeta.SetStatusCondition(&upstream.Status.Conditions, metav1.Condition{
			Type:               t,
			Status:             metav1.ConditionFalse,
			Reason:             reason,
			Message:            msg,
			ObservedGeneration: upstream.Generation,
		}) {
			changed = true
		}
	}
	if !changed {
		return false, nil
	}
	return true, c.Status().Patch(ctx, upstream, client.MergeFrom(base))
}

// deleteShadowZone reports gone=true once an uncached read confirms the shadow
// no longer exists. It deletes only a shadow the read finds.
func (r *DNSZoneReplicator) deleteShadowZone(ctx context.Context, strategy downstreamclient.ResourceStrategy, upstream *dnsv1alpha1.DNSZone) (bool, error) {
	md, err := strategy.ObjectMetaFromUpstreamObject(ctx, upstream)
	if err != nil {
		return false, err
	}
	key := client.ObjectKey{Namespace: md.Namespace, Name: md.Name}
	shadow := &dnsv1alpha1.DNSZone{}
	if err := r.ZoneClaims.Reader.Get(ctx, key, shadow); apierrors.IsNotFound(err) {
		return true, nil
	} else if err != nil {
		return false, err
	}
	if err := r.DownstreamClient.Delete(ctx, shadow); err == nil {
		log.FromContext(ctx).Info("deleted the shadow zone of a contested zone", "namespace", md.Namespace, "name", md.Name)
	} else if !apierrors.IsNotFound(err) {
		return false, err
	}
	err = r.ZoneClaims.Reader.Get(ctx, key, &dnsv1alpha1.DNSZone{})
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	return false, err
}

func (r *DNSZoneReplicator) zoneGone(ctx context.Context, entry dnsv1alpha1.ZoneClaimEntry) (bool, error) {
	zone := *entry.Zone
	cl, err := r.mgr.GetCluster(ctx, multicluster.ClusterName(zone.Cluster))
	if err != nil {
		log.FromContext(ctx).V(1).Info("cannot reach the cluster of a blocking zone; keeping its claim", "zone", zone, "error", err.Error())
		return false, nil
	}
	var current dnsv1alpha1.DNSZone
	err = cl.GetAPIReader().Get(ctx, client.ObjectKey{Namespace: zone.Namespace, Name: zone.Name}, &current)
	if apierrors.IsNotFound(err) {
		return true, nil
	}
	if err != nil {
		log.FromContext(ctx).V(1).Info("cannot read a blocking zone; keeping its claim", "zone", zone, "error", err.Error())
		return false, nil
	}
	if zone.UID != "" && string(current.UID) != zone.UID {
		return true, nil
	}
	return normalizeDomainName(current.Spec.DomainName) != entry.Name, nil
}

// shadowServing reports whether upstream's shadow is programmed by its
// provider. A shadow that exists but isn't programmed yet doesn't serve.
func (r *DNSZoneReplicator) shadowServing(ctx context.Context, strategy downstreamclient.ResourceStrategy, upstream *dnsv1alpha1.DNSZone) (bool, error) {
	md, err := strategy.ObjectMetaFromUpstreamObject(ctx, upstream)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	var shadow dnsv1alpha1.DNSZone
	err = r.ZoneClaims.Reader.Get(ctx, client.ObjectKey{Namespace: md.Namespace, Name: md.Name}, &shadow)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return shadow.DeletionTimestamp.IsZero() && apimeta.IsStatusConditionTrue(shadow.Status.Conditions, CondProgrammed), nil
}

func (r *DNSZoneReplicator) zoneServed(ctx context.Context, entry dnsv1alpha1.ZoneClaimEntry) (bool, error) {
	zone := *entry.Zone
	cl, err := r.mgr.GetCluster(ctx, multicluster.ClusterName(zone.Cluster))
	if errors.Is(err, multicluster.ErrClusterNotFound) {
		return r.mappedShadowExists(ctx, entry)
	}
	if err != nil {
		log.FromContext(ctx).V(1).Info("cannot reach the cluster of an overlapping zone; assuming it is still served", "zone", zone, "error", err.Error())
		return true, nil
	}
	strategy := downstreamclient.NewMappedNamespaceResourceStrategy(multicluster.ClusterName(zone.Cluster), cl.GetClient(), r.DownstreamClient)
	md, err := strategy.ObjectMetaFromUpstreamObject(ctx, &metav1.ObjectMeta{Namespace: zone.Namespace, Name: zone.Name})
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		log.FromContext(ctx).V(1).Info("cannot find the shadow of an overlapping zone; assuming it is still served", "zone", zone, "error", err.Error())
		return true, nil
	}
	var shadow dnsv1alpha1.DNSZone
	err = r.ZoneClaims.Reader.Get(ctx, client.ObjectKey{Namespace: md.Namespace, Name: md.Name}, &shadow)
	if apierrors.IsNotFound(err) {
		return false, nil
	}
	if err != nil {
		log.FromContext(ctx).V(1).Info("cannot read the shadow of an overlapping zone; assuming it is still served", "zone", zone, "error", err.Error())
		return true, nil
	}
	return normalizeDomainName(shadow.Spec.DomainName) == entry.Name, nil
}

// zoneClaimRetryAfter gives the wait before the next admission attempt for a
// refused or pending zone. A fresh refusal retries soon so a zone created after
// a pass is admitted within a minute; a persistent refusal backs off to
// zoneClaimRetryInterval.
func zoneClaimRetryAfter(zone *dnsv1alpha1.DNSZone) time.Duration {
	var elapsed time.Duration
	if accepted := apimeta.FindStatusCondition(zone.Status.Conditions, CondAccepted); accepted != nil && accepted.Status == metav1.ConditionFalse {
		elapsed = time.Since(accepted.LastTransitionTime.Time)
	}
	delay := zoneClaimFirstRetryInterval
	for delay < zoneClaimRetryInterval && elapsed >= delay {
		elapsed -= delay
		delay *= 2
	}
	if delay > zoneClaimRetryInterval {
		delay = zoneClaimRetryInterval
	}
	return delay
}

// refusedZoneResult gives the schedule and refusal outcome every caller uses
// when a refused zone is skipped.
func refusedZoneResult(zone *dnsv1alpha1.DNSZone) (ctrl.Result, bool) {
	if !zoneRefused(zone) {
		return ctrl.Result{}, false
	}
	return ctrl.Result{RequeueAfter: zoneClaimRetryAfter(zone)}, true
}

func zoneRefused(zone *dnsv1alpha1.DNSZone) bool {
	accepted := apimeta.FindStatusCondition(zone.Status.Conditions, CondAccepted)
	if accepted == nil || accepted.Status != metav1.ConditionFalse {
		return false
	}
	return accepted.Reason == ReasonDNSZoneInUse
}

// mappedShadowExists looks for the shadow of entry's zone in the
// authoritative cluster by the owner metadata on the namespaces mapped there,
// for a zone whose cluster the manager doesn't know. Any doubt counts as
// served.
func (r *DNSZoneReplicator) mappedShadowExists(ctx context.Context, entry dnsv1alpha1.ZoneClaimEntry) (bool, error) {
	zone := *entry.Zone
	var namespaces corev1.NamespaceList
	if err := r.ZoneClaims.Reader.List(ctx, &namespaces); err != nil {
		log.FromContext(ctx).V(1).Info("cannot list mapped namespaces; assuming an overlapping zone is still served", "zone", zone, "error", err.Error())
		return true, nil
	}
	want := mappedZoneOwner("cluster-"+strings.ReplaceAll(strings.TrimPrefix(zone.Cluster, "/"), "/", "_"), zone.Namespace, zone.Name)
	for i := range namespaces.Items {
		owner := mappedNamespaceOwner(&namespaces.Items[i])
		if owner == nil || mappedZoneOwner(owner[downstreamclient.UpstreamOwnerClusterNameAnnotation], owner[downstreamclient.UpstreamOwnerNamespaceAnnotation], zone.Name) != want {
			continue
		}
		var shadow dnsv1alpha1.DNSZone
		err := r.ZoneClaims.Reader.Get(ctx, client.ObjectKey{Namespace: namespaces.Items[i].Name, Name: zone.Name}, &shadow)
		if apierrors.IsNotFound(err) {
			continue
		}
		if err != nil {
			log.FromContext(ctx).V(1).Info("cannot read a mapped shadow; assuming an overlapping zone is still served", "zone", zone, "error", err.Error())
			return true, nil
		}
		if normalizeDomainName(shadow.Spec.DomainName) == entry.Name {
			return true, nil
		}
	}
	return false, nil
}
