# Skill: zone-in-use

Use when a zone reports `DNSZoneInUse` on its Accepted condition, or a
customer quotes a message such as "example.com is claimed by another
project". Another zone holds this zone's name, a parent of it, or a child
of it, so this zone is refused, and none of its records serve until the
other zone lets go.

## Procedure

1. Call `dns_zone_diagnose` for the zone and read the Accepted message.
   It names the name that is held, which isn't always the zone's own:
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
     domain. Use `dns_zones_list` to find it, and skip to step 3.

2. Ask whether the holder could be the customer's own. The message says
   "another project", but the customer can't see which one, and neither
   can this assistant. Ask them to check their other projects for a zone
   with the name from step 1, for example with
   `datumctl dns zone list --project <name>` in each one, or in the
   portal.

3. If the holder is one of their zones, they choose which zone keeps the
   name and delete the other. This zone needs no change: Datum retries it
   about every minute, and it starts serving on its own once nothing
   holds the name. Deleting and recreating it isn't needed.

4. Explain the reservation if the holder was deleted recently. A deleted
   zone's name stays reserved to its project for 24 hours. During that
   time other projects are refused, and the project that deleted the
   zone can recreate it and get the name back. A customer who deleted a
   zone in one project and created it in another waits out the 24 hours,
   or recreates it in the original project.

5. If the holder isn't one of their projects, and no reservation of
   theirs explains it, they contact Datum support. Support can release a
   name held without the domain owner's consent once the customer proves
   they own the domain. Tell them to include the zone name and the exact
   Accepted message.

6. If the message instead reads "DNSZone claimed by another resource",
   this zone isn't retried on its own. After the other zone is deleted,
   the customer deletes this zone and creates it again.

7. Once the zone reports Accepted, return to `zone-not-resolving` and
   continue from programming and delegation.

## Do not

- Do not tell the customer to change nameservers at their registrar to
  clear this. Delegation doesn't decide which project holds a name, and
  pointing a live domain at a zone that isn't served stops it resolving.
- Do not guess or name the project that holds the name. Neither the
  customer nor this assistant can see it, and only support can act on a
  holder outside the customer's projects.
- Do not tell the customer to delete and recreate a refused zone unless
  its message reads "DNSZone claimed by another resource". Every other
  message means it retries on its own, and a recreate gains nothing.
- Do not describe the zone as failed or misconfigured. It is correct as
  written and waits on another zone.
