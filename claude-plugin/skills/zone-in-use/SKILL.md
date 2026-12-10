---
name: zone-in-use
description: Use when a Datum DNS zone reports DNSZoneInUse or "is claimed by another project". Explains why another zone's name, parent, or child blocks it, how it retries, the reservation after a delete, and when to contact support.
---

Call the `dns_guide` tool with `skill: "zone-in-use"` and follow the procedure it returns. It is the procedure Datum's own assistant follows, adjusted for the datum-mcp tools available here.

If `dns_guide` is not available, datum-mcp is not running. Tell the person to install it (`brew install datum-cloud/tap/datum-mcp`), make sure the `datum-cloud` plugin is enabled, and restart Claude Code, rather than working the problem without it.
