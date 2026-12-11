# Review

## Readiness

The main agent owns delegation, review timing, scope, lenses, depth and reviewer count within the user's directions
and the readiness assessment below. During development, assess the actual change, unresolved uncertainty and available
validation; phase boundaries, commits and SOW steps do not require subagents by themselves. Direct work and self-review
are appropriate when the affected behavior is well understood. Independent challenge is useful for consequential
design assumptions, complex interactions or material blind spots. Exploration MAY be delegated to keep bulky source
investigation out of the main context; return concise evidence and owner pointers, and verify consequential findings
without routinely repeating the entire exploration.

- Initial readiness: before first declaring work ready, the main agent MUST assess whether direct verification is
  sufficient or independent review would materially improve confidence. Consider plausible mistakes, consequences,
  interacting behavior, unfamiliar assumptions and validation gaps. Small documentation edits and straightforward,
  locally understandable changes MAY use self-review and appropriate validation. Independent review is REQUIRED when
  material uncertainty or consequential interactions remain. Diff size alone does not determine review depth.
- Earlier independent review by a human, another model or a GitHub bot MAY satisfy the review need where its actual
  coverage and assumptions remain valid and findings have been verified and addressed. An approval label alone does
  not establish adequate coverage. When independent review is required and needed coverage is missing, the main agent
  MUST assign a reviewer who did not implement the reviewed changes.

## Findings And Fixes

Review findings are leads until verified against the relevant design or shipped code and its contracts.

- A review request alone is read-only, under [SOW classification](./sow.md#when-a-sow-is-required). Fixes require
  implementation authorization.
- A shipping blocker MUST identify a production-reachable trigger, the violated contract or invariant, the
  concrete consequence, and supporting code or test evidence.
- Failing required build, test or behavioral validation, or an unmet explicit acceptance criterion, is also a shipping
  blocker, regardless of the reviewer's severity label. Report an analyzer-only quality-gate failure separately;
  its score does not establish a source defect or justify a change that fails the benefit test below.
- A review-driven source change MUST correct a verified defect, satisfy an explicit user/project contract, or deliver
  a concrete maintainability benefit. Name the benefit: simpler ownership, one shared invariant, fewer places that
  must change together, or clearer reasoning. A tool warning, severity label or improved score alone is not a benefit.
- Cosmetic nits, equivalent rewrites and style preferences without that benefit MUST be left unchanged. Give a brief
  disposition when reporting the review; do not manufacture follow-up work or extend the review to eliminate nits.
- Duplication findings MUST identify shared behavior or a maintenance problem that consolidation would improve.
  Similar tokens, standard boilerplate or repeated test setup alone are insufficient. Consolidate valid duplication
  when the result is easier to maintain; preserve the distinct cases, semantics and coverage.
- MUST NOT create artificial packages, interfaces, wrappers or other indirection solely to silence a reviewer or
  analyzer. Prefer an existing owner or a local helper when sharing has a real benefit; retain separate code when
  extraction would obscure ownership or add coupling. A failed tool gate does not authorize bypassing checks,
  weakening tests, changing analysis policy or marking remote findings resolved.
- An unreachable defensive scenario, optional refactor, style preference, or speculative future risk MUST NOT be
  promoted to a blocker. Reject it with evidence, or track it separately when it has independent value.
- Optional test expansion, documentation polish, and maintainability suggestions without a concrete current defect
  MUST NOT extend the review cycle by themselves.
- Reproduce a reviewer-reported bug as a FAILING automated regression test before fixing it when feasible. If
  automation is impractical, record why and use concrete observable evidence, such as an executable reproducer,
  build failure, hardware observation, or incorrect documented behavior. After the fix, rerun the same test or
  reproducer and confirm the failure no longer occurs. Record the passing result or non-reproduction evidence;
  if verification is unavailable or incomplete, record the gap instead of claiming success. Speculation alone is
  not reproduction.

## Coverage And Evidence

- Review coverage: choose a decision, coherent change or specific fix and include the context needed to trace its
  consequences. The main agent remains responsible for the whole affected deliverable; individual reviewers MAY
  assess narrower questions. Select correctness, compatibility, performance, security or other lenses when relevant,
  rather than assigning a fixed roster. Follow explicit user requests for reviewers and scope.
- Performance sensitivity depends on workload frequency, volume, cardinality, resource budgets and shared state,
  not merely the language or component name. Consider per-item costs, allocations, contention and unbounded growth
  where relevant, including infrequent paths with large inputs or shared locks. The main agent decides whether
  independent performance review or additional measurements would resolve a material uncertainty.
- Delegated reviewers MUST NOT edit files, perform operational actions or launch other agents; state these boundaries
  in the assignment. Supply the selected scope, relevant acceptance criteria, owner sources, validation and the SOW
  filename when present.
- Review evidence: the SOW's Validation section MUST record the chosen assessment approach and why it is sufficient,
  assessed commit or identified working-tree state, covered scope and interactions, findings and dispositions (or
  none), and remaining limitations. When independent review is used, also identify the reviewer; when reusing earlier
  review, explain why its coverage remains valid. Preserve relevant validation evidence alongside the assessment;
  for work without a SOW, include a brief assessment summary in the final report.
- Review checkpoints follow [Git And PR Workflow](./sow.md#git-and-pr-workflow). Focused review MAY compare commits
  without uncommitted changes. Choose scope by changed behavior and remaining uncertainty, regardless of Git status.

## Follow-Up Review And Stopping

- Follow-up review: assess each subsequent change against earlier review and validation, retaining evidence that
  still holds. A bounded correction MAY be verified directly; obtain focused independent review when the change
  introduces material risk or invalidates earlier assumptions. Repeat broader review only when changed assumptions,
  shared behavior, contracts or missing coverage invalidate the earlier assessment beyond the change. A new commit,
  bot finding, blocker label, review round or readiness declaration does not itself require another reviewer.
- Recurrence: when findings repeatedly cluster in one subsystem, investigate the shared cause or missing invariant
  rather than accumulating case fixes. Broaden investigation when the evidence warrants it; obtain user approval
  for remedies that change architecture, scope, public behavior or an approved design.
- Stop when no verified shipping blocker remains, material risks have been assessed, validation is complete and any
  review required by the risk assessment and applicable instructions is complete. Reviewer unanimity, exact readiness
  phrases and zero optional suggestions are NOT required. Nits alone MUST NOT keep a review cycle open.
