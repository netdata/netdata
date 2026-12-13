# SOW System

Keep the initialization marker in the root `AGENTS.md` unchanged. The project Statement of Work (SOW) system is
self-contained. Normal SOW work MUST NOT depend on global instructions, skills, templates or scripts. Use the root
`AGENTS.md`, these project instructions, the local SOW, project-local specs and project-local skills.

## Storage Model

SOWs and specs are local-only working memory, never committed:

- SOW working files live under `.agents/sow/q/**`, specs under `.agents/sow/specs/**`. Both are gitignored
  (`/.agents/sow/q`, `/.agents/sow/specs`) and MUST NOT be committed to any branch. Specs may be re-introduced to
  git later, reorganized, as a deliberate decision; until then treat them as local memory.
- Committed framework files: `.agents/sow/SOW.template.md`, `.agents/sow/audit.sh`, `.agents/sow/scan-sensitive.sh`,
  `.agents/sow/worktree-link.sh`.
- Durable knowledge needed for the approved deliverable belongs in project skills, docs, code, and tests (and specs
  once re-introduced), not solely in the SOW body. Other discoveries follow Knowledge Capture.
- Queues under `.agents/sow/q/`. Move the file as its state changes; a queue move is normal lifecycle, not deletion.

  | Queue | Meaning | Status values inside |
  |---|---|---|
  | `pending/` | not started: no gate, no branch | `planning` stubs |
  | `current/` | in flight; a paused SOW stays here | `planning`, `ready`, `in-progress`, `paused` |
  | `done/` | finished | `completed` |

- The legacy `active/` queue is retired. `worktree-link.sh` moves its files into `current/` without checking status.
  After migration, move any files with `Status: completed` from `current/` to `done/` without overwriting existing files.
- Deletion guard: assistants MUST NOT remove a SOW working file from the local checkout (`rm`, patch delete hunks,
  editor deletes, or any equivalent) unless the user explicitly asks to discard it. A completed SOW MAY stay in
  `done/` as local history or be deleted at the user's request. Never delete one without the user asking.
- Worktrees and setup: SOW working memory is per-developer, not per-worktree. Run `.agents/sow/worktree-link.sh`:
  - once on a fresh clone (it creates the queues), after creating a git worktree, and after updating an old checkout
    to this model;
  - in the origin checkout it creates the queues, folds legacy top-level queue dirs into `q/`, and folds a leftover
    `q/active/` into `current/`;
  - in a linked worktree it first moves worktree-local `q/`, `specs/`, and `.local/` content into the origin, then
    symlinks `.agents/sow/q`, `.agents/sow/specs`, `.local`, and `.env` to the origin checkout (a worktree that
    already has its own real `.env` keeps it);
  - it is idempotent, never loses data on a name collision, re-points a symlink whose origin moved, and refuses to run
    in a worktree whose origin checkout is not yet on this model (it prints how to update it).
- Legitimate local SOW files require no commit-for-handoff or remove-before-merge step. The CI guard described under
  Enforcement rejects working files that were accidentally committed; it does not require deleting local memory.

## When A SOW Is Required

Read-only investigation, explanation, and review require no implementation SOW or branch unless the user requests
tracking. They MAY save local evidence and sanitized notes under
[Knowledge Capture](./artifacts.md#knowledge-capture). They MUST NOT change source,
tracked documentation, Git state, or remote state without separate authorization. When changes are authorized,
classify those changes below before implementation; a request for review alone does not authorize fixes.

Create or reuse a SOW for non-trivial changes:

- feature work; bug fixes with behavioral impact; refactors; migrations; regressions;
- documentation or content changes with product/business impact; spec hygiene; project skill changes;
- process changes; collector changes; packaging, install, or deployment changes;
- PR review iteration or static analysis triage that changes source, docs, or project policy;
- any intended change with unclear risk.

Trivial work needs no SOW: typo fixes; formatting-only changes; mechanical renames with no behavior change; simple
low-risk search/replace (still grep the old token to confirm no call site is missed).

Default on doubt applies to intended changes: unresolved risk means non-trivial, not that read-only analysis itself
requires an implementation gate.

## Required First Checks

Before non-trivial work:

1. Read the in-flight SOWs under `.agents/sow/q/current/` and `pending/`. Discover other in-flight work through
   open PRs and issues, not through `master`.
2. Read relevant specs under `.agents/sow/specs/`.
3. Use [Skill Selection](../skills/INDEX.md#skill-selection) to load applicable skills.
4. Inspect code, docs, tests, and existing project instructions as ground truth.
5. For non-trivial work the goal and plan are user-owned: see
   [Plan Before Non-Trivial Work](./planning.md#plan-before-non-trivial-work).

## SOW Lifecycle

- Create new SOWs from `.agents/sow/SOW.template.md` (project-local; MAY be customized). The template is the schema
  of a SOW: its `##` headings carry `<!-- sow:... -->` tags saying which SOW kinds require each section (explained at
  the top of the template), and `audit.sh` derives its structural check from them, so adding or renaming a section
  needs no audit change. Two field labels are additionally pinned in `audit.sh` (`Sensitive data handling plan:`,
  `Sensitive data gate:`); renaming either in the template means updating `audit.sh` in the same change. The audit
  checks presence only; every required section MUST still be filled. Create the file in
  `pending/` when the work is queued but not started, or directly in `current/` when starting now; move it from
  `pending/` to `current/` when you begin filling the Pre-Implementation Gate.
- Filename: `SOW-YYYYMMDD-{slug}.md`, creation date plus descriptive slug. There is no sequential counter because it
  cannot be allocated safely across parallel branches.
- State lives in the file's `Status:` field:
  - `planning`: analysis or decisions incomplete; implementation blocked.
  - `ready`: Pre-Implementation Gate complete and, where the goal-approval round applies, goal and plan approved;
    implementation can start.
  - `in-progress`: implementation underway. Set it with the first implementation-file change.
  - `paused`: intentionally stopped; may resume on the branch.
  - `completed`: required review and validation complete, durable memory transferred. The successful terminal status.
- Content hygiene: an active SOW is a current-state handoff, not an append-only transcript.
  - When a plan, assumption, or decision is superseded, replace it with the current truth. Keep prior history only
    when it explains a current constraint, approval, or rejected alternative.
  - Preserve user approvals, durable evidence, and material checkpoints; consolidate repeated review rounds and
    remove duplicated analysis.
  - The execution log SHOULD record state transitions, deviations, and validation results. It SHOULD NOT reproduce
    the conversation or every review nit.
  - Before completion, prune stale history and verify another contributor can determine the current target,
    remaining work, decisions, and evidence without reconstructing chronology.
- One SOW at a time: several SOWs MAY be in flight in `current/`, but a branch executes one SOW at a time and never
  executes multiple SOWs as one batch. If work overlaps, coordinate through the open PRs and issues, merge or
  consolidate branches before implementation, or split into separate SOWs and complete one before starting the next.
- Progress reports and Re-evaluation checkpoints are not stop points. Once a SOW is in progress with its approval
  recorded, continue until it is delivered, failed with evidence, blocked on a real user decision or approval, or
  superseded by newer user instructions.
- Completion of a standalone or step SOW, when the authorized deliverable is complete and any changes are ready to
  merge (umbrellas: see "Umbrella And Step SOWs"):
  1. Finish authorized implementation, documentation capture under Knowledge Capture, required review and validation,
     and follow-up mapping. Record [review evidence](./review.md#review) under Validation.
  2. Transfer durable knowledge needed for the approved deliverable into project skills, docs, code, and tests (and
     specs once re-introduced). Document reusable discoveries from implementation under Knowledge Capture. Discoveries
     from tracked answer-only work MAY remain sanitized local notes without authorizing guide edits. The SOW MUST NOT
     be the sole record of a delivered project contract.
  3. Set `Status: completed` and move the file to `.agents/sow/q/done/` (unless the user asks to discard it).

## Umbrella And Step SOWs

Staged delivery uses one umbrella SOW plus one SOW per step (each step a mergeable deliverable).

- Naming: umbrella `SOW-YYYYMMDD-<family>-umbrella.md`; steps `SOW-YYYYMMDD-<family>-NN-<step>.md` with a two-digit
  ordinal. All files of one initiative share the `<family>` slug; each keeps its own creation date.
- Links by filename, never by queue path (paths go stale when files move). Each step records
  `Umbrella: SOW-YYYYMMDD-<family>-umbrella` in Requirements. The umbrella keeps a `## Steps` table: ordinal, step
  SOW filename, status, PR.
- Content split: the umbrella's Pre-Implementation Gate holds the full clean end state, the decomposition (as its
  implementation plan), and the open decisions; its `## Implications And Decisions` holds every user decision; its `##
  Steps` section holds the step table and the cross-step follow-up mapping. An umbrella does not need the Workflow
  Friction, Validation, or Artifact Maintenance Gate sections (the schema does not require them for umbrellas): its
  gate's `Validation plan:` and `Artifact impact plan:` describe what the steps will do, and friction is recorded in the
  step SOWs. A step holds its own gate and Validation and cites umbrella decisions by number. A step whose end state is
  fixed by the approved decomposition needs no new approval round.
- Placement and status: the umbrella moves to `current/` when you begin filling its gate and stays there until the last
  step completes. Its status follows the normal ladder: `planning` until the decomposition is approved (its gate
  `ready`), `ready` once approved with no step in flight yet, `in-progress` while any step is in flight, and `completed`
  once the last step is complete and the cross-step follow-up mapping in `## Steps` is resolved; then move it to
  `.agents/sow/q/done/`. `paused` on an umbrella means the initiative itself is parked, not "waiting on steps". Steps
  follow the normal queue rules; the assistant updates the umbrella's `## Steps` table whenever a step changes status or
  gains a PR.
- One SOW at a time applies to steps. The umbrella is never executed and does not count.

## Pre-Implementation Gate

For non-trivial work, implementation MUST NOT begin until the SOW's `## Pre-Implementation Gate` section records
`Gate status: ready` and the SOW's top-level `Status:` is `ready` or `in-progress`.
The `Gate status:` line takes only `blocked` (gate incomplete),
`ready`, or `needs-user-decision` (blocked on a user-owned fork); it is a different key from the SOW `Status:` so the
two are never confused. Before changing implementation files, or before continuing an existing SOW that lacks the
section, fill the gate. Gate `ready` additionally requires the goal/plan approval of "Plan Before Non-Trivial Work"
where that round applies. Trivial changes and read-only work retain the exemptions under "When A SOW Is Required".

The gate MUST fill every field of the template's `## Pre-Implementation Gate` section (the template is the SOW schema,
see "SOW Lifecycle"; field semantics live in its placeholders). Placeholders such as `TBD`, `N/A`, or "to be checked
later" are invalid unless the SOW explains why the item truly does not apply. If the gate exposes an unknown that
investigation cannot resolve, stop and ask the user before implementation.

## Git Worktrees

Assistants MUST NOT create git worktrees on their own. Create one only when the user explicitly asks for it or
approves it, then run `.agents/sow/worktree-link.sh` (see Storage Model).

## Git And PR Workflow

- Work on a branch per SOW created off local `master`; never commit to `master` directly.
- Stage only the specific files you changed. Never `git add -A`: the working copy holds untracked files that MUST
  NOT be committed.
- Never `git checkout <file>`, `git reset`, delete files, or rewrite history without explicit user approval. Undo a
  change by editing it out, not by checking the file out.
- Local commits: authorization to implement includes local commits unless the user asks to leave changes uncommitted.
  Commit coherent, validated implementation before any independent review, and completed, validated review fixes as
  follow-up commits. Keep unfinished or unvalidated work uncommitted.
- Pushes, squashing and other history rewrites still require explicit user authorization.
- Commit messages and PR bodies describe the change. A PR body links the follow-up issues tracked from its SOW.

## Local SOW Parking

- Users MAY keep private paused, abandoned, or not-yet-public SOW drafts under `<repo-root>/.local/sow/`. It is
  gitignored and outside the project SOW lifecycle. Use it to preserve work locally without creating a public or
  team-visible GitHub issue yet.
- Parked SOWs are private memory only: not durable project memory, not visible to other contributors, and not
  acceptable as the only tracking for work that must coordinate a team, block a merge, or survive across machines.
- Eligibility for private deferred-work tracking and the required user acceptance are defined under Followup
  Discipline. Local discovery notes follow Knowledge Capture and are not approval to defer in-scope work.
- Active implementation work still MUST use the `.agents/sow/q/` queues.

## Followup Discipline

"Deferred" is not a terminal outcome. Before a SOW can close, every valid deferred item MUST be implemented,
explicitly rejected as not worth doing with evidence, or tracked as follows:

- Use a GitHub issue linked from the SOW or PR unless the private-tracking exception below applies.
- In-scope remainders, merge dependencies, and work needed for team coordination MUST have a GitHub issue linked
  from the SOW or PR. Tracking does not replace the user approval required to deliver a partial clean end state.
- Genuinely independent personal/local work MAY use a parked SOW under `<repo-root>/.local/sow/` only when the user
  explicitly accepts private tracking and the item does not block merge, require team coordination, or need to
  survive across machines. Record that acceptance, the reason, and the path in the active SOW.
- A local discovery note from Knowledge Capture preserves an observation; it is not an accepted implementation
  commitment or permission to defer a coupled item. Triage it under these rules if it becomes a deferred work item.

Pre-close, search the SOW for `defer|later|follow-up|future|TODO|pending` and map every hit to implemented,
rejected, or tracked.

## Regressions

A regression is broken behavior discovered after a SOW's work merged, where the original claimed outcome is no
longer true. Completed SOWs are not on `master`, so a regression is new work:

1. Open a new local SOW under `.agents/sow/q/current/`.
2. In `## Requirements`, link the prior work: `Regresses: PR #NNNNN`, plus any known commit, spec, issue, or test
   evidence.
3. Run the normal Pre-Implementation Gate and Validation.
4. Update the relevant spec, skill, doc, code, or test so durable memory reflects current reality.

Do not resurrect or mutate a prior SOW.

## Validation Gate

A SOW cannot be completed until every field of the template sections required for its kind holds evidence (tag
legend at the top of the template): for a standalone or step SOW, `## Validation` and `## Artifact Maintenance Gate`;
for an umbrella, every step completed and the cross-step follow-up mapping in `## Steps` resolved. The template is the
authoritative list of what Validation records; the semantics of each field live in its placeholder. Generic "N/A" is
invalid.

## Artifact Maintenance Gate

Every standalone or step SOW close MUST record, per durable artifact class, what was updated or the evidence-backed
reason no update was needed (an umbrella records nothing here: its gate's `Artifact impact plan:` covers the initiative
and each step's Artifact Maintenance Gate records the actual updates):

- `AGENTS.md` and its linked instructions cover workflow, responsibilities, framework and project rules.
- Runtime project skills: every non-symlink directory under `.agents/skills/` (`<area>-<topic>/SKILL.md` and its
  topic files) and `.agents/skills/README.md`, HOW to work here.
- Specs: `.agents/sow/specs/`, WHAT the project does.
- End-user/operator docs: README, docs site, runbooks, published guides, help text, other human-facing docs.
- End-user/operator skills: output/reference skills copied or consumed outside normal repo work.
- SOW lifecycle: local-only SOW under `.agents/sow/q/`, durable memory transferred, deferred work tracked as GitHub
  issues or explicitly accepted private tracking per Followup Discipline, regressions handled as new linked SOWs.

This is an assistant responsibility. If a SOW changes behavior, docs, specs, commands, schemas, defaults, workflows,
examples, or operating procedure, the assistant MUST update every affected artifact in the same SOW or record the
evidence-backed reason it is unaffected.

## Enforcement

- `.agents/sow/audit.sh`: local consistency audit for SOW rules, the local-only queue/spec layout, framework files,
  the skills layout, `mktemp` templates, and sensitive data. `.agents/sow/scan-sensitive.sh` is the shared scanner
  it and CI use. Hard failures:
  - the marker line under "SOW System"; the exact CRITICAL sensitive-data sentence; legacy `SOW-NNNN` references;
    relocated spec paths; missing or untracked framework files; a `q/` or `specs/` path that is not gitignored;
  - a tracked root-to-directory `AGENTS.md` chain exceeding the default 32 KiB project limit, or a broken
    instruction heading link. Keep task details in linked references so nested instructions fit too.
  - a `current/` SOW with a missing or invalid `Status:`; a committed SOW or spec working file;
  - skills: no area table under `## Areas` in `.agents/skills/README.md`; a skill directory that lacks `SKILL.md`, is
    not named `<area>-<topic>` with a listed area, or whose frontmatter `name` differs from its directory; a public
    skill symlink that does not point into `docs/netdata-ai/skills/` or does not resolve; a skill directory missing
    from `.agents/skills/INDEX.md`, or an index entry with no directory.
  - failed reference scan, missing `.agents/skills/` path in tracked files, missing relative `../` path in a skill
    file, or skill citation with a missing file or heading (GitHub slug).
  - a `mktemp` template in a tracked `.agents/` or `docs/netdata-ai/` file that continues after its run of X's
    (BSD/macOS `mktemp` randomizes only trailing X's, so the name never changes and concurrent runs collide);
  - a sensitive-data hit in the committed durable artifacts it scans (`AGENTS.md`, `CLAUDE.md`, `GEMINI.md`,
    `.agents/ENV.md`, `.agents/instructions/**`, the framework files, `.agents/skills/**`,
    `.agents/skill-verification/**`).
  Advisory: in-flight SOW files under `q/current/` are checked for the template's required sections for their kind,
  the `Sensitive data handling plan:` label in every SOW, and `Sensitive data gate:` in non-umbrella SOWs; a missing
  section or label there is a warning. It does not scan SOW working files or specs for secrets.
- `.github/workflows/sow.yml` rejects pull requests that commit SOW working files or specs: anything tracked under
  `.agents/sow/q/**`, `.agents/sow/specs/**`, or a legacy top-level `.agents/sow/{active,pending,current,done}/`.
  A hit means a file was force-added and MUST be removed before merge. It also scans changed instruction, skill, and
  framework files, including canonical public skills under `docs/netdata-ai/skills/**`, for raw sensitive data.
- These checks are guards, not substitutes for the Validation Gate. The assistant still owns the scoped knowledge
  transfer required by SOW Lifecycle before merge.
