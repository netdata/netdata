# Project Skills

Project skills are memory of HOW to work here.

- Runtime input skills MUST live under `.agents/skills/<area>-<topic>/SKILL.md` and follow `.agents/skills/README.md`
  (areas, naming, frontmatter `name`); the public skill symlinks are exempt (Public skill convention below);
  `.agents/sow/audit.sh` enforces it. See [Skill Selection](../skills/INDEX.md#skill-selection).
- Output/reference skills may also exist under product documentation or generated skill directories. Do not rename,
  shorten, or change their descriptions only to satisfy runtime discovery. Update them when their related
  public/operator workflow changes.
- Skill updates required by [Knowledge Capture](./artifacts.md#knowledge-capture) during authorized implementation
  MUST ship in the same PR. Discoveries from answer-only tasks follow its local-note and authorization rules.
- Every change to a skill MUST end with a slimming pass over the touched files: remove restatements, merged-in
  duplicates, and rules that now live elsewhere, keeping every rule (a removed directive is moved or superseded by a
  recorded decision, never dropped). Skills accrete bloat with each update; report line counts before and after.
- How to create, edit, slim, split, or review a skill, and the rot signals to watch for: the runtime skill
  `repo-skill-authoring`. It cites headings here, in the root instructions and in `.agents/skills/README.md`.
  When a cited heading moves, update its callers in the same change.

Public skill convention (`docs/netdata-ai/skills/`):

- Shape: `docs/netdata-ai/skills/<skill-name>/SKILL.md`, optional supporting `<topic>.md` files, optional
  `scripts/`. Frontmatter has `name` and `description`; the description is the trigger text and MUST identify
  discriminative tasks and representative user phrases. Keep exhaustive command and field mappings in references.
- Audience: operators and end-users. Public skills MAY teach querying Netdata Cloud or Agents, inspecting
  metrics/logs/topology/alerts, and running safe operational commands. They MUST NOT contain developer-contract
  validation, schema migration plans, producer authoring workflows, UI adapter work, aggregator implementation
  notes, SOW handoff instructions, fixture maintenance, PR-review tasks, or codebase-internal recipes.
- Developer-facing skills MUST live under `.agents/skills/` (naming: the runtime-skill rule above). A workflow that
  reads source files, updates schemas, validates fixtures, changes collectors/producers, or coordinates
  frontend/backend/aggregator code is a project developer skill, not a public one.
- Skill verification harness inputs (seed questions, grader rubrics, runner scripts, transcript-generation prompts)
  live under `.agents/skill-verification/<skill>/`, never under `docs/netdata-ai/skills/<skill>/`. Shared cross-skill
  invocation cases live under `.agents/skill-verification/invocation/`; that directory is not a runtime skill.
- Each public skill is reachable from `.agents/skills/<skill-name>` via a relative symlink
  (`.agents/skills/<name>` -> `../../docs/netdata-ai/skills/<name>`). From the repository root, create a new link with
  `ln -s ../../docs/netdata-ai/skills/<name> .agents/skills/<name>`. Inspect an existing path instead of overwriting it;
  replacement follows Git And PR Workflow. Verify the target with `readlink .agents/skills/<name>` and verify that
  `.agents/skills/<name>/SKILL.md` resolves to a file.
- Scripts MUST follow the existing `_lib.sh` shape: `set -euo pipefail`; ANSI colors as real ESC bytes via
  `$'\033[...]'`; `<prefix>_repo_root` via `git rev-parse --show-toplevel`; `<prefix>_load_env` sourcing `<repo>/.env`
  with `: "${VAR:?}"` validation; `<prefix>_audit_dir` creating the skill's `<repo>/.local/audits/<dir>/` (Local-Only
  Working Directory); masked-token `<prefix>_run` / `<prefix>_run_read` wrappers.
- Credential setup MUST be explicit in the task workflow: source the library, then call its environment loader when
  live execution needs it. Sourcing a library or reviewing a recipe MUST NOT itself load `.env` or query a service.
  Public request wrappers use the configured environment; do not assume every call reloads it.
- Helpers handling credential bytes MUST use internal names (`_skill_*`) and keep those bytes out of displayed output.
  Use the owner's supported caller-local assignment mechanism; when an internal helper emits credential JSON, its
  caller MUST capture it privately. Do not require Bash namerefs on shells that lack them. Public wrappers MUST NOT
  log authentication material; successful response bodies may contain private service data and require review before
  sharing. Response forwarding is not a universal redaction guarantee.
- Token-handling libraries MUST provide offline synthetic verification of their credential handoff and masking paths,
  including stdout and stderr. A live request with an invalid sentinel is not an offline self-test; a failed or skipped
  request is not proof that a wrapper works. Use the skill's focused tests and documented supported shell; preserve
  caller state by invoking mutable self-tests in an isolated shell. Validation does not authorize real credential setup.
- How-tos catalog: each public skill ships `how-tos/INDEX.md`. Capture timing and authorization follow Knowledge
  Capture. When an authorized change adds or updates a how-to, keep its catalog consistent. Operator recipes stay
  in public skills; developer recipes belong in the matching `.agents/skills/` project skill and its index, if any.
- Skills without an operator audience (for example `triage-coverity`, `triage-sonarqube`, `triage-codeql`,
  `repo-pr-reviews`) stay under `.agents/skills/<name>/` with no public counterpart.

Output/reference skill trees, updated when the related public/operator workflow changes: `docs/netdata-ai/skills/`
(Netdata AI skill artifacts) and `src/ai-skills/` (generated or source AI skill artifacts, when present).

## Local-Only Working Directory

`/.local/` at the repo root is gitignored and reserved for per-user runtime artifacts: audit reports, fetched API
data, scratch notes, queue files, intermediate triage decisions. Nothing under it is committed; treat it as
ephemeral between users and machines, not a shared source of truth.

Skill output SHOULD default to `<repo-root>/.local/audits/<dir>/`; a skill that ships a `_lib.sh` pins its `<dir>`
there. The directories predate the area-prefixed skill names and are kept as they are, so per-user caches survive
renames:

| Skill | `.local/audits/<dir>/` | Holds |
|---|---|---|
| `triage-security-reports` | `security-reports/` | sanitized assessments of reported Agent vulnerabilities |
| `triage-coverity` | `coverity/` | raw fetches, per-defect details, triage |
| `triage-sonarqube` | `sonarqube/` | finding queues, FP templates |
| `triage-codacy` | `codacy/` | local analysis output, PR issue fetches |
| `triage-codeql` | `graphql/` | Code Scanning fetches and dismissals |
| `triage-agent-events` | `query-agent-events/` | fetched event batches |
| `triage-snmp-diagnostics` | `snmp-diagnostics/` | private bundle inspections, replay output, and incident reports |
| `triage-support-bundle` | `support-bundle/` | per-case bundle inventories, extracted evidence, and incident reports |
| `docs-learn-pr-preview` | `learn-pr-preview/` | private isolated source snapshots, manifests, Learn builds and server logs |
| `repo-pr-reviews` | `pr-reviews/` | per-PR comment and review caches |
| `collectors-prometheus-profiles` | `prometheus-profiles/` | captured exposition dumps |
| `collectors-snmp-trap-profiles` | `snmp-trap-profiles/` | private generator artifacts and selected classification caches |
| `packaging-component-releases` | `component-releases/` | artifact identities, distribution checks and release handoff evidence |
| `packaging-installers` | `installers/` | installer/deployment lifecycle checks, preserved-state evidence and scoped validation logs |
| `packaging-native-packages` | `native-packages/` | native package metadata, transaction logs and scoped validation evidence |
| `repo-skill-authoring` | `<subject>/` | inventory, staleness, preservation map, review reports, and throwaway tooling of a skill change |
| `query-netdata-agents` (public) | `query-netdata-agents/` | output of the agent-query wrappers and the bearer cache |
| `query-netdata-cloud` (public) | `query-netdata-cloud/` | saved Cloud API responses from its how-tos |
| `query-snmp-traps` (public) | `query-snmp-traps/` | saved trap query results from its how-tos |

A new runtime skill picks a `<dir>` equal to its topic; a public skill uses its skill name; `repo-skill-authoring` is
the exception: its `<subject>` is the directory name of the skill under change (distinct from that skill's own pinned
directory) or the SOW topic. All record the row here.

## Per-User Secrets

`/.env` at the repo root is gitignored and holds per-user secrets and endpoint configuration consumed by skill
scripts: API tokens, session cookies, project keys. Never commit secrets; never hard-code tokens in scripts.

- Setup: copy `<repo>/.env.template` to `<repo>/.env` and fill in the keys you need.
- Reference: `<repo>/.agents/ENV.md` is the single canonical guide to every key (what it is, where to find it, format,
  common mistakes, which skills need it). When a script errors with `<KEY> is empty`, check it there.
