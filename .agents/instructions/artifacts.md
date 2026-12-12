# Durable Artifacts

## Requirement Language

This repository uses RFC-style requirement language. Durable AI-facing artifacts (instruction files, specs, skills)
SHOULD use these words when documenting enforceable rules:

- **MUST** / **REQUIRED**: mandatory. Violating work is not acceptable unless the user explicitly changes the
  requirement.
- **MUST NOT**: prohibited.
- **SHOULD** / **RECOMMENDED**: expected default. Deviate only with evidence and explain the trade-off.
- **MAY** / **OPTIONAL**: allowed, not required.

## Sensitive Data In Durable Artifacts

SOWs, specs, documentation, project skills, agent instructions, and code comments are durable artifacts. Treat them
as public even when they are local-only, unless a repository-specific policy explicitly says otherwise; no scanner
covers SOWs and specs, so redaction there is your responsibility.

The [root prohibition](../../AGENTS.md#sensitive-data-in-durable-artifacts) covers passwords, API keys, bearer tokens,
SNMP communities, private keys, connection strings with embedded credentials, session cookies, community member
names, customer names, customer identifiers, personal data, non-private IP addresses that can identify customers,
private endpoints, account IDs, and proprietary incident details.

Write only sanitized evidence:

- placeholders such as `[REDACTED_SECRET]`, `[CUSTOMER]`, `[ACCOUNT]`, `[PRIVATE_ENDPOINT]`;
- stable aliases such as `customer-a` only when the real mapping is not stored in the repository;
- file paths, line numbers, command names, schema fields, or error classes instead of the sensitive values;
- summarized logs and traces with minimal redacted snippets.

If sensitive data is required to continue, stop and ask the user for a secure handling path. If found in a durable
artifact, sanitize it before any commit. If already committed, tell the user and do not rewrite history without
explicit approval.

## Durable AI-Facing Artifact Formatting

Applies to `AGENTS.md`, specs, runtime project skills, public/operator skills, SOW templates, instruction bridge
files, and other docs written so future AI agents can execute repository rules correctly.

- Structure for retrieval: headings, short sections, labeled bullets, numbered procedures, so humans and agents find
  the exact rule quickly.
- No dense multi-rule paragraphs. A paragraph with several requirements, exceptions, or branches becomes bullets or
  a table.
- Tables only for matrices or comparisons with short cells. Bullets for rules, workflows, checklists, exceptions.
- Put RFC-style requirement words (`MUST`, `MUST NOT`, `SHOULD`, `MAY`) next to the action they govern. Do not hide
  mandatory behavior in explanatory prose.
- Prefer labeled bullets for operational guardrails (`Target`, `Exception handling`, `Validation`, `Failure mode`).
  A guardrail with several requirements is a labeled parent bullet with one requirement per sub-bullet.
- One durable idea per bullet. When a bullet needs several sentences, the first states the rule; the rest give
  evidence, rationale, or examples.
- Precision over brevity. Formatting is for readability, never for weakening contracts or removing evidence.
- Wrap markdown prose at ~120 columns (SHOULD), not 80. Code blocks, tables, and generated files keep their own
  formats. Keep reflow-only (whitespace) changes in separate commits from content changes.

## Open-Source Reference Evidence

When evidence in a SOW or a skill comes from another open-source repository, cite the upstream repository and the
checked commit, never the workstation path:

```text
owner/repo @ commit
relative/path/inside/repo:line
```

Resolve `owner/repo` from the repository remote, record the checked commit, keep paths relative to the upstream
root. Never write absolute paths into SOW or skill evidence.

## Specs

Specs record WHAT this project does (see [Storage Model](./sow.md#storage-model)). The source tree and public
documentation remain the primary ground truth, and specs capture durable decisions, cross-cutting rules, and area
contracts as they are worked. Durable contracts that must be shared with the team right now belong in project skills,
docs, code, and tests, not in specs.

- Layout stays flat until scale proves hierarchy is needed. Use `<domain>-<topic>.md`, one durable contract or
  cross-cutting rule per file, organized by contract ownership, not by repository path. Update
  `.agents/sow/specs/README.md` (a flat index; create it if missing) in the same change.
- Update specs when shipped work changes product behavior, public contracts, collector behavior, APIs and schemas,
  data formats, alerting semantics, packaging or deployment behavior, operational guarantees, or known edge cases.
- Specs describe current reality, not aspiration. If specs and code disagree, record the discrepancy in the active
  SOW and resolve or track it.

## Knowledge Capture

- Reusable findings supported by evidence and not already documented MUST be captured. Prefer improving an existing
  guide over creating a duplicate. Routine lookups, speculation, and one-off incident details do not require a recipe.
- For answer-only investigation or review, deliver the requested answer without starting documentation work. Record
  a reusable discovery in a sanitized local note under `<repo-root>/.local/audits/<subject>/followups.md`, using the
  existing skill audit directory when one applies. Include the finding, supporting evidence, and proposed owning
  guide. If no writable local workspace is available, include that sanitized follow-up in the response instead.
- Report reusable documentation discoveries briefly in the answer-only final response, with the proposed update.
  Obtain authorization before implementing those documentation changes; do not delay the requested answer while
  awaiting it. A local note does not replace notifying the user.
- During authorized implementation, assistants MUST update missing or outdated documentation for reusable,
  evidence-backed discoveries made while doing the work, even when the documentation is not required for the code
  change. This capture is part of the task and needs no separate authorization. Keep affected guides, skills, and
  catalogs consistent before completing the work; describe the updates in the final report.
- Documentation work arising from answer-only questions requires separate authorization. Documentation capture
  records observed behavior; it does not authorize additional implementation or new product contracts.
- Local notes are private evidence, not shared project contracts or automatic follow-up commitments. Accepted
  deferred work follows Followup Discipline. Git authorization follows "Git And PR Workflow"; these capture
  requirements do not authorize implementation or publication.
- Developer skills that give capture instructions MUST point to this section for timing and authorization.
- Public/operator skills MUST carry a self-contained operator-facing version because they can be used outside this
  checkout.
- Public/operator skill catalogs SHOULD point to their skill-local rule rather than repeat it.
- Preserve operator/developer audience boundaries.
