# Chart Template Authoring

## Scope

The `charts.yaml` of a go.d V2 collector is the source of truth for what operators see: contexts, dimensions,
families, ordering and chart labels. This file owns how to write a new or reworked template. A V1-to-V2 migration
preserves everything listed under "What Must Stay Stable" in `src/go/plugin/go.d/docs/migrate-v1-to-v2.md` and uses
these rules only where that document leaves a choice. Prometheus chart profiles use the same template keys under their
own rules (`.agents/skills/collectors-prometheus-profiles/SKILL.md`).

Owners this file relies on:

| Fact | Owner |
|---|---|
| Template format, defaults, inheritance, selectors | `src/go/plugin/framework/charttpl/README.md`, `src/go/plugin/framework/charttpl/defaults.go` |
| Runtime chart creation, lifecycle, label promotion | `src/go/plugin/framework/chartengine/README.md` |
| Required top-level keys, instrument choice, wiring | `src/go/plugin/go.d/docs/how-to-write-a-collector.md#metrics-and-charts` |
| Metric model and family design | `docs/NIDL-Framework.md` |
| Runtime contracts for algorithm, aggregation, identity | `./SKILL.md#metrics-and-charts`, `./SKILL.md#chart-label-identity` |
| Artifact drift checks | `src/go/plugin/go.d/pkg/collecttest/artifacts.go` |

Before the template: decide what is measured and what each value means
(`.agents/skills/collectors-go-design/SKILL.md#measurement-truth-table`), bound cardinality
(`.agents/skills/collectors-authoring/collector-practices.md#110-cardinality-discipline`), and choose instance
identity (`./SKILL.md#chart-label-identity`). A template built at runtime follows the same rules
(`./SKILL.md#metrics-and-charts`).

Terms: a *section* is a top-level family segment (a root group with a `family`, or a child of a transparent root);
a *leaf* is the innermost family that holds charts.

## Contexts

- **One namespace, set once.** Set the collector's context root once as the spec-level `context_namespace` next to
  `version: v1`; group namespaces only append segments below it (`redfish` -> `drive` -> `nvme` -> `busy_time`).
  Only the spec-level value prefixes autogen contexts (`src/go/plugin/framework/charttpl/README.md`), so per-group
  copies of the root leave unmatched metrics outside the namespace, and a missing root lets a group named after
  another collector emit into that collector's contexts. Use a root other than the module name only when the
  collector deliberately shares one with a sibling collector. A collector that reproduces an OS host's native contexts
  (Shared Contexts) has no single root: it omits the spec-level value and sets one per group.
- **Derived ids.** Omit chart `id`; chartengine derives it from the composed context with dots replaced by
  underscores (`src/go/plugin/framework/chartengine/compiler.go`). An existing collector whose
  ids differ from the derived value keeps them; V1-to-V2 migrations follow
  `src/go/plugin/go.d/docs/migrate-v1-to-v2.md#chart-and-dimension-ids` instead.
- **One chart per context.** The exception is a context whose instances are identified by different labels, such as
  drives with and without a WWN: repeat the chart in the same group with other `instances` and nothing else changed,
  and give each series the identity labels of only one of them. `collecttest.ChartTemplateCharts` rejects any other
  repeat. Exemplar: `src/go/plugin/go.d/collector/megacli/charts.yaml`.
- **What is a contract.** Contexts, chart ids, dimension names and instance labels are public. Metric names in the
  store and family paths are internal or display metadata and MAY be renamed when a V2 template is reworked; a
  migration follows the compatibility requirements and ID exception in its guide.

## Say Only What Differs From The Framework

- A template MUST NOT restate a framework default; readers take every key as a deliberate deviation. The defaults
  and their owners:
  - `lifecycle`: `src/go/plugin/framework/charttpl/README.md#lifecycle` owns omission versus disabled expiry;
    deviate only for observed churn (`./SKILL.md#chart-label-identity`), or to disable expiry for a metric that
    successful cycles leave out by design, such as a measurement withheld as too uncertain, which the default would
    retire after five of them.
  - chart `type`: `defaultChartType` in `src/go/plugin/framework/charttpl/defaults.go`.
  - `algorithm`: resolved from the runtime metric kind (`./SKILL.md#metrics-and-charts`).
  - `id`: derived from the composed context.
  - `priority`: the engine default (`chartengine.Priority`); see Ordering for the one allowed explicit use.
  - `label_promotion`: omitted means automatic intersection.
- Put `instances` defaults on the section most leaves share and override only the leaves that differ.
- Titles are copied verbatim into `metadata.yaml` as the metric description; write them as operator-facing titles.

## Families Are Operator Navigation

- **Model.** How to choose sections and leaves, how fine a leaf may be, and what `Overview` holds are owned by
  `docs/NIDL-Framework.md#step-2-organize-into-families`.
- **Composition.** Family segments join with `/` (`composeFamily` in `src/go/plugin/framework/chartengine/compiler.go`).
  All charts of one job share one wire type (`TypeID` in `src/go/plugin/framework/jobruntime/job_v2.go`), so they form
  one family tree: two groups with the same composed path are the same node, and a bare family equal to a section name
  becomes part of that section. The dashboard renders the `/`-separated path as a tree; that rendering is not owned
  by this repository.
- **Measurement versus status.** When a physical thing has both a resource-status leaf and a readings leaf, the leaf
  names MUST say which is which (`Fans` for fan resource status, `Rotational Speed Readings` for the RPM readings).
- **Cross-domain groups.** A group that mixes domains (a control loop with thermal and power measures) gets its own
  section rather than a place in `Overview` or in either domain.

## Ordering

- Ordering is optional. When the alphabetical order of section names is not the order operators should meet them,
  set `chart_defaults.priority` on top-level sections only. Set nothing below a section and never per chart.
- Start from the engine default (`chartengine.Priority`, also `collectorapi.Priority`) and step sections so one can
  be inserted later; the C-plugin ranges of `src/collectors/all.h` do not apply to go.d. The first section MAY state
  the default explicitly as the anchor of the ladder; that is the documented reset value, not a restated default.
- Inside a section, charts with equal priority follow their names in the dashboard (dashboard behavior, not owned by
  this repository), so leaf and chart names carry the order. Per-chart priorities encode file order and break on
  every insertion.

## Statesets

- **Inferred dimensions.** A stateset dimension is a bare selector with no `name`; chartengine creates one dimension
  per declared state. Enumerate states only when the chart needs a semantic order or different names; the state label
  key is the metric name, so the selector is `<metric>{<metric>="<state>"}` (`src/go/pkg/metrix/reader_flatten.go`).
- **Compiler rule.** chartengine infers dimension names only for selectors it can name at runtime: histogram
  buckets (`le`), summary quantiles (`quantile`), metrics whose name ends in `_bucket`, `_state`, `_status` or
  `_mode`, and metrics whose last dot-segment is exactly `state`, `status` or `mode`
  (`supportsRuntimeInferredDimension` in `src/go/plugin/framework/chartengine/compiler.go`; `chartengine.Compile`
  returns an error otherwise). Name stateset metrics with one of the state suffixes.
- **Order.** Dimensions with a literal `name` keep their declared order and come first; inferred and
  `name_from_label` dimensions follow sorted by name
  (`orderedDimensionNames` and `lessDynamicDimension` in `src/go/plugin/framework/chartengine/planner_lifecycle.go`).
  An ordered vocabulary (`ok, warning, critical`) therefore renders alphabetically when inferred. Prefer inference and
  accept that order; keep explicit names only where the band order carries meaning the operator reads.
- **Shape.** A one-hot stateset SHOULD be `type: stacked`, so the active state reads as the filled band; collectors
  that already ship stateset charts as `line` are not required to change.
- **Not a stateset.** A chart whose dimensions are separate gauges (one metric per severity, counting conditions)
  keeps explicit dimension names.

## Histograms

- **Scope.** A chart over a `metrix` histogram selects its flattened bucket series, so the group `metrics:` list names
  `<name>_bucket`, not `<name>`; validation rejects the selector otherwise. `<name>_count` and `<name>_sum` stay
  uncharted unless the template enables autogen.
- **Type.** Declare `type: heatmap`. chartengine forces it at runtime (`./SKILL.md#metrics-and-charts`), but the
  metadata cross-check compares `chart_type` with the template's type. Exemplar:
  `src/go/plugin/go.d/collector/ping/charts.yaml`.

## Values

- Set the float flag on the instrument with `metrix.WithFloat` (`src/go/pkg/metrix/options.go`).
  `src/go/plugin/framework/chartengine/matcher.go` also enables it for `avg` aggregation or `options.float`.
  See `src/go/plugin/framework/charttpl/README.md` for when to force it in the template.
- Test incremental counters across restarts and target switches. In `src/database/rrdset-collection.c`,
  `RRD_ALGORITHM_INCREMENTAL` can interpret an integer decrease as wraparound. A float counter treats a
  decrease as zero, but switching to a higher total still produces a false increase. For a process counter,
  consider subtracting the first reading of each run and emitting a float counter. See `collectSchedulers` in
  `src/go/plugin/go.d/collector/mssql/collect_load.go`.
- Multiplier, divisor and `hidden` are presentation and stay in the template.
- Aggregation and algorithm overrides follow `./SKILL.md#metrics-and-charts`.

## Chart Variables

- Declare a chart variable only for an alert that reads it as `$name` (a stock alert on a shared context, or the
  collector's own); format, binding and wire behavior are owned by
  `src/go/plugin/framework/charttpl/README.md#7-variables`.
- Feed it from a gauge written in the unit the alert expects that carries the chart's instance identity labels;
  variables are not scaled, and the reduction is the chart's `aggregation`.

## Labels

- **Decide at the source.** Attach a label to a metric only when an operator filters or groups charts by it
  (`manufacturer`, `model`), needs it to place the component (`slot`, `location`), or needs it to read a shared chart
  (`reading_type`, `reading_role`). Inventory and diagnostics belong in a Function, not on every chart.
- **Never re-add stamped labels.** A collector MUST NOT attach `_collect_job` (reserved, dropped if supplied and
  stamped by `src/go/plugin/framework/chartemit/`), `_collect_plugin` or `_collect_module`
  (added by the agent in `rrdset_update_permanent_labels`, `src/database/rrdset-index-id.c`). A label whose value
  always equals another label's value is dead.
- **Choose identity first.** Keep `instances.by_labels` and `instances.optional_by_labels` out of promotion lists.
  Required and present, nonblank optional labels already appear on the chart. Each participating key affects chart
  IDs and can split a chart into multiple instances (`./SKILL.md#chart-label-identity`).
- **Promote shared metadata.** Omit `label_promotion` for all eligible labels common to every contributor, list a
  strict subset to narrow it, or use `[]` for identity alone. Only identity can attach a flattened member label
  (`measure_field`, `le`, `quantile`, or a StateSet's state key). A chart of one MeasureSet field needs no override
  (`src/go/plugin/framework/chartengine/README.md#chart-label-intersection`).
- **Document the set.** `metadata.yaml` documents the attached labels per scope
  (`.agents/skills/collectors-metadata-yaml/metrics.md`). Export the key lists from the collector and tie them to the
  code and the documentation with tests (`measurement.ResourceLabelKeys` and `TestMetadataDocumentsChartLabels` in
  `src/go/plugin/go.d/collector/redfish/` show the shape).

## Shared Contexts

- A collector MUST NOT emit contexts owned by the Agent host's collectors (`system.*`, definitions under
  `src/collectors/common-contexts/`) unless its data describes the host the Agent runs on. A job that polls a remote
  target (a BMC, a device, a cloud API) publishes under its own namespace; node placement is the vnode's job
  (`./go-v2-host-scope.md`). The one-namespace rule above makes this checkable in one line.
- Exception: a collector whose generated vnode stands for a whole remote OS host MAY emit that OS's native contexts,
  so the stock alerts and dashboard sections apply (`src/go/plugin/wmi/collector/windows/`). It MUST match the
  native producer as the last bullet requires, families included except one the native code takes from an instance
  name (an interface or drive), which a template's static family cannot reproduce. A label the native code leaves
  out when its value is empty (often a `string_strdupz("")` that returns NULL) MUST be left out, not sent empty: the
  Agent stores an empty value as `[none]`. It MUST test that against the native source, set the vnode's `_os` label,
  and list its plugin's platform in `PLUGIN_PLATFORMS` (`integrations/health_alerts.py`).
- Only templates reach shared contexts: a stock `alarm` matches a chart id or name (`health_prototype_matches_rrdset`
  in `src/health/health_prototypes.c`), and a V2 chart's id is `<job>.<id>`, so an alarm never attaches. An alarm the
  shared context needs becomes a template, as `system_reboot_detection` in `src/health/health.d/reboot.conf` did.
- A remote-target collector MAY reuse another collector's contexts for the same measurement of the same target, so
  that collector's stock alerts apply: `wmi` publishes its host's ping as the go.d ping collector's `ping.host_*`.
- Reusing a shared context requires the same units, dimension names and states and equivalent labels as the other
  producers: the agent merges title, family, units, type and priority of every instance of a context into one
  definition (`rrdcontext_merge_with` in `src/database/contexts/rrdcontext-context.c`), and the model requires
  identical dimensions across instances (`docs/NIDL-Framework.md`).

## Tests

- **Validate.** `collecttest.AssertChartTemplateSchema` (`src/go/plugin/go.d/pkg/collecttest/chart_template_schema.go`),
  then `charttpl.DecodeYAML` and `chartengine.Compile`. Native sets validate through `chartengine.NewTemplateSet`;
  follow `src/go/plugin/framework/chartengine/README.md#named-active-template-sets` for runtime membership changes.
- **Cross-check artifacts.** `collecttest.AssertMetadataDocumentsChartTemplate`,
  `collecttest.AssertHealthAlertsTargetChartTemplate` and `collecttest.AssertHealthAlertsMatchMetadata`
  (`src/go/plugin/go.d/pkg/collecttest/artifacts.go`) compare metadata.yaml, health.d and the template with each other.
  The `...With` variants take `HealthAlertsCheck`, which narrows a shared health.d file by context prefix (and, for the
  metadata comparison, selects the module by `meta.id`). `AssertMetadataDocumentsChartTemplate` compares stateset
  dimensions in declared order, not rendered order, and skips dimensions named only at runtime (`name_from_label`,
  histogram buckets, summary quantiles); compare those with the dimensions a plan of the live store creates
  (exemplar: `src/go/plugin/go.d/collector/ping/collector_test.go`). `AssertHealthAlertsMatchMetadata` requires each
  alert's target, unit and lookup dimensions to be documented, and the variables of `calc`, `warn` and `crit` to be
  documented dimensions, built-ins, alert names, qualified references or, with `HealthAlertsCheck.ChartTemplate`, chart
  variables the template declares on the alert's chart. Page alert tables are derived, not checked
  (`.agents/skills/collectors-metadata-yaml/alerts-and-meta.md`, section 1).
- **Never restate an artifact.** A test that names one of the template's own contexts, dimension lists or families,
  pins the number of charts or dimensions the template produces, or pins an alert's thresholds, lookup, cadence or
  recipients, restates what the artifact said when it was written and MUST NOT exist; health.d owns alert policy.
  Derive chart and dimension expectations from a plan of the live template and store instead. Upstream alert rules
  with a recorded mapping are an independent oracle, not a restatement. A V1 parity golden is one only while a
  migration is in development: it and its comparison test leave before the migration merges, and `charts.yaml` is the
  source of truth afterwards (`src/go/plugin/go.d/docs/migrate-v1-to-v2.md#parity-during-development`). A collector
  that builds its templates in Go has no such artifact: a regenerable snapshot of its chart output (`smartctl`
  `TestCollector_ChartSnapshot`) is the reviewed record instead.
- **V1 collectors.** `collecttest.V1ChartsByContext` presents V1 charts (a static list or the templates the collector
  instantiates) as the V1 renderer sends them, so the same metadata checks apply through
  `collecttest.CheckMetadataMetricsMatchCharts`. See `src/go/plugin/go.d/collector/ethtool/artifacts_test.go`.
- **Coverage.** `collecttest.AssertChartCoverage` (`src/go/plugin/go.d/pkg/collecttest/chart_coverage.go`) derives the
  expected charts, dimensions and chart variables from the live static or native provider and store, per host scope; do
  not add `RequiredContexts` that repeat it.
- **Chart plans.** `collecttest.NewChartEngine` loads the collector's static template and `collecttest.CollectPlan` runs
  one successful cycle and returns its committed plan (`src/go/plugin/go.d/pkg/collecttest/chartplan.go`). Use them
  instead of a collector-local copy; pass the same engine to consecutive calls for lifecycle tests.
- **Lifecycle.** Chart coverage creates a fresh planner per call. Expiry/recovery tests MUST reuse a planner across
  successful missing-data cycles beyond the configured expiry and metric-store retention, then verify retirement
  or retained gaps and recovery through plan actions or emitted protocol.
- **Refactor proof.** To show a template change alters nothing, a throwaway local test writes every metric definition
  once into a store, builds the plan with `chartengine.New`, `Engine.LoadYAML` and `Engine.PreparePlan`, and diffs the
  plan actions before and after, normalizing only the field the change was meant to affect. No shipped helper does
  this.

## Review Checklist

- One spec-level `context_namespace` (none for an OS-host vnode under Shared Contexts); every context starts with the
  collector's root; no explicit `id` equal to the context with dots replaced by underscores; no restated default.
- Families read as operator navigation; sections carry the only priorities, if any.
- Statesets use inferred dimensions unless order or naming needs explicit ones; state metrics carry a state suffix.
- Labels attached at the source are the documented set; no stamped labels re-added.
- No host-owned contexts from a remote-target collector, except an OS-host vnode under Shared Contexts.
- Go tests validate and cross-check artifacts; none restates template or alert content.
