# Formal models of the DNS operator

TLA+ models of the record set writer and the zone claim handoff, checked with
[everystate](https://github.com/mattzcarey/everystate) 0.4.6 against `9d5f2b4`.
Each module's header names the functions its actions stand for.

    cd proof
    ./run.sh RecordSets.tla RecordSets*.cfg
    ./run.sh MCZoneClaims.tla ZoneClaims*.cfg
    ./trace.sh RecordSets.tla RecordSetsConcurrent.cfg   # one counterexample, changed variables only

Set `EVERYSTATE` to the checker binary if `everystate` is not on `PATH`.

| Config | Expect | Meaning |
|---|---|---|
| RecordSets | ok | in-order replication, one writer, no PowerDNS failures |
| RecordSetsMutant | NoLostName | deletes ignore the OWNER comment (shows the check can fail) |
| RecordSetsConcurrent | NoLostName | MaxConcurrentReconciles > 1 (the default 4) |
| RecordSetsDeleteFail | NoStaleName | a prune PATCH fails |
| RecordSetsLag | NoLostName | the replicator mirrors two record sets out of order |
| RecordSetsFailOpen | NoLostName | admission lets a duplicate claim through (#188 follow-on) |
| ZoneClaims | NoOrphan | cached reads in the deletion path (#584) |
| ZoneClaimsUncached | Exclusive | a shadow is programmed between its write and the second admission |
| ZoneClaimsEventual | ok | overlap always ends, given every zone keeps reconciling |
| ZoneClaims{NoRecheck,NoWait} | ok | without the fix, the recheck and the wait only shorten the overlap |
| ZoneClaimsGated | ok | proposed fix: program a shadow only after the second admission marks it |
| ZoneClaimsGated{NoRecheck,NoWait} | Exclusive | the fix needs both the recheck and the wait |

Bounds: 2 record sets, 2 names, 2 generations; 3 zones (x and two children), one per project.
