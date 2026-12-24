# Migrating go.d Collectors From V1 To V2

Requirement language follows the root `AGENTS.md` definitions.

This guide is for migrating an existing go.d collector from framework V1 to framework V2. It is not the starting point
for a new collector; use `src/go/plugin/go.d/docs/how-to-write-a-collector.md` for new work.

V1 collectors are public integrations. A migration MUST preserve contexts, dimension names and the other contracts
listed below. Chart IDs and dimension IDs MAY adopt the V2 naming model under "Chart And Dimension IDs"; this does not
require a separate breaking-change approval.

## Core Rule

A V1-to-V2 migration is compatibility work first. The clean end state is a V2 collector that behaves like the old
collector from the user's point of view, with the required compatibility contracts preserved and collection moved to
`collectorapi.CollectorV2` and `metrix.CollectorStore`.

Do not combine a compatibility migration with new enrichment, new topology, new host scopes, config expansion, chart
redesign, or framework changes unless that work is required for the migration itself. If the migration reveals useful
new work, split it into a later batch.

## Before Writing Code

Create a compatibility manifest before implementation. The manifest can live in the active TODO or SOW. It MUST cover:

1. Module identity.
   - collector directory;
   - module name;
   - chart-template `context_namespace` and any group context namespaces;
   - `go.d.conf` toggle;
   - stock job config path;
   - service-discovery rules, if any, including `src/go/plugin/go.d/config/go.d/sd/` and
     `src/go/plugin/go.d/discovery/sdext/` references.
2. Registration and lifecycle.
   - current `collectorapi.Register` entry;
   - `Defaults`;
   - `Init`, `Check`, `Collect`, and `Cleanup` behavior;
   - any `Once`, reconnect, cache, or retry behavior.
3. Config contract.
   - YAML and JSON keys;
   - defaults;
   - validation;
   - `config_schema.json`;
   - stock `.conf`;
   - DYNCFG behavior.
4. Metric/chart contract.
   - old and new chart IDs (record changes; equality is not required);
   - contexts;
   - old and new dimension IDs, and preserved dimension names;
   - algorithms;
   - units;
   - title, family, type, priority, multiplier, divisor, hidden, and float flags;
   - labels;
   - chart variables (`Vars`): names, value sources and the alerts reading them; see `Chart Variables`;
   - dynamic chart/instance generation rules;
   - chart lifecycle and obsoletion timing.
5. Integration artifacts.
   - `metadata.yaml`;
   - health alerts;
   - generated integration page and README symlink;
   - `COLLECTORS.md` / plugin README entries when affected;
   - service-discovery docs such as `SERVICE-DISCOVERY.md`, when affected;
   - secrets docs such as `SECRETS.md`, when affected.
6. Tests and fixtures.
   - existing tests to preserve;
   - missing contract tests to add before or during migration;
   - real fixture coverage.

## What Must Change

A V2 migration MUST replace the V1 collection path:

- registration uses `CreateV2`;
- the collector implements `collectorapi.CollectorV2`;
- `New()` creates `metrix.NewCollectorStore()`;
- the collector stores `metrix.CollectorStore`;
- `Configuration()` preserves existing config return behavior;
- `VirtualNode()` preserves existing vnode behavior when the V1 collector has one;
- `MetricStore()` returns the store;
- `ChartTemplateYAML()` returns embedded `charts.yaml`; the static provider workflow below remains recommended
  for compatibility migrations. Runtime membership changes may instead use the native provider under
  `src/go/plugin/framework/chartengine/README.md#named-active-template-sets`;
- V1 chart `Vars` become chart-template `variables` under `Chart Variables`;
- `Collect(ctx)` returns `error` and writes observations to `metrix`;
- the completed migration removes the V1 `Collect() map[string]int64` output path and any runtime bridge from V1 maps
  into V2 `metrix`.
- the completed migration removes `Charts()` and runtime `collectorapi.Charts` mutation from the production collection
  path.

Use `src/go/plugin/framework/collectorapi/collector.go` as the source of truth for the interface.

## Parity During Development

Temporary V1 logic can be useful while developing the migration. For example, tests can compare V1 map output against V2
`metrix` observations after mapping both sides through the V1 chart manifest and any V2 chart-identity tooling that
exists for the migration.

Do not invent an unreviewed local snapshot format when the comparison needs compiled chart identity that the framework
does not expose. If the migration needs reusable chart-identity comparison helpers, treat that as a
framework/test-helper prerequisite and follow `src/go/plugin/framework/docs/changing-framework-code.md` before relying
on it.

That parity bridge is a development tool only. It MUST NOT remain in the final migrated collector runtime path. A
finished migration that runs as V1-to-bridge-to-V2 is not a clean end state.

Runtime path means any code reachable from `Init(ctx)`, `Check(ctx)`, `Collect(ctx)`, or `Cleanup(ctx)` during normal
execution. V1 collection logic MUST NOT remain reachable from that runtime path, regardless of function names or return
types.

The parity test and its V1 golden (the frozen V1 output it compares against) prove the migration during development.
They and any V1-only test helpers MUST be removed before the migration merges. Afterwards `charts.yaml` is the source
of truth: kept tests prove collector behavior and MUST NOT restate the template
(`.agents/skills/collectors-go-framework-v2/chart-template.md`, "Never restate an artifact"). A collector that builds
its templates in Go has no `charts.yaml` diff to review, so it SHOULD turn the V1 golden into a snapshot of its current
chart output that a test flag regenerates; a chart change then shows as a snapshot diff in review (`smartctl`
`TestCollector_ChartSnapshot`). Record each intended difference from V1 in the compatibility manifest and the PR
description, not in a kept test. Before finishing, audit imports and prove no non-test file imports the old V1 path or
parity bridge.

From `src/go`, run an import audit for the migrated collector:

```bash
go list -deps -test=false ./plugin/go.d/collector/<collector>/... |
  rg 'pkg/stm|plugin/go\.d/pkg/oldmetrix'
rg -n 'Collect\(.*map\[string\]int64|map\[string\]int64|collectorapi\.Charts|func .*Charts\(' \
  plugin/go.d/collector/<collector> -g '*.go'
```

The dependency command MUST return no runtime dependencies on old V1-only helpers such as `stm`, `oldmetrix`, or any
collector-local parity bridge package. The source grep MUST NOT find a remaining runtime V1 map output, runtime
`collectorapi.Charts` mutation, or `Charts()` path. If the old path is hard to identify, delete the temporary bridge and
build/test the collector; the final runtime must still compile without it.

## What Must Stay Stable

Unless the user approves a breaking change, the migration MUST preserve:

- module name and job identity;
- config field names and defaults;
- chart contexts;
- dimension names;
- dimension algorithms;
- chart title, family, type, priority, units, multiplier, divisor, hidden, and float flags;
- chart variable semantics used by health alerts;
- health alert lookups;
- metadata metric descriptions and units;
- source metadata content that drives generated integration docs;
- service-discovery behavior;
- vnode behavior;
- user-facing lifecycle behavior.

### Chart Priority And First Sample

When a V1 chart leaves `Priority` unset, test a job with an explicit `priority` as well as the default. V1 starts
numbering those charts at the job priority. V2 uses the template priority or the engine default (70000) and ignores
the job override. Record any difference in the compatibility manifest and obtain approval before changing behavior.

If every V1 chart uses `StoreFirst`, set `StoreFirst: true` on the V2 `collectorapi.Creator`. This applies to every
collector chart. See [First-sample storage](../../framework/jobruntime/README.md#first-sample-storage).

### Chart And Dimension IDs

- Chart IDs and dimension IDs MAY change to the normal V2 representation. Preserve chart contexts and dimension names;
  do not add framework features or collector-local compatibility code solely to retain V1 IDs.
- Distinguish V1 internal metric keys from emitted IDs. The V1 renderer uses `dim.Name` as the wire ID when nonempty,
  otherwise `dim.ID` (`jobruntime/job_v1_render.go`). For example, internal ID `cert_depth0_expiry` with name `expiry`
  already emits wire ID/name `expiry`; V2 preserves both by using dimension name `expiry`.
- V2 uses the dimension name as both its wire ID and display name. Preserve the name V1 emitted: `dim.Name`, or
  `dim.ID` when `dim.Name` was empty, because V1 then emitted the ID itself. A `dim.ID` that V1 never emitted is an
  internal map key with no compatibility requirement.
- Prefer derived chart IDs and instance labels. Record representative old/new IDs in the migration manifest and
  report the change; preserving contexts/names does not promise continuity for ID-addressed history or consumers.
- Charts with instance labels render as the base chart ID plus `_` and the sanitized label values, so two base IDs
  collide when one starts with the other followed by `_`: base `load` for UPS `usage_x` and base `load_usage` for
  UPS `x` both render `load_usage_x`. Choose base IDs where none starts with another followed by `_`. Test such
  entities together and assert that each has every expected context: chart coverage alone misses a route that lost
  the collision.
- Check whether a V2 chart can reuse a different entity's V1 ID across an upgrade. The Agent looks up existing charts
  by `type.id` (`src/database/rrdset-index-id.c`). Moving the username from the start to the end of a chart ID can
  make V1 user `user_traffic_vpn` and V2 user `vpn_user_traffic` both produce `user_traffic_vpn_user_traffic`.
  Compare the rendered IDs with the old naming pattern, and avoid the overlap or record why such names do not occur.
- Check distinct values of a single instance label too. For example, PgBouncer aliases `app.one` and `app_one`
  both produce the suffix `_app_one` (`chartengine/identity.go`). The store retains both series, but the planner
  combines their values in one chart. Compare coexisting instances against V1 and record any accepted loss of
  separation in the manifest and the collector's documented limits.
- Check the labels the Agent stores as well as the IDs in the chart plan. For example, escaping a dot as `%2E`
  gives BIND views `office.lan` and `office_2Elan` distinct IDs, but the Agent replaces `%` with `_` in label
  values. Both views then appear as `office_2Elan` in filters. When encoding an identity, check the escape marker,
  literal occurrences of that marker, and long common prefixes against `rrdlabels_sanitize_value` in
  `src/libnetdata/sanitizers/sanitizers-labels.c` and the length limit in `src/database/rrdlabels.h`.
- Search for literal and dynamically constructed references to the old IDs. Update affected in-repository consumers,
  examples and tests to use the new IDs or preserved contexts/names. Alert behavior and measurement semantics MUST
  remain compatible; this permission does not authorize dropping an alert dependency.
- If the user specifically requires literal ID continuity, investigate support and resolve any framework prerequisite
  before implementation. Do not silently substitute the normal V2 ID policy for that request.

If an existing collector has an accidental bug or inconsistent artifact, record it separately. Fix it in the migration
only when preserving the bug would make the V2 collector incorrect or untestable; otherwise split the fix into its own
tracked batch in the active TODO/SOW with owner-approved disposition. Do not close a migration with vague deferred
items.

## Implementation Shape

Prefer the same file ownership as new V2 collectors:

```text
collector.go          # registration, New, public lifecycle, MetricStore, ChartTemplateYAML
init.go               # Init helper methods when setup is non-trivial
config.go             # Config, defaults, validation
collect.go            # Collect orchestration
collect_<area>.go     # separate upstream operations when there are several
metrix.go             # typed instruments built once
write_metrics.go      # observations into metrix
charts.yaml           # V2 chart template
*_test.go             # focused, table-driven tests
```

Keep public lifecycle methods in `collector.go`. Helper methods can move into focused files when that makes ownership
clearer.

## Lifecycle Rules

- `Init(ctx)` MUST perform setup and validation only. It MUST NOT collect the full metric set just to initialize state.
- `Check(ctx)` SHOULD be a cheap probe when the upstream API supports one. If V1 used full collection for autodetection,
  preserve the user-visible result while making the V2 path as light as the source allows. If V1 discovers chart
  capabilities or labels during the probe, retain that information for the first scheduled collection. Test a reading
  that is present during detection and unavailable on the first poll.
- `Collect(ctx)` MUST write observations to `metrix` and return an error only when the cycle should abort. Fail-soft
  partial collection must be deliberate, tested, and logged without per-cycle spam.
- `Cleanup(ctx)` MUST preserve existing cleanup behavior and release any V2 Function or client resources added by the
  migration.

Test a completely failed first poll separately from a partial one. After a successful `Check`, V1 can publish
static chart definitions even when `Collect` returns no metrics. A V2 collection error aborts the cycle before
chart planning, so definitions wait for a successful cycle. A partial poll can still publish every static chart
with gaps for unavailable readings. For example, `vcsa` uses snapshot gauge measure sets with `NaN` for those
readings. Record any difference in chart creation timing in the compatibility manifest.

## Metrics And Charts

Use typed `metrix` instruments and `charts.yaml`.

- Prefer creating instruments once when the metric surface is stable. Some collectors intentionally build instruments in
  the collection path when the surface is dynamic; if you keep that pattern, record why it is still the clean V2 shape
  for that collector.
- Use `StateSet` for fixed one-active-state values.
- Use `Counter.ObserveTotal()` when the upstream value is a source counter.
- Put multipliers, divisors, hidden flags, float formatting, `instances`, and `label_promotion` in `charts.yaml`, not ad
  hoc runtime chart code.
- Preserve V1 dimension algorithms exactly unless the old algorithm was wrong and the user approves the change.
- For `percentage-of-absolute-row` and `percentage-of-incremental-row`, set the same chart-wide `algorithm` in V2.
  Send the original values or cumulative counters so the Agent keeps calculating the shares. If a V1 chart mixes
  algorithms and needs a percentage override for only some dimensions, resolve that difference with the user first.
- A native V2 histogram renders a heatmap with one incrementing range per upper bound. Its dimensions use the numeric
  bounds in the source unit (for example `0.1` for seconds) and `+Inf`. If this changes a V1 chart's presentation or
  dimension names, record the approved change in the compatibility manifest and the PR description (the `postgres`
  duration charts made this change). When the V1 chart type and bound names must be preserved, use a counter per
  range and declare the corresponding dimensions.

When adding labels during migration, verify they are bounded and do not alter chart identity unexpectedly. Labels that
improve filtering are acceptable only when they do not break existing chart/dimension contracts.

### Chart Variables

V1 `collectorapi.Chart.Vars` map to chart-template `variables`
(`src/go/plugin/framework/charttpl/README.md#7-variables`). Shipped health alerts read them, so the migration MUST keep
every variable an alert reads:

- **Name.** The V1 wire name (`Var.Name`, or `Var.ID` when the name is empty) becomes the variable `name` unchanged.
- **Value source.** The V1 map key becomes a gauge written every cycle and selected by the variable's `selector`. A
  per-instance variable's gauge carries the chart's instance identity labels, the way V1 formatted the chart's instance
  into the variable ID. A configuration value, such as a threshold, is also written as a gauge every cycle.
- **Unit.** Variables are sent unscaled, so the gauge is written in the unit the alert expects, as V1 collectors already
  wrote it into their maps.
- **Initial value.** V1 defines a new chart's variables with `Var.Value` (usually 0); V2 defines them as `nan` (unknown)
  until the first value arrives in the same or a later cycle. An alert that depends on the V1 initial value MUST be
  recorded in the compatibility manifest and decided with the user.
- **Missing values.** Both send nothing for a cycle without the value; the Agent keeps the last one.

For working examples, see the job thresholds in `whoisquery/charts.yaml` and the per-instance variables in
`postgres/charts.yaml` under `src/go/plugin/go.d/collector/`. When a stock alert reads a variable listed in
`integrations/health_alerts.py`, update its `CHART_VARIABLES` source path to the template. The integration tests
check that the template declares the variable on the alert's context.

### Obsoletion Timing

V1 collectors often obsolete dynamic charts immediately with `MarkRemove()` / `MarkNotCreated()`. V2 chart templates
expire unseen chart instances through `lifecycle.expire_after_cycles` and related chartengine policy. Exact immediate V1
timing is not always reproducible in V2.

For every V1 dynamic chart, record the old obsoletion timing and choose the V2 lifecycle policy deliberately. If the
timing changes, document the behavioral change and get approval when it affects alerts or user-visible chart lifetime.

### Dynamic IDs And Contexts

V1 collectors often build chart IDs with `fmt.Sprintf`. V2 templates derive contexts from `context_namespace`, group
context namespaces, and chart context leaves. V2 autogen also has `engine.autogen.max_type_id_len` behavior.

The migration MUST prove that contexts and dimension names match the old contract, including dynamically generated
instances. Chart and dimension IDs follow "Chart And Dimension IDs"; changed IDs alone are not a migration blocker.

Check whether V1 discovers instances before it finds any usable measurements. Test a valid report that identifies
a new instance but supplies no values: if V1 creates its charts, V2 publishes them too, with gaps, instead of failing
the poll. See `TestCollector_Collect` in the LVM collector.

## Config Rules

Migrations MUST keep existing YAML and JSON field names. Do not rename config keys to match new code style.

Do not add public config options as part of a migration unless they are required to preserve existing behavior. A
proposed config option MUST name the concrete operator decision it enables; "operators may want to tune it" is not
enough. Internal tuning SHOULD use constants. New user choices belong in a later feature batch with schema, stock
config, metadata, and docs updated together.

`autodetection_retry`, `update_every`, and `vnode` are job/runtime fields in many existing collectors. Preserve the
migrated collector's current YAML/JSON behavior and keep `config.go`, `config_schema.json`, stock config, and metadata
consistent. Do not copy another collector's schema treatment for these fields without checking current framework
expectations.

## Host Scopes, Functions, And Topology

Host scopes, Functions, and topology are product design choices, not automatic migration side effects.

- If the V1 collector already has vnode behavior, preserve it.
- If adding host scopes would be useful but is not required for compatibility, split it into a later product decision.
- If the collector exposes Functions, isolate Function code in a dedicated `<name>func/` package behind a narrow `Deps`
  interface. That interface MUST NOT expose, return, or embed `*Collector`.
- New topology producers MUST use `src/go/pkg/topology/v1` and validate against
  `src/plugins.d/FUNCTION_TOPOLOGY_SCHEMA.json`.

## Tests

Migration tests MUST prove compatibility and V2 behavior.

Current shared helpers can prove schema validation, template compilation, fixture chart coverage including chart
variables, and that alert expressions read only documented dimensions or template chart variables. They do not prove
full V1-to-V2 chart identity parity.

The non-negotiable minimum is alert-observable parity. The migration MUST prove that health alert `on:` contexts,
referenced dimensions, referenced variables, and dimension algorithms/units used by alerts still resolve after
migration, which the chart-template and health-alert checks below prove, and that the chart variables alerts read keep
their V1 values, which the [parity manifest](#parity-manifest-recipe) proves during development: a variable that
resolves but is written in another unit still breaks its alerts.

Compiled presentation compatibility is broader: title, family, type, priority, multiplier, divisor, hidden, float
flags, label promotion, and lifecycle policy. If existing exported helpers cannot observe those fields, either add a
framework `collecttest` helper under `src/go/plugin/framework/docs/changing-framework-code.md`, or record a manual
comparison recipe with exact fields and evidence. Do not claim exhaustive presentation compatibility without one of
those paths.

At minimum:

- config YAML/JSON serialization compatibility;
- `Init`, `Check`, `Collect`, and `Cleanup` lifecycle coverage;
- metric-store cycle behavior, including `BeginCycle`, successful commit, and abort on expected hard collection errors;
- alert-observable parity for chart contexts, dimension names, algorithms, units, and variables used by health
  alerts;
- chart template schema/decode/validate/compile coverage;
- chart coverage for fixture data expected to materialize all dimensions and chart variables;
- health alert compatibility when alerts exist: each alert `on:` context must exist in the compiled template, and every
  variable referenced by alert calculations must still be provided by a dimension, a template chart variable, or an
  approved alert change;
- generated integration artifact consistency when metadata changes;
- host-scope tests if scopes/vnodes are preserved or introduced.

`collecttest.AssertChartCoverage` is not a replacement for compatibility checks. It verifies that emitted series and
the template agree; it can still pass when both writer and template renamed a required context or dimension name.

Check the compiled fields listed above before claiming presentation compatibility. Compare contexts, dimension names,
values and instance labels independently of chart/dimension IDs. If the migration lacks evidence for a field, claim
only the compatibility actually proven; changed IDs permitted by this guide do not require literal identity parity.

Alert variables are checked by `collecttest.AssertHealthAlertsMatchMetadataWith` with
`HealthAlertsCheck{ChartTemplate: <charts.yaml>}`: every variable an alert's `calc`, `warn` or `crit` reads must be a
documented dimension, a built-in, an alert name, a qualified reference, or a variable the template declares on the
alert's chart. `collecttest.AssertChartCoverage` then proves the fixture sends every declared variable that has series.
Every V1 `Vars` entry an alert reads must still be supplied by a template variable or an approved alert change.

Prefer table-driven tests using `map[string]struct{}` keyed by case name when cases share setup and assertion shape.

### Parity manifest recipe

When compatibility checks need the compiled fields above and no shared helper observes them, this is a concrete form
of that "manual comparison recipe": prove context/dimension/value parity by rendering BOTH collectors into one manifest
shape, without depending on chart-ID string equality. It is a development proof: the golden and the comparison test
leave before the migration merges (see [Parity During Development](#parity-during-development)).

1. Freeze the V1 output as a golden manifest. For representative fixtures, run the V1 `Collect()` + `Charts()` and
   serialize, per chart: context, identifying labels, type, family, units, priority, per dimension the name,
   algorithm, and de-scaled value (the V1 `map[string]int64` value divided by the dimension `Div`), and per chart
   variable the name and value (the map value of its `Var.ID`). Keep the goldens under `testdata/` while the
   migration is in development.
2. Render the V2 path into the same shape. Load the collector's LIVE `ChartTemplateYAML()` into a real `chartengine`,
   run a cycle through the real `Collect()` and `metrix` store, plan against the store, and read the plan's
   create/update actions, including `UpdateChartAction.Variables`, into the same per-chart structure.
3. Compare structurally with a float tolerance. V1 truncates `value*Div` to `int64` while V2 stores the true float, so
   compare values within a tolerance (for example `1e-3`), not for exact equality. Assert that context, family, units,
   dimension names, dimension algorithms, and chart variable names and values match.

Match chart instances by context and their identifying labels, and dimensions by display name. Compare literal IDs
only when their continuity is an explicit migration requirement. Review ID-addressed examples and alert references,
including `src/health/REFERENCE.md`, and update affected references. A gap (NaN or absent value) MUST fail a comparison
expecting a measured value; never silently map it to 0.

The render MUST go through the collector's LIVE `ChartTemplateYAML()` and store, not a separately rebuilt template -- a
test that rebuilds the template can pass even when the shipped `ChartTemplateYAML()` is wrong.

## Validation

Run the narrowest commands that prove the changed contract. Typical migration validation includes:

```bash
cd src/go
go test -count=1 ./plugin/go.d/collector/<name>/...
go test -race -count=1 ./plugin/go.d/collector/<name>/...
timeout 15s go run ./cmd/godplugin -m <name> -d
```

For the load-verification command, success means the module is registered, a job starts, and the command keeps running
until the timeout stops it. Treat `unknown module`, `no jobs started`, config-load errors, or an immediate exit before
the timeout as failures. For when to pass `-c <config-dir>`, see
[Validate Locally](how-to-write-a-collector.md#validate-locally).

Also run framework or integration checks when the migration touches those contracts:

- chart template/framework changes: `go test -count=1 ./plugin/framework/charttpl ./plugin/framework/chartengine`
- `metrix` changes: `go test -count=1 ./pkg/metrix/...`
- runtime/framework changes: follow `src/go/plugin/framework/docs/changing-framework-code.md`
- metadata/generated docs: follow `.agents/skills/integrations-lifecycle/consistency.md`

Record exactly what ran. Full validation MUST NOT be claimed from a narrow command.

## Commit Shape

Prefer small coherent commits:

1. Add missing compatibility tests, if needed.
2. Move registration and collection path to V2.
3. Convert charts to `charts.yaml` while preserving contexts, dimension names and the other contracts in "What Must
   Stay Stable".
4. Update synchronized integration artifacts.
5. Once parity is proven, remove the V1 comparison test, its golden and any V1-only test helpers (a collector that
   builds its templates in Go turns the golden into a regenerable snapshot instead, see
   [Parity During Development](#parity-during-development)), and record the result and any intended differences in
   the PR description.
6. Add follow-up enrichment only in a separate batch.

If the migration requires a framework change, stop and follow `src/go/plugin/framework/docs/changing-framework-code.md`
before implementing collector-local glue.

## Anti-Patterns

- Rewriting contexts or dimension names only because the V2 template makes a new name easier.
- Blocking a normal migration or expanding framework scope solely to preserve V1 chart or dimension IDs.
- Adding labels, host scopes, topology, or Functions in the same commit as the compatibility migration without a product
  decision.
- Shipping a V1-to-bridge-to-V2 runtime path after the V2 store is in place.
- Merging a V1 comparison test or golden, or a test that pins chart or dimension counts taken from `charts.yaml`.
- Hiding framework gaps in collector-local helpers.
- Treating generated integration pages or README symlinks as authoring sources.
- Claiming compatibility without a manifest and tests.
