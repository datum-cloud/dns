# Skill: zone-in-use

Use when a zone reports `DNSZoneInUse` on its Accepted condition, or a
customer quotes a message such as "example.com is claimed by another
project". Another zone holds this zone's name, a parent of it, or a child
of it, so this zone is refused, and none of its records serve until the
other zone lets go.

## Procedure

1. Call `dns_zone_diagnose` for the zone and read the Accepted message.
   The message decides both who holds the name and whether this zone is
   retried:
   - "example.com is claimed by another project.": a zone in another
     project holds exactly this domain.
   - "example.com, a parent of shop.example.com, is claimed by another
     project.": a zone in another project holds the domain this zone
     sits under.
   - "shop.example.com, under example.com, is claimed by another
     project.": a zone in another project holds a name inside this one,
     so this zone can't take the domain above it.
   - "Another zone in this project already serves example.com.", or the
     same with the zone named: this project already has a zone for the
     domain. Use `dns_zones_list` to find it.
   - "DNSZone claimed by another resource": another zone holds exactly
     this domain, in this or another project. Step 5 applies.

   Every message except the last means this zone is retried about every
   minute.

2. Ask whether the holder could be the customer's own. The customer can't
   see which project holds the name, and neither can this assistant. Ask
   them to check this project and their other projects for a zone with
   the name from step 1, for example with
   `datumctl dns zone list --project <name>` in each one, or in the
   portal.

3. If the holder is one of their zones, help them choose which zone
   keeps the name. Recommend keeping the one already serving, and
   deleting the refused one if they no longer need it. Before they delete
   a zone that serves, tell them:
   - Deleting it removes its records, and the domain stops resolving
     through Datum.
   - Where the message says "is claimed by another project", the deleted
     zone's name stays reserved to that zone's project for the platform's
     reservation period. Another project can't take it during that time,
     so moving a name between projects leaves it dark until the
     reservation ends. Recreating the zone in the project that held it
     gets the name back at once.

4. Where the message says "is claimed by another project" or "already
   serves", this zone needs no change. It starts serving on its own once
   nothing holds the name and any reservation has ended. If it hasn't
   recovered a few minutes after that, the customer deletes it and
   creates it again.

5. Where the message reads "DNSZone claimed by another resource", this
   zone isn't retried. Once the other zone is gone, the customer deletes
   this zone and creates it again.

6. If the holder isn't one of their zones, and no reservation of theirs
   explains it, tell them to contact Datum support with proof that they
   own the domain. Support can release a name another project holds.
   Tell them to include the zone name and the exact Accepted message. Do
   not promise how long it takes.

7. Once the zone reports Accepted, return to `zone-not-resolving` and
   continue from programming and delegation.

## Do not

- Do not suggest deleting a zone that serves without first saying its
  domain stops resolving and, where claims are on, its name stays
  reserved to its project. A customer who deletes a live zone to move it
  takes their own domain offline.
- Do not tell the customer to change nameservers at their registrar to
  clear this. Delegation doesn't decide which project holds a name, and
  pointing a live domain at a zone that isn't served stops it resolving.
- Do not guess or name the project that holds the name. Neither the
  customer nor this assistant can see it, and only support can act on a
  holder outside the customer's projects.
- Do not tell the customer to delete and recreate a zone that is retried
  until it has had a few minutes to recover after the name is free. Do
  tell them to recreate a zone whose message reads "DNSZone claimed by
  another resource", because nothing retries it.
- Do not describe the zone as failed or misconfigured. It is correct as
  written and waits on another zone.
