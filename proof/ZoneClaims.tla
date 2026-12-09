---- MODULE ZoneClaims ----
\* DNSZones of different projects for overlapping names, admitted through a claim set by the
\* zone replicator, served by the downstream agent from a shadow zone.
\*
\* Promises (zoneclaim_admission.go, stillServed; issue #599):
\*   Exclusive   two projects never serve overlapping names at once
\*   NoOrphan    a deleted zone's shadow never outlives it with nothing left to remove it
\*   LiveServes  a zone that exists is eventually served, or loses to a served overlapping zone
\*
\* Code (at 9d5f2b4):
\*   Admit          ZoneClaims.Admit + stillServed (one RetryOnConflict write)
\*   Start/Ensure/Recheck   DNSZoneReplicator.Reconcile, non-deletion path:
\*                  shadowServing, admitZoneClaim, ensureDownstreamZone, admitZoneClaim again
\*   DelStart       the deletion path: DeleteAnchorForObject (cached Get), cached
\*                  shadow Get, ZoneClaims.Release, finalizer removal
\*   GC             Kubernetes garbage collection of the shadow once its anchor is deleted
\*   Program/Finalize   the downstream DNSZone controller creating / deleting the PowerDNS zone
\*   Sync           the replicator's downstream informer catching up
\* Not modelled: reservations (ReservationPeriod = 0), the accounting
\* ConfigMap, the verification gate, unreachable clusters, two zones of one project.
EXTENDS Naturals, Sequences, FiniteSets

CONSTANTS
  Z,             \* zones, one per project
  Name,          \* Name[z]: the zone's domain
  Covers(_, _),  \* Covers(p, c): p is a parent domain of c
  CachedDelete,  \* TRUE: the deletion path reads anchor and shadow through the informer cache
  WithRecheck,   \* FALSE (mutation): no second admission after the shadow write
  WithWait,      \* FALSE (mutation): stillServed never makes a new winner wait
  GateProgram    \* TRUE (proposed fix): the agent programs a shadow only once the
                 \* replicator marks it admitted after the second admission

VARIABLES
  ustate,    \* upstream zone: absent, live, deleting (finalizer held), gone
  claims,    \* claim set entries in arrival order
  sh,        \* shadow zone: none, created, deleting
  anchor,    \* the shadow's anchor exists
  cached,    \* the replicator's informer has seen the shadow and anchor
  pdns,      \* PowerDNS serves this zone
  pc,        \* replicator reconcile step for this zone
  serving,   \* shadowServing as read at the start of the reconcile
  marked     \* the shadow carries the admitted mark (GateProgram only)

vars == <<ustate, claims, sh, anchor, cached, pdns, pc, serving, marked>>

TypeOK ==
  /\ ustate \in [Z -> {"absent", "live", "deleting", "gone"}]
  /\ claims \in Seq(Z)
  /\ sh \in [Z -> {"none", "created", "deleting"}]
  /\ anchor \in [Z -> BOOLEAN] /\ cached \in [Z -> BOOLEAN] /\ pdns \in [Z -> BOOLEAN]
  /\ pc \in [Z -> {"idle", "ensure", "recheck"}]
  /\ serving \in [Z -> BOOLEAN] /\ marked \in [Z -> BOOLEAN]

Init ==
  /\ ustate = [z \in Z |-> "absent"]
  /\ claims = <<>>
  /\ sh = [z \in Z |-> "none"]
  /\ anchor = [z \in Z |-> FALSE] /\ cached = [z \in Z |-> FALSE] /\ pdns = [z \in Z |-> FALSE]
  /\ pc = [z \in Z |-> "idle"] /\ serving = [z \in Z |-> FALSE] /\ marked = [z \in Z |-> FALSE]

Range(s) == {s[i] : i \in DOMAIN s}
Without(s, z) == SelectSeq(s, LAMBDA x : x # z)
Index(s, z) == CHOOSE i \in DOMAIN s : s[i] = z
Overlap(y, z) == Name[y] = Name[z] \/ Covers(Name[y], Name[z]) \/ Covers(Name[z], Name[y])

\* evaluateZoneClaims: an entry is Contested when an earlier entry that is not
\* Contested overlaps it.
St(e) == LET f[i \in DOMAIN e] ==
               IF \E j \in 1..(i - 1) : f[j] = "active" /\ Overlap(e[j], e[i])
               THEN "contested" ELSE "active"
         IN f

\* blockerOf
Blocker(e, z) ==
  LET i == Index(e, z)
  IN e[CHOOSE j \in 1..(i - 1) :
         /\ St(e)[j] = "active" /\ Overlap(e[j], z)
         /\ \A k \in 1..(j - 1) : ~(St(e)[k] = "active" /\ Overlap(e[k], z))]

\* ---- ZoneClaims.Admit ----

\* zoneGone reads the upstream zone uncached; zoneServed reads the shadow
\* uncached and counts any shadow that exists.
Releasable(b) == ustate[b] = "gone" /\ sh[b] = "none"

RECURSIVE ReleaseBlockers(_, _)
ReleaseBlockers(e, z) ==
  IF St(e)[Index(e, z)] = "contested" /\ Releasable(Blocker(e, z))
  THEN ReleaseBlockers(Without(e, Blocker(e, z)), z)
  ELSE e

\* The entries Admit writes: z appended if absent, and z's blocker released
\* while its zone is gone and unserved.
Admitted(z) ==
  ReleaseBlockers(IF z \in Range(claims) THEN claims ELSE Append(claims, z), z)

\* Outcome: "active", "stillServed" (Active, but an overlapping Contested zone
\* of another project still has a shadow), or "contested".
Verdict(z, e) ==
  IF St(e)[Index(e, z)] = "contested" THEN "contested"
  ELSE IF WithWait /\ \E o \in Range(e) :
            o # z /\ St(e)[Index(e, o)] = "contested" /\ Overlap(o, z) /\ sh[o] # "none"
       THEN "stillServed"
  ELSE "active"

\* deleteShadowZone
WithdrawShadow(z) ==
  sh' = [sh EXCEPT ![z] = IF @ = "created" THEN "deleting" ELSE @]

\* Admission failed: withdraw unless serving and only waiting.
Proceed(v, z) == v = "active" \/ (v = "stillServed" /\ serving[z])

\* ---- Users ----

Create(z) ==
  /\ ustate[z] = "absent"
  /\ ustate' = [ustate EXCEPT ![z] = "live"]
  /\ UNCHANGED <<claims, sh, anchor, cached, pdns, pc, serving, marked>>

Delete(z) ==
  /\ ustate[z] = "live"
  /\ ustate' = [ustate EXCEPT ![z] = "deleting"]
  /\ UNCHANGED <<claims, sh, anchor, cached, pdns, pc, serving, marked>>

\* ---- Replicator, non-deletion path ----

Start(z) ==
  /\ pc[z] = "idle" /\ ustate[z] = "live"
  /\ LET e == Admitted(z)
         s == sh[z] = "created" /\ pdns[z]
         v == Verdict(z, e)
     IN /\ claims' = e
        /\ serving' = [serving EXCEPT ![z] = s]
        /\ IF v = "active" \/ (v = "stillServed" /\ s)
             THEN pc' = [pc EXCEPT ![z] = "ensure"] /\ UNCHANGED sh
             ELSE WithdrawShadow(z) /\ UNCHANGED pc
  /\ UNCHANGED <<ustate, anchor, cached, pdns, marked>>

\* ensureDownstreamZone: CreateOrPatch the shadow and its anchor; requeue if
\* the shadow is terminating.
Ensure(z) ==
  /\ pc[z] = "ensure"
  /\ IF sh[z] = "deleting"
       THEN pc' = [pc EXCEPT ![z] = "idle"] /\ UNCHANGED <<sh, anchor>>
       ELSE /\ sh' = [sh EXCEPT ![z] = "created"]
            /\ anchor' = [anchor EXCEPT ![z] = TRUE]
            /\ pc' = [pc EXCEPT ![z] = "recheck"]
  /\ marked' = [marked EXCEPT ![z] = IF sh[z] = "none" THEN FALSE ELSE @]
  /\ UNCHANGED <<ustate, claims, cached, pdns, serving>>

Recheck(z) ==
  /\ pc[z] = "recheck"
  /\ LET e == Admitted(z)
         v == Verdict(z, e)
     IN /\ claims' = e
        /\ IF ~WithRecheck \/ Proceed(v, z)
             THEN UNCHANGED sh /\ marked' = [marked EXCEPT ![z] = TRUE]
             ELSE WithdrawShadow(z) /\ UNCHANGED marked
  /\ pc' = [pc EXCEPT ![z] = "idle"]
  /\ UNCHANGED <<ustate, anchor, cached, pdns, serving>>

\* ---- Replicator, deletion path ----

DelStart(z) ==
  /\ pc[z] = "idle" /\ ustate[z] = "deleting"
  /\ LET seesAnchor == IF CachedDelete THEN cached[z] /\ anchor[z] ELSE anchor[z]
         seesShadow == IF CachedDelete THEN cached[z] /\ sh[z] # "none" ELSE sh[z] # "none"
     IN /\ anchor' = [anchor EXCEPT ![z] = IF seesAnchor THEN FALSE ELSE @]
        /\ IF seesShadow
             THEN UNCHANGED <<ustate, claims, marked>>
             ELSE /\ claims' = Without(claims, z)
                  /\ ustate' = [ustate EXCEPT ![z] = "gone"]
  /\ UNCHANGED <<sh, cached, pdns, pc, serving, marked>>

\* ---- Kubernetes and the downstream agent ----

GC(z) ==
  /\ ~anchor[z] /\ sh[z] = "created"
  /\ ustate[z] \in {"deleting", "gone"}
  /\ sh' = [sh EXCEPT ![z] = "deleting"]
  /\ UNCHANGED <<ustate, claims, anchor, cached, pdns, pc, serving, marked>>

Program(z) ==
  /\ sh[z] = "created" /\ ~pdns[z]
  /\ ~GateProgram \/ marked[z]
  /\ pdns' = [pdns EXCEPT ![z] = TRUE]
  /\ UNCHANGED <<ustate, claims, sh, anchor, cached, pc, serving, marked>>

Finalize(z) ==
  /\ sh[z] = "deleting"
  /\ sh' = [sh EXCEPT ![z] = "none"]
  /\ pdns' = [pdns EXCEPT ![z] = FALSE]
  /\ UNCHANGED <<ustate, claims, anchor, cached, pc, serving, marked>>

Sync(z) ==
  /\ cached[z] # (sh[z] # "none")
  /\ cached' = [cached EXCEPT ![z] = sh[z] # "none"]
  /\ UNCHANGED <<ustate, claims, sh, anchor, pdns, pc, serving, marked>>

System(z) ==
  \/ Start(z) \/ Ensure(z) \/ Recheck(z) \/ DelStart(z)
  \/ GC(z) \/ Program(z) \/ Finalize(z) \/ Sync(z)

Next == \E z \in Z : Create(z) \/ Delete(z) \/ System(z)

\* Every system step is eventually taken: admitted zones requeue every minute
\* and watches wake the rest.
Fairness ==
  \A z \in Z :
    /\ WF_vars(Start(z)) /\ WF_vars(Ensure(z)) /\ WF_vars(Recheck(z)) /\ WF_vars(DelStart(z))
    /\ WF_vars(GC(z)) /\ WF_vars(Program(z)) /\ WF_vars(Finalize(z)) /\ WF_vars(Sync(z))

Spec == Init /\ [][Next]_vars /\ Fairness

\* ---- Properties ----

Exclusive == \A y, z \in Z : y # z /\ Overlap(y, z) => ~(pdns[y] /\ pdns[z])

\* Weaker: any overlap ends and does not come back.
EventuallyExclusive == <>[]Exclusive

\* A shadow whose zone is gone and whose anchor is gone too is removed by GC;
\* one whose anchor survived is removed by nothing.
NoOrphan == \A z \in Z : ustate[z] = "gone" /\ sh[z] = "created" => ~anchor[z]

LiveServes ==
  \A z \in Z : ustate[z] = "live" ~>
    \/ ustate[z] # "live"
    \/ pdns[z]
    \/ \E y \in Z : y # z /\ Overlap(y, z) /\ ustate[y] = "live" /\ pdns[y]
====
