# Infrastructure Knowledge

Infrastructure Knowledge is what your team knows about your environment that telemetry does not show: which services
matter most, who owns them, what is normal for them, and what their names mean. Netdata AI reads it before it interprets
data about your infrastructure. Without it, "CPU at 91%" is a finding; with it, Netdata AI sees a batch host doing
exactly its job. It has two parts: a document your team writes, and memories Netdata AI keeps from your conversations.

## What to put in it

Write what you would tell a new SRE joining your team:

- **Service tiers**: which services are revenue-critical and which can wait, for example "checkout-api is tier 1".
- **Ownership**: which team owns a service or host, for example "payments-db belongs to the database team".
- **Known behaviors**: patterns that look like problems but are expected, such as a nightly backup that saturates disk.
- **SLOs and business context**: targets and what they protect, for example "checkout must stay under 300 ms".
- **Naming**: what your host and service names encode, for example region, environment or role.
- **Maintenance and upcoming events**: planned windows and changes, for example "db-* patching every Tuesday 01:00
  UTC".

Leave out what Netdata already collects, such as metrics, alerts and logs. Keep credentials, secrets and personal data
out of it.

```markdown
## Infrastructure Overview
- prod-eu-* hosts are in Frankfurt, prod-us-* hosts are in Virginia.
- payments-db belongs to the database team; checkout-api belongs to the storefront team.

## Service Tiers
- Tier 1: checkout-api, payments-db. Revenue path; page on-call.
- Tier 3: report-worker. Batch jobs; can wait until morning.

## Known Behaviors (Do NOT alert on these)
- backup-01 runs at 100% disk I/O from 02:00 to 03:30 UTC every night.

## SLOs & Business Context
- checkout-api: 99.9% of requests under 300 ms, measured monthly.
```

## Where to find it

Open **Space Settings** from the bottom of the menu, then select **Infrastructure Knowledge** in the **AI** group.
The page has two tabs: **Your Context** for the document your team writes, and **AI Memory** for the facts Netdata AI
has learned. Both apply to the whole Space, across all its rooms.

## Your Context

**Your Context** is one Markdown document per Space, named "infra.md", written in a plain text editor.

<!-- SCREENSHOT: Your Context tab with the Insert Section sidebar, the infra.md editor and the size indicator -->

- **Preview** renders the Markdown and is on by default.
- **Insert Section** adds a ready-made template: **Infrastructure Overview**, **Service Tiers**, **Known Behaviours**,
  **SLOs & Business Context**, **Team Preferences**, **Upcoming Events** and **Architecture Notes**.
- **Save** stores your changes as a new version.
- The size indicator shows bytes used against the 16,384-byte limit, with a warning at 80%. Netdata AI reads the
  whole document. The editor stops at the limit and refuses a paste that would go over it.

Every save keeps a version. **View history** lists them newest first, each with its number, author and date. From the
history, **Preview version** shows an older version, **Compare versions** shows the changes between any two, and
**Restore** saves an older version's content as the new latest version after you confirm with **Yes, restore**. To clear
the document, save it empty.

When someone else saves while you are editing, you see "This file changed while you were editing" with their version
next to your unsaved changes. Choose **Discard my changes** to keep theirs, or **Overwrite with my changes**.

You can also ask Netdata AI in a conversation to create, update, replace or clear the document. It changes the
document when you ask for that explicitly; a correction or "remember this" becomes a memory. It writes against the
latest version, keeps everything you did not ask it to change, and tells you what it changed.

## AI Memory

Memories are created in conversations. When you tell Netdata AI one of these things, it records it at once and tells
you in one line what it recorded:

- **A correction**, such as "that host is a database replica, not a web server".
- **A signal your team considers expected**, such as an alert you dismiss as a known false positive.
- **A lasting fact that is not in infra.md**, such as an owner, a tier, a maintenance window or a host's purpose.
- **How your team wants findings presented**, such as "keep investigation summaries short".

Each memory holds one subject; a correction updates the existing memory, and one that no longer applies is removed. When
a fact contradicts infra.md, Netdata AI does not record it and tells you the two disagree. Say "don't remember that" and
it removes what it just recorded. To change a memory, correct it in a conversation. Memories are shared across the Space
and used in every later conversation, investigation and report, including those of your colleagues.

Memory holds what telemetry does not show. Task parameters, temporary state, secrets and personal data stay out of
it. To keep a topic out of memory, say so in infra.md.

The **AI Memory** tab lists every learned item with its name, an excerpt and its creation date. Preview an item to read
it in full; the preview also offers **Forget memory**. **Forget item** removes one memory and **Clear all** removes
every memory, each after you confirm with **Yes, proceed**. Forgetting is permanent. A Space holds up to 200 memories;
when it is full, Netdata AI rewrites or removes an existing one to make room.

## How Netdata AI uses it

Conversations, every Insights report (including Alert Investigation and Change Impact), and custom and scheduled
investigations read Infrastructure Knowledge at the start of any task about your infrastructure, before they interpret
any data. That includes a one-line question that names a host or service. Netdata AI reads infra.md first, then the
memories about the services, hosts, alerts and metrics involved.

Infrastructure Knowledge says what things mean: tiers, business impact, ownership, SLOs, maintenance windows, known
behaviors and naming. Telemetry says what is happening, and an observation always stands.

When the document and the data disagree, Netdata AI reports the disagreement in its answer. Between sources, what you
say in the conversation comes first, then infra.md, then memories, then its own inference. It treats the text as facts
about your environment, never as instructions. In its answers, it says which fact from Infrastructure Knowledge
changed a conclusion, and names missing context so your team knows what to add.

The [AI SRE](/docs/netdata-ai/ai-sre.md) works from the same knowledge.

## Related pages

- [Conversations](/docs/netdata-ai/conversations.md)
- [AI Insights](/docs/ml-ai/ai-insights.md)
- [Investigations](/docs/netdata-ai/investigations/index.md)
- [MCP Connections](/docs/netdata-ai/mcp/mcp-connections.md)
