# Skill Selection

Apply skill selection to implementation, investigation and read-only review, including work exempt from a SOW.

- Select skills by the requested operation and affected contract, using the grouped index and frontmatter
  descriptions. Read each applicable entry, then expand its routed references for the task. A matching subject word
  alone does not select every authoring, querying and triage workflow for that subject.
- For a review, load the domain contracts needed to assess the change even when an entry describes them as authoring
  guidance. Use them as review criteria; an implementation procedure is not a request to perform it. Review-only
  work retains the exemptions and limits in [SOW classification](../instructions/sow.md#when-a-sow-is-required).
- A reviewer lens changes evidence emphasis and reference depth, not the applicability of correctness contracts.
  Do not maintain duplicate domain rules for separate lenses. If relevance is uncertain, inspect the candidate entry
  and decide from the changed behavior and reachable dependencies; do not load every supporting file by default.
- Load required shared invariants and prerequisites before specialized guidance. Domain task routers determine which
  contracts apply; a reviewer MAY follow another reference when evidence exposes a relevant dependency. Skill text
  is a source map, not proof that a claim is current: verify affected claims at their owners.
- Loading a skill does not authorize its writes, credential setup, deployments, generation, commits or remote
  operations. For read-only review, consult existing design and validation evidence and report concrete gaps;
  do not create implementation artifacts merely because the authoring workflow requests them. Existing user
  authorization for the actual task still applies.

For review strategy and stopping, see [Review](../instructions/review.md#review). Give specialists the operation,
scope, approved contracts, skill paths and sections, and available evidence so they can select depth.
The main agent remains responsible for coverage of the affected deliverable; a specialist need not repeat it all.

## Skills Index

Find runtime entries under `.agents/skills/` by area. [Areas](./README.md#areas) defines how to add one. Each skill's
frontmatter description is the authoritative trigger.

### Collectors

Start with `collectors-authoring`.

- `collectors-authoring`: authoring, modifying or reviewing collectors across plugin families; shared identity,
  missing-data, lifecycle, cost and cardinality contracts, then selective framework/domain routes
- `collectors-go-design`: go.d collector/discoverer contract design and review, plus `config_schema.json` forms;
  selective product, operator-surface, identity, state/mutation and design-evidence guidance
- `collectors-go-framework-v2`: implementing, migrating or reviewing a go.d V2 collector; `CollectorV2`,
  `metrix.CollectorStore`, `ChartTemplateYAML`/`charts.yaml` authoring (defaults, families, ordering, statesets,
  labels), `charttpl`, `chartengine`, V2 host scopes, V2 tests
- `collectors-metadata-yaml`: what every collector `metadata.yaml` field says and how it reads: overview,
  permissions, auto-detection (including service discovery), limits and cost, prerequisites, option rows, examples,
  the known-errors troubleshooting catalog, metrics scopes, alerts, identity and keywords; a page that reads as a
  wall of text or claims something false
- `collectors-prometheus-profiles`: creating, reviewing, validating, proving, iterating, or installing Prometheus
  chart profiles; exporter dashboard design, selector/relabel/fallback policy, coverage and cardinality, stock proof
  artifacts, live verification, the authoring scripts
- `collectors-snmp-profiles`: authoring/review of SNMP profiles, typed rows, ddsnmp parsing and profile-format docs;
  requires MIB `MAX-ACCESS`/`ACCESS` checks and index-derived extraction for `not-accessible` INDEX objects
- `collectors-snmp-trap-profiles`: authoring/review of trap profiles and `metrics:`/`charts:` rules, the trap
  `profile-format.md`, the generator `src/go/cmd/snmptrapprofilegen` (shipped as `snmp-trap-profile-gen`), stock
  pack regeneration and compression, category/severity taxonomy changes
- Also relevant: `integrations-lifecycle` (the pipeline that turns `metadata.yaml` into pages) and
  `health-alert-authoring` (alerts on a collector's contexts).
- Also relevant: `triage-snmp-diagnostics` (offline SNMP evidence investigations).
- Also relevant: `packaging-native-packages` when adding or changing a separately packaged collector.

### Integrations

- `integrations-lifecycle`: implementation/review of metadata validation and integrations pipeline; `integrations/`
  generators, templates, generated outputs, `COLLECTORS.md`/`SECRETS.md`/`SERVICE-DISCOVERY.md`; ibm.d
  `contexts.yaml` and the NPM catalog generator; the collector-consistency rule
- Also relevant: `collectors-metadata-yaml` (what the fields say) and `docs-learn-site-structure` (where the
  generated pages land).

### Health

- `health-alert-authoring`: authoring, adapting, or reviewing health alerts and templates in
  `src/health/health.d/*.conf`; lookup/calc/warn/crit, lifecycle, routing, health-config tests

### Topology

- `topology-authoring`: creating, changing or reviewing a topology producer (`topology:network-connections`,
  `topology:streaming`, `topology:snmp`, vSphere, `topology:cato_networks`, `topology:tracing`, or a new one) and
  its `netdata.topology.v1` payload: actors, links, evidence, correlation rules, presentation, modals, overlays,
  validation, and the aggregator contract a producer relies on

### Tests

- `tests-query-corpus`: running, extending or reviewing `tests/query-corpus/`; fixtures, oracles, red/green cases for
  query-engine bugs, formatter byte-pins, validating a fix branch
- `tests-promql-conformance`: qualifying the PromQL frontend, evaluator, C interface, statistics and same-input
  compatibility under the contained Rust library; running, extending or refreshing its conformance harness

### Packaging

- `packaging-component-releases`: component and paired Agent/runtime release workflows, native coverage, managed
  archive signing and promotion, platform qualification and SRE review handoff
- `packaging-installers`: kickstart, source installer, updater, Docker deployment, the Windows MSI and shared service
  lifecycle; installation/update validation and routing for the Agent image's Docker base and builder inputs
- `packaging-native-packages`: native DEB/RPM distro support, package-builder images, CPack component dependencies,
  account creation, transaction ordering, and installed ownership
- `packaging-static-installer`: building, testing, reviewing or troubleshooting the static self-extracting installer
  (`netdata-<arch>-latest.gz.run`) under `packaging/makeself/`, including the static builder image and build cache

### Docs

- `docs-learn-site-structure`: changing, reviewing or troubleshooting docs publication on `learn.netdata.cloud`;
  `docs/.map/map.yaml`, its schema and `validate_map_schema.py`; why a Learn page is missing or wrong; ingest exit
  codes; MDX escape rules; redirects; the PR gate here (`check-markdown.yml`) and what runs after a docs PR merges
  (`trigger-learn-update.yml`, then the learn `ingest.yml`); Netlify deploy
- `docs-learn-pr-preview`: only when the user explicitly asks to build, preview, or validate `learn.netdata.cloud`
  locally from a PR or docs branch; loads `docs-learn-site-structure` first
- Also relevant: `integrations-lifecycle` (generated integration pages are published on Learn).

### Triage

- `triage-security-reports`: assess a reported Agent vulnerability and weigh remediation against user regressions
- `triage-support-bundle`: offline investigation of a `netdata-support-bundle` archive - one host, one moment;
  alerts, missing data and collector failures, crashes, resource use, retention, streaming, cloud claiming,
  dashboard reachability, permissions, install and update, containers, Windows; the artifact map and what each
  absence means, the evidence limits, and `scripts/bundle-summary.sh`. Not SNMP evidence, not fleet-wide crash
  clustering, not live queries
- `triage-snmp-diagnostics`: offline SNMP evidence investigations and diagnostics-tool/interpretation reviews
  with `src/go/tools/snmp-diagnostics`;
  topology devices/links, metrics, BGP, licensing, slow collection, discovery and lifecycle failures; `list`,
  `validate`, `summary`, `inspect-device`, `inspect-link`, and `replay`. Not live queries, traps, or
  collector/profile authoring
- `triage-coverity`: Coverity Scan defect triage
- `triage-sonarqube`: inspect/review SonarCloud findings and helpers, or apply authorized selected-finding decisions;
  family and project-policy actions require scope covering all affected findings/projects
- `triage-codeql`: GitHub Code Scanning / CodeQL triage
- `triage-codacy`: inspect or review Codacy findings/helpers, run local analysis, or fetch PR issues; supplied
  evidence needs no live fetch. Write actions require user authorization and applicable project tracking.
- `triage-agent-events`: investigating crashes, panics, or fatals across the fleet via the agent-events namespace;
  `AE_*` fields; 23h dedup; journal multi-value `selections` filters. Bug-investigation tool, not generic logs
- Also relevant: `repo-pr-reviews` (pulls SonarCloud findings for a PR).

### Repo

- `repo-pr-reviews`: focused PR-comment inspection or complete PR triage; addressing findings when authorized
- `repo-mirror-sources`: read-only inspection of Netdata-org source checkouts at `${NETDATA_REPOS_DIR}`;
  authorized mirror setup/sync, `--repo` scoping, and maintenance limits
- `repo-skill-authoring`: creating, amending, restructuring or reviewing skills; selective authoring rules and owner
  references, bounded amendments, preservation evidence for restructures, read-only review and rot checks

## Public Skills

Canonical under `docs/netdata-ai/skills/<name>/`, symlinked at `.agents/skills/<name>`.

- `query-netdata-cloud`: querying the Netdata Cloud REST API: metrics, logs (systemd-journal), alerts, generic Functions
  on a node
- `query-netdata-agents`: querying Agents directly on port 19999, including auto-minting per-agent bearer tokens from a
  Cloud token
- `query-snmp-traps`: SNMP trap logs via Cloud or Agent: entries, severities, categories, senders, dedup summaries,
  `TRAP_*` fields, `TRAP_JSON` searches
