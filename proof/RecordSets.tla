---- MODULE RecordSets ----
\* DNSRecordSets authored upstream, mirrored downstream by the replicator, and
\* written into PowerDNS by the agent, one reconcile per record set.
\*
\* Promise: once nothing is left to reconcile, every name a live record set
\* claims is served from a record set that claims it, and nothing else is
\* served. A state where no system step is enabled is final: the agent skips a
\* record set already Programmed at its generation, so only a user edit can
\* change it.
\*
\* Code (at 9d5f2b4):
\*   UCreate/UEdit/UDelete  user writes, admission webhook (fails open)
\*   Replicate*             DNSRecordSetReplicator.Reconcile, handleDeletion
\*   Read/Write             DNSRecordSetReconciler.Reconcile ->
\*                          pdns.Client.EnsureRecordSet / DeleteRecordSet
\*                          (zone read, then PATCH; no precondition on the PATCH)
EXTENDS Naturals, FiniteSets

CONSTANTS
  RS,             \* record sets (same zone, same record type)
  Names,          \* owner names
  MaxGen,         \* bound on spec edits per record set
  Webhook,        \* TRUE: admission refuses a name another record set claims
  Lag,            \* TRUE: the replicator mirrors record sets independently, so
                  \* downstream can see changes in another order than upstream made them
  Concurrent,     \* TRUE: MaxConcurrentReconciles > 1 (default 4)
  DeleteCanFail,  \* TRUE: a PowerDNS PATCH can fail (timeout, 5xx)
  OwnerGuard,     \* TRUE: deletes only touch RRsets whose OWNER comment is this record set
  None

VARIABLES
  ualive, uspec, ugen,          \* upstream DNSRecordSet
  dalive, dspec, dgen, prog,    \* downstream shadow; prog = ObservedGeneration of Programmed=True, 0 if not True
  pdns,                         \* RRset at each name: None or [o |-> writer, g |-> its generation]
  pc, snap, sspec, sgen, salive \* the agent's reconcile in flight, and what it read

uvars == <<ualive, uspec, ugen>>
dvars == <<dalive, dspec, dgen, prog>>
rvars == <<pc, snap, sspec, sgen, salive>>
vars == <<uvars, dvars, pdns, rvars>>

Alive == {"absent", "live", "deleting", "gone"}
Owner == [o : RS, g : 1..MaxGen]
Specs == (SUBSET Names) \ {{}}

TypeOK ==
  /\ ualive \in [RS -> Alive] /\ dalive \in [RS -> Alive]
  /\ uspec \in [RS -> SUBSET Names] /\ dspec \in [RS -> SUBSET Names]
  /\ ugen \in [RS -> 0..MaxGen] /\ dgen \in [RS -> 0..MaxGen] /\ prog \in [RS -> 0..MaxGen]
  /\ pdns \in [Names -> Owner \cup {None}]
  /\ pc \in [RS -> {"idle", "write"}]

Init ==
  /\ ualive = [r \in RS |-> "absent"] /\ uspec = [r \in RS |-> {}] /\ ugen = [r \in RS |-> 0]
  /\ dalive = [r \in RS |-> "absent"] /\ dspec = [r \in RS |-> {}] /\ dgen = [r \in RS |-> 0]
  /\ prog = [r \in RS |-> 0]
  /\ pdns = [n \in Names |-> None]
  /\ pc = [r \in RS |-> "idle"] /\ snap = [r \in RS |-> pdns] /\ sspec = [r \in RS |-> {}]
  /\ sgen = [r \in RS |-> 0] /\ salive = [r \in RS |-> "absent"]

\* Names other upstream record sets hold; a deleting one holds its names until
\* its finalizer is released.
HeldByOthers(r) == UNION {uspec[o] : o \in {o \in RS \ {r} : ualive[o] \in {"live", "deleting"}}}
Admitted(r, S) == ~Webhook \/ S \cap HeldByOthers(r) = {}

Synced(r) ==
  /\ ualive[r] = "absent" => dalive[r] = "absent"
  /\ ualive[r] = "live" => dalive[r] = "live" /\ dspec[r] = uspec[r]
  /\ ualive[r] = "deleting" => dalive[r] # "live"

\* Without Lag, a user change reaches downstream before the next one is made.
UserMayAct == Lag \/ \A r \in RS : Synced(r)

\* ---- User ----

UCreate(r) ==
  /\ UserMayAct
  /\ ualive[r] = "absent"
  /\ \E S \in Specs :
       /\ Admitted(r, S)
       /\ ualive' = [ualive EXCEPT ![r] = "live"]
       /\ uspec' = [uspec EXCEPT ![r] = S]
       /\ ugen' = [ugen EXCEPT ![r] = 1]
  /\ UNCHANGED <<dvars, pdns, rvars>>

UEdit(r) ==
  /\ UserMayAct
  /\ ualive[r] = "live" /\ ugen[r] < MaxGen
  /\ \E S \in Specs :
       /\ S # uspec[r] /\ Admitted(r, S)
       /\ uspec' = [uspec EXCEPT ![r] = S]
       /\ ugen' = [ugen EXCEPT ![r] = @ + 1]
  /\ UNCHANGED <<ualive, dvars, pdns, rvars>>

UDelete(r) ==
  /\ UserMayAct
  /\ ualive[r] = "live"
  /\ ualive' = [ualive EXCEPT ![r] = "deleting"]
  /\ UNCHANGED <<uspec, ugen, dvars, pdns, rvars>>

\* ---- Replicator (DNSRecordSetReplicator) ----

ReplicateCreate(r) ==
  /\ ualive[r] = "live" /\ dalive[r] = "absent"
  /\ dalive' = [dalive EXCEPT ![r] = "live"]
  /\ dspec' = [dspec EXCEPT ![r] = uspec[r]]
  /\ dgen' = [dgen EXCEPT ![r] = 1]
  /\ UNCHANGED <<uvars, prog, pdns, rvars>>

ReplicateUpdate(r) ==
  /\ ualive[r] = "live" /\ dalive[r] = "live" /\ dspec[r] # uspec[r]
  /\ dspec' = [dspec EXCEPT ![r] = uspec[r]]
  /\ dgen' = [dgen EXCEPT ![r] = @ + 1]
  /\ UNCHANGED <<uvars, dalive, prog, pdns, rvars>>

\* handleDeletion: delete the shadow, and release the upstream finalizer once
\* the shadow is gone.
ReplicateDelete(r) ==
  /\ ualive[r] = "deleting" /\ dalive[r] = "live"
  /\ dalive' = [dalive EXCEPT ![r] = "deleting"]
  /\ UNCHANGED <<uvars, dspec, dgen, prog, pdns, rvars>>

ReleaseUpstream(r) ==
  /\ ualive[r] = "deleting" /\ dalive[r] \in {"absent", "gone"}
  /\ ualive' = [ualive EXCEPT ![r] = "gone"]
  /\ UNCHANGED <<uspec, ugen, dvars, pdns, rvars>>

\* ---- Agent (DNSRecordSetReconciler + pdns.Client) ----

\* Reconcile start: skipped when Programmed=True at this generation
\* (recordSetProgrammedAtGeneration). The zone read (getPDNSZoneRRSets) is the
\* snapshot every later decision uses.
Read(r) ==
  /\ pc[r] = "idle"
  /\ \/ dalive[r] = "deleting"
     \/ dalive[r] = "live" /\ prog[r] # dgen[r]
  /\ Concurrent \/ \A o \in RS : pc[o] = "idle"
  /\ pc' = [pc EXCEPT ![r] = "write"]
  /\ snap' = [snap EXCEPT ![r] = pdns]
  /\ sspec' = [sspec EXCEPT ![r] = dspec[r]]
  /\ sgen' = [sgen EXCEPT ![r] = dgen[r]]
  /\ salive' = [salive EXCEPT ![r] = dalive[r]]
  /\ UNCHANGED <<uvars, dvars, pdns>>

Mine(r, n) == snap[r][n] # None /\ (~OwnerGuard \/ snap[r][n].o = r)

\* EnsureRecordSet: replace every claimed name not already written by this
\* object at this generation (rrsetMatchesObject); delete the names it wrote and
\* no longer claims (ownedSurplus). A failed delete PATCH is logged and
\* dropped, and the status still reports Programmed=True.
Ensure(r) ==
  LET replaces == {n \in sspec[r] : snap[r][n] # [o |-> r, g |-> sgen[r]]}
      deletes  == {n \in Names \ sspec[r] : Mine(r, n)}
  IN \E deleteOK \in (IF DeleteCanFail THEN BOOLEAN ELSE {TRUE}) :
       /\ pdns' = [n \in Names |->
                     IF n \in replaces THEN [o |-> r, g |-> sgen[r]]
                     ELSE IF n \in deletes /\ deleteOK THEN None
                     ELSE pdns[n]]
       /\ prog' = [prog EXCEPT ![r] = sgen[r]]
       /\ UNCHANGED <<dalive, dspec, dgen>>

\* DeleteRecordSet, then the finalizer is removed. A failed PATCH returns an
\* error and the reconcile is retried.
Remove(r) ==
  LET targets == {n \in Names : Mine(r, n)}
  IN \/ /\ pdns' = [n \in Names |-> IF n \in targets THEN None ELSE pdns[n]]
        /\ dalive' = [dalive EXCEPT ![r] = "gone"]
        /\ UNCHANGED <<dspec, dgen, prog>>
     \/ /\ DeleteCanFail
        /\ UNCHANGED <<pdns, dvars>>

Write(r) ==
  /\ pc[r] = "write"
  /\ IF salive[r] = "live" THEN Ensure(r) ELSE Remove(r)
  /\ pc' = [pc EXCEPT ![r] = "idle"]
  /\ UNCHANGED <<uvars, snap, sspec, sgen, salive>>

Next ==
  \E r \in RS :
    \/ UCreate(r) \/ UEdit(r) \/ UDelete(r)
    \/ ReplicateCreate(r) \/ ReplicateUpdate(r) \/ ReplicateDelete(r) \/ ReleaseUpstream(r)
    \/ Read(r) \/ Write(r)

Spec == Init /\ [][Next]_vars

\* ---- Properties ----

\* No system step is enabled: the record sets are as converged as they will get.
Quiescent ==
  \A r \in RS :
    /\ pc[r] = "idle"
    /\ ualive[r] # "deleting"
    /\ ualive[r] = "live" => dalive[r] = "live" /\ dspec[r] = uspec[r] /\ prog[r] = dgen[r]

Claimants(n) == {r \in RS : ualive[r] = "live" /\ n \in uspec[r]}

NoLostName ==
  Quiescent => \A n \in Names :
    Claimants(n) # {} => pdns[n] # None /\ pdns[n].o \in Claimants(n)

NoStaleName ==
  Quiescent => \A n \in Names : pdns[n] # None => Claimants(n) # {}
====
