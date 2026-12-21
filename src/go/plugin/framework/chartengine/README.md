# chartengine

`chartengine` compiles chart templates and builds deterministic chart plans (`create`, `update`, `remove`) from `metrix.Reader` snapshots.

**Audience**: `CollectorV2` collector authors and framework contributors.

**See also**: [charttpl](/src/go/plugin/framework/charttpl/README.md) (template DSL),
[metrix](/src/go/pkg/metrix/README.md) (metrics storage and read API).

## Purpose

| Stage                 | Responsibility                                           |
|-----------------------|----------------------------------------------------------|
| `charttpl`            | Template decode/defaults/validation                      |
| `chartengine.Compile` | Build immutable program IR                               |
| `Engine.PreparePlan`  | Build an owned plan with explicit commit and abort       |
| `Engine.PrepareEmission` | Lend actions to JobV2 for synchronous serialization   |
| `chartemit.ApplyPlan` | Emit plan to Netdata wire protocol                       |

## Collector-Facing Contract

For `CollectorV2` collectors, the runtime integration expects:

| Requirement                                                               | Why it matters                                                      |
|---------------------------------------------------------------------------|---------------------------------------------------------------------|
| `MetricStore()` returns `metrix.CollectorStore` (cycle-managed)           | Job runtime controls cycle boundaries and success/failure semantics |
| Exactly one chart provider: `StaticChartTemplateProvider` or `ChartTemplateSetProvider` | Static YAML is captured after Check; native sets can change with Collect |
| Collector writes metrics during `Collect()` only                          | Planner runs after a successful cycle commit                        |
| Metric names used in template selectors are present in group metric scope | Compile/validate consistency                                        |

## Public API Surface

| API                                                 | Purpose                                                                                                                                                                 |
|-----------------------------------------------------|-------------------------------------------------------------------------------------------------------------------------------------------------------------------------|
| `New(opts...)`                                      | Create engine with policy/runtime options                                                                                                                               |
| `Load(spec, revision)` / `LoadYAML(data, revision)` | Compile and publish program revision                                                                                                                                    |
| `NewTemplateSet(spec)` / `NewTemplateSetYAML(data)` | Prepare an immutable named native set or a compatible singleton document |
| `PrepareTemplateSet(set, opts...)` | Bind fixed global job overrides without recompiling entries |
| `PreparePlanWithOptions(reader, PlanOptions{...})` | Stage a desired set and optional host reset with the plan |
| `TemplateSet.Entries()` / `GlobalPolicy()` | Inspect detached definitions and effective global policy |
| `TemplateSet.ChartTemplateIDAt(entryID, path, i)` / `FallbackContextNamespace()` | Resolve an entry chart position to the template ID plans and route facts report; read the fixed automatic-chart namespace |
| `PreparePlan(reader)`                               | Build deterministic action plan from reader snapshot and return an explicit attempt                                                                                     |
| `RuntimeStore()`                                    | Access chartengine internal runtime metrics store                                                                                                                       |
| `WithEnginePolicy(...)`                             | Configure selector, autogen behavior and optional output limit per context                                                                                              |
| `WithRuntimeStore(...)`                             | Override/disable self-metrics store                                                                                                                                     |
| `WithSeriesSelectionAllVisible()`                   | Process all visible series instead of filtering to latest successful collect cycle. Intended for runtime/internal stores that commit immediately (no cycle boundaries). |
| `WithEmitTypeIDBudgetPrefix(...)`                   | Set the effective type-id prefix used by autogen budget checks and collision-warning rate limiting                                                                      |
| `WithRuntimePlannerMode(...)`                       | Enable runtime planner mode with no-write-tick semantics, for jobs/tests that drive planning directly from runtime metrics instead of collect-cycle boundaries.         |
| `WithPlanRouteDiagnosticObserver(...)`              | Stream complete, synchronous route facts for one plan attempt; intended for validation and tests                                                                        |
| `ChartTemplateIDAt(...)`                            | Correlate an authored chart position with the compiler-assigned template identity used by route facts                                                                   |
| `ResolveInstanceLabelPolicy(...)`                   | Inspect `instances.by_labels` through the same parsing and exclusion-precedence rules used by the planner                                                               |

## Named Active Template Sets

A collector with changing template membership implements
`collectorapi.ChartTemplateSetProvider.ChartTemplateSet() *chartengine.TemplateSet`.
Build the snapshot where errors can be handled, normally during `Init` or `Collect`:

```go
set, err := chartengine.NewTemplateSet(chartengine.TemplateSetSpec{
    Entries: []chartengine.TemplateEntry{{
        ID: "application",
        ContextNamespace: "myapp",
        Groups: groups,
    }},
    FallbackContextNamespace: "myapp",
    Policy: chartengine.EnginePolicy{
        Autogen: &chartengine.AutogenPolicy{Enabled: true},
    },
})
// Handle err, then retain set for the provider getter.
```

Construction deep-copies native definitions, applies the same inherited defaults as YAML, validates and compiles.
The getter returns the same immutable pointer until desired content changes. An empty set is valid; nil and a zero-value
`TemplateSet` are invalid. `Entries()` and `GlobalPolicy()` return detached data for tooling. Applicability and source
preprocessing remain collector responsibilities; the framework combines the selected entries and shared fallback.

The getter runs on the job goroutine, serialized with `Collect`. Keeping the stored snapshot pointer owned by that
same goroutine needs no additional synchronization. If `Run` or another goroutine shares the pointer across
replacements, synchronize pointer reads and writes.

Entry IDs identify independently owned definitions within a job. A new snapshot may reuse an ID. Equal normalized
content preserves chart/dimension state and expiry timestamps, regardless of entry-list order. Equality uses compiled
metadata and defaults, local chart paths, group structure, declared metrics and entry restrictions; it does not infer
mathematical equivalence between differently written selectors. A changed entry is replaced as a whole: all its old
reservations are released, observed charts recreate, quiet siblings retire, and Go expiry bookkeeping restarts.

Ownership is independent of routing precedence. When one series routes to several templates that render the same
unowned chart ID, native sets rank those routes by compile order: entry order, then depth-first authored order within
the entry, where a group's charts precede its nested groups. Adding or removing an entry never changes the relative order
of two others. YAML documents keep comparing positional `g<path>.c<index>` IDs as strings. Across different series, the
first series in scan order (metric name, then series) claims a new chart, and an existing owner keeps it. Reordering can
change future unowned winners but preserves current active and quiet incumbents. Authored charts retain precedence over
fallback. Replacement retirement compares
old public identities with final survivors; a surviving chart or dimension is never also marked obsolete, and dimension
retirement headers use the surviving chart's metadata. Existing Agent redefinition, history, counter and context behavior
applies; this API makes no stronger continuity guarantee for changed definitions.

Dimension definitions explicitly emit `type=float` or `type=int`. Integer is the initial Agent default, but omitting
this option during redefinition preserves the existing numeric mode. Explicit `type=int` clears a prior float mode,
including when the Agent retains a dimension across a collector restart.

Global selector/autogen/output-limit policy and fallback namespace are fixed for a running job. `CollectorV2EnginePolicy` is captured
once and overrides global fields. An explicit autogen override replaces the entire global autogen policy and its rules.
Entry `AutogenRules` are independent restrictions: they combine with global rules and disappear when the entry is removed.
Overrides cannot remove them. Later effective global changes require job recreation; entry content and restrictions can
change. Rules replaced by an override in a legacy YAML document do not become permanent entry restrictions.

`collectorapi.ChartTemplateSource` resolves providers and captures policy for runtime and coverage helpers. Static YAML
remains a supported singleton, preserving original group paths and diagnostics. Existing collectors may retain their
composition and cached-YAML getters; native providers require no YAML getter. Metric jobs with both or neither provider
fail startup validation. Function-only jobs retain their exemption.

Direct engine callers bind job overrides with `PrepareTemplateSet` before passing the snapshot to
`PreparePlanWithOptions`. `PlanOptions.TemplateSet` selects the desired prepared snapshot; nil keeps the loaded program.
`ResetMaterialized` stages a new host's presentation without retiring the previous host on the new host. Commit the
attempt only after complete output admission; abort preserves the previously committed program and presentation.
`Load`, `LoadYAML`, `Compile`, `ChartTemplateIDAt` and immediate `ResetMaterialized` retain their document/component
contracts. `Load` and `Compile` still expect defaults already applied; active-set transitions do not call destructive Load.

The unchanged-snapshot path adds constant bookkeeping to the existing planner. Changed snapshots compare template
content and filter retained charts once, then stage retained lifecycle state through the ordinary planner. Retirement
comparison visits only replaced or transferred chart identities and their dimensions. Programs/indexes are shared
between scopes; mutable route caches and lifecycle state remain scope-owned.

## End-to-End Example (Single Flow)

This standalone example drives one collection and publishes an owned plan. In a real job, the runtime manages
the cycle and reuses the engine across collections. The collector binds instruments once and writes during `Collect`.

The two commits have different purposes. The metric commit makes the observations readable. The plan commit
advances chart state only after `admit` accepts the complete buffered output. If collection fails before the
metric commit, call `AbortCycle`. A failed `CommitCycleSuccess` already closes the cycle.

```go
func publishExample(admit func([]byte) error) error {
	store := metrix.NewCollectorStore()
	managed, _ := metrix.AsCycleManagedStore(store)
	cycle := managed.CycleController()
	requests := store.Write().SnapshotMeter("app").Counter("requests_total")

	engine, err := chartengine.New()
	if err != nil {
		return err
	}
	err = engine.LoadYAML([]byte(`
version: v1
groups:
  - family: App
    metrics: [app.requests_total]
    charts:
      - id: requests
        title: Requests
        context: requests
        units: requests/s
        dimensions:
          - selector: app.requests_total
            name: requests
`), 1)
	if err != nil {
		return err
	}

	runStart := time.Now()
	cycle.BeginCycle()
	requests.ObserveTotal(100)
	if err := cycle.CommitCycleSuccess(); err != nil {
		return err
	}

	reader := store.Read(metrix.ReadRaw(), metrix.ReadFlatten())
	attempt, err := engine.PreparePlan(reader)
	if err != nil {
		return err
	}
	defer attempt.Abort() // No-op after commit.

	var output bytes.Buffer
	env := chartemit.EmitEnv{
		TypeID:      "plugin.job",
		UpdateEvery: 1,
		Plugin:      "example",
		Module:      "example",
		JobName:     "example",
		CollectedAt: netdataapi.NewSampleTime(runStart),
	}
	if err := chartemit.ApplyPlan(netdataapi.New(&output), attempt.Plan(), env); err != nil {
		return err
	}
	if err := admit(output.Bytes()); err != nil {
		return err
	}
	return attempt.Commit()
}
```

## PreparePlan Lifecycle

Plans returned by `PreparePlan` and `PreparePlanWithOptions` own their update actions.
They can be inspected after commit, abort and later builds. JobV2 calls
`Engine.PrepareEmission` to serialize each host scope synchronously using a reusable
update buffer. Only use borrowed updates and their dimension values inside the
serialization callback. The returned `EmissionAttempt` keeps the transaction and
lifecycle actions needed for publication and cleanup.

`PreparePlan` executes a deterministic phase pipeline.
Terms like "materialized state" and "route cache" are defined in the Engine State section below.

| Phase           | Summary                                                                                        |
|-----------------|------------------------------------------------------------------------------------------------|
| Prepare         | Resolve program/index/cache/materialized state                                                 |
| Validate reader | Ensure flattened metadata is available when inferred dimensions are used                       |
| Scan            | Iterate series, filter by success sequence and selector, route to chart/dimension accumulators |
| Cache retain    | Prune route cache entries not seen in the latest successful sequence                           |
| Context limit   | Omit whole contexts whose current output population exceeds the optional job policy           |
| Lifecycle caps  | Enforce chart/dimension cap policy                                                             |
| Materialize     | Emit create/update actions from accumulated state                                              |
| Expiry          | Emit removals for stale charts/dimensions                                                      |
| Reconcile       | Retire only old identities absent from the final presentation after replacement or ownership transfer |
| Sort            | Deterministically sort inferred dimension output                                               |

## Route Diagnostics and Policy Inspection

`WithPlanRouteDiagnosticObserver` is an opt-in validation/test surface. When enabled, the planner synchronously streams
attempt-local facts for filtering, candidate rejection, chart-identity rejection, resolved routes, accepted routes,
autogen displacement, collisions, whole-context omission, lifecycle rejection, and unmatched series.

`PlanRouteContextRejected` facts are emitted once per rejected chart, with its resolved context and
`ContextSeriesCount`/`ContextSeriesLimit`. They follow routing facts: an accepted route can still belong to an omitted
context. Ordinary omission/recovery logging does not enable this diagnostic observer or bypass the route cache.

- Diagnostic planning bypasses route-cache lookup and storage so every scanned series produces complete facts.
- The default path is unchanged when no observer is configured; it continues to use the route cache.
- The callback MUST NOT call back into the same `Engine` and SHOULD aggregate bounded facts rather than retain every event.
- Resolved facts include the compiler template identity, series identity, rendered chart/dimension names, raw instance
  identity, ordered instance-label keys, and the label key used for a dynamic dimension name. Accepted facts additionally
  expose the effective context, family, units, algorithm, aggregation, presentation, series kind, scale, and label-promotion
  policy. They do not include the full input label set; a rendered chart or dynamic dimension name can itself be derived
  from label values and must be handled accordingly by consumers.
- `TemplateSet.ChartTemplateIDAt` resolves an entry's group/chart position to the template ID that plan actions and facts
  report, for named sets and the YAML singleton entry alike; the package `ChartTemplateIDAt` does the same for a decoded
  document. Named-set facts additionally expose `TemplateEntryID` and `LocalChartTemplateID`, corresponding fields for an
  existing collision owner, and entry/local provenance for rejected autogen rules. Consumers need not parse encoded
  ownership strings.

Chart variable routes report under their own decisions with `VariableIndex` and `VariableName` (`DimensionIndex` is
unused): `variable_selector_rejected`, `variable_identity_rejected` and `variable_resolved` at routing, then
`variable_accepted` when the value is attached to an updated chart or `variable_unbound` with the reason
(`variable_chart_not_updated`, `variable_chart_other_owner`). A chart omitted by the output limit or an instance cap is
also "not updated"; its own `context_rejected` or `lifecycle_rejected` fact says why.

`ResolveInstanceLabelPolicy` is the corresponding read-only inspection helper for `instances.by_labels` and
`instances.optional_by_labels`. It returns the runtime-normalized required keys, optional keys, exclusions, and include-all
flag, so validation tooling does not reproduce compiler or planner precedence rules.

## Reader Requirements

| Scenario                                                                       | Required reader mode                                                       |
|--------------------------------------------------------------------------------|----------------------------------------------------------------------------|
| Static named dimensions over scalar series                                    | `Read()` is sufficient                                                    |
| Inferred dimensions (`name` and `name_from_label` omitted)                     | Must use flattened reader metadata (`ReadFlatten`)                         |
| Structured families used by selectors or autogen                               | `ReadFlatten()` exposes the projected scalar series                        |
| JobV2 and collector publication benchmarks, per host scope                     | `Read(ReadRaw(), ReadFlatten(), ReadHostScope(key))`                       |

If inferred dimensions are present without flattened reader metadata, `PreparePlan` returns an explicit error.

## Action Semantics

| Action                  | Meaning                                                                                                                              |
|-------------------------|--------------------------------------------------------------------------------------------------------------------------------------|
| `CreateChartAction`     | Materialize chart instance (with chart metadata and labels); `Variables` names the chart variables to define as `nan` after its dimensions |
| `CreateDimensionAction` | Materialize dimension for a chart                                                                                                    |
| `UpdateChartLabelsAction` | Re-emit chart metadata and replace chart labels                                                                                   |
| `UpdateChartAction`     | Emit chart values for current cycle; unseen dims, and dims whose value is non-finite (NaN/Inf), become `IsEmpty=true` (gap, never 0); `Variables` carries the values of the chart variables that received series |
| `RemoveDimensionAction` | Obsolete one dimension                                                                                                               |
| `RemoveChartAction`     | Obsolete one chart                                                                                                                   |

`chartemit` normalizes emitted action order by phase:

1. create chart/dimensions
2. update chart labels
3. update values
4. remove dimensions/charts

`chartemit.EmittedCharts` applies the same order to record which charts a plan leaves defined on the Agent; V2 job
cleanup and runtime components obsolete that set through its `ObsoletePlan`.

### Chart Variables

Template semantics are in the chart-template format's [variables section](../charttpl/README.md#7-variables). The
engine implements them without cross-cycle state:

- A variable route renders the chart instance from the series' own labels, like a dimension route, but never creates a
  chart, claims a chart ID, adds a dimension, contributes labels or counts toward output limits. A series matched only
  by variable routes is matched (no autogen fallback); label replay skips variable routes.
- Values are reduced per chart instance and template during the scan and attached at materialization to a chart that
  is updated in the build and owned by the variable's template. No variable state survives the build, so aborted
  attempts need no rollback; the Agent keeps the last value between updates.
- `CreateChartAction.Variables` lists the template's declared names and, when the chart is created over a retired or
  previous definition with the same ID (template change, ownership change, revival), the names that definition declared
  and the new template does not. Each materialized chart records its creating template's names for this. A chart that
  is no longer materialized (removed earlier, or a new engine after a restart or `LoadYAML`) has no previous definition
  to compare, so a variable only its older definition declared keeps its value in Netdata until the chart is freed.
- chartemit writes the `nan` presets after the created chart's DIMENSION lines and the values inside BEGIN..END after
  the SET lines; both positions have a scope chart, which `VARIABLE CHART` requires.

## Routing and Collision Rules

Each metric series is routed to a chart and dimension based on template selectors.
The following rules apply when routing conflicts arise:

| Rule                                          | Behavior                                                                                       |
|-----------------------------------------------|------------------------------------------------------------------------------------------------|
| Template vs autogen chart ID collision        | Template wins; autogen chart is replaced                                                       |
| Cross-template chart ID collision             | Existing owner keeps ownership; subsequent series are **dropped** (see warning below)          |
| Duplicate dimension observations within build | First observed dimension metadata wins; values use the chart's configured reducer            |

> [!WARNING]
> Cross-template chart ID collisions lose data: conflicting authored series are dropped. At most one warning per hour is logged per chart type-ID namespace (`WithEmitTypeIDBudgetPrefix`), so once per job across its host scopes and once per runtime metrics component, naming the dropped series-route count, the chart, its owner and the rejected template. Give every chart a unique rendered ID (`id` or `context`). Which template owns a new contested chart follows [Named Active Template Sets](#named-active-template-sets): compile-order precedence among one series' routes, scan order across series.

Authored charts can set one reducer for all their dimensions. Supported values are `sum` (default), `min`, `max`, and
`avg`. Reduction is scoped to one successful plan build and happens before multiplier/divisor and
Agent-side dimension processing. Autogen routes retain their existing sum behavior. See the chart-template
format's [aggregation section](../charttpl/README.md#aggregation) for semantics and metric-type constraints.

### Chart Label Intersection

- Promoted non-identity labels are common metadata: a key/value survives only when it is present with the same value on
  every routed contributor to the chart.
- An unlabeled contributor participates as an empty label set. If it shares a chart with labeled contributors, no
  promoted non-identity label can describe the entire chart.
- If flattening adds a [member key](#reserved-flattened-label-keys) (`le`, `quantile`, `measure_field`, or a StateSet's
  state key) to any contributor, the whole chart excludes that key from automatic and explicit promotion. This holds
  even if other contributors carry the same key and value. Otherwise the key is ordinary metadata.
- [Instance identity](#instance-identity-resolution) always supplies its own labels, including a member key selected by
  `instances.by_labels` or a present, nonblank `instances.optional_by_labels` value.
- The planner compares each contributor's series ID and flatten role before reusing chart labels. For example, a gauge
  can carry the same name and `quantile` label as a summary quantile. Only the gauge can promote that label.
- A changed intersection emits the complete label set through `UpdateChartLabelsAction` without recreating the chart
  or its dimensions.

Authored chart-label promotion is presence-aware. Omitted `label_promotion` uses automatic intersection, a non-empty list
uses explicit intersection over that allowlist, and an explicit empty list retains only instance identity labels. Group
defaults preserve the same three states through inheritance.

### Instance Identity Resolution

- `instances.by_labels` defines required identity. A missing explicit label rejects that series from the chart.
- `instances.optional_by_labels` defines declaration-ordered explicit keys that participate only when their value is
  present and nonblank. Missing or blank optional values retain the base/required chart identity.
- Required values render before optional key/value pairs in the chart-ID suffix. For example, present `pid="1234"`
  contributes `_pid_1234`. Every participating key is emitted as an identity chart label.
- Optional identity is resolved independently for each series. Present and absent source shapes can therefore materialize
  refined and base chart instances in the same plan; a series is routed once, never copied into an aggregate view.
- Presence/value changes are ordinary identity changes. Existing lifecycle policy expires the old chart; the engine keeps
  no migration or alias state.
- Explicit required/optional resolution reuses one compiled per-template plan and uses binary search over canonical
  sorted source labels on a route-cache miss. The existing `by_labels: ["*"]` path scans and sorts visible labels;
  wildcard identity cannot be combined with optional keys.

### Algorithm Resolution

- An omitted authored `algorithm` remains `AlgorithmAuto` in the immutable program, route cache, and chart-level action
  metadata.
- After route lookup, the planner resolves the local route's dimension algorithm from the current `SeriesMeta.Kind`:
  counters use `incremental`; gauges and every other or unknown kind use `absolute`.
- An explicit [chart algorithm](../charttpl/README.md#5-charts) overrides the runtime kind for every dimension.
  Only explicit overrides select row percentages. The planner passes the raw values and algorithm to the Agent.
- Authored and autogen routes use the same runtime resolver. Metric-name suffixes do not determine chart algorithms.
- Flattened structured families use their emitted scalar `Kind`. `SourceKind` and `FlattenRole` still control chart shape
  and identity: histogram buckets/count/sum and summary count/sum are counters; summary quantiles and StateSet states are
  gauges; MeasureSet fields follow their declared semantics.
- Different kinds may coexist in distinct rendered dimensions. Series aggregated into one rendered dimension must have
  the same kind when the chart omits `algorithm`; use an explicit chart algorithm for an intentional mixed-kind collapse.
  Chartengine does not diagnose a violation at runtime, so authoring validation and real-path tests must enforce this rule;
  the resulting dimension metadata is otherwise unspecified.
- A live metric identity must keep the same kind while its dimension is materialized. Kind changes are resolved for route
  planning, but an existing Netdata dimension keeps its creation-time wire algorithm until it expires and is recreated.
  The expired-definition recovery rule below also applies when a rejected output plan delayed that recreation.

Route-cache entries are immutable discovery results. Authored and autogen routes require the same series ID,
template revision, and flatten role for reuse. The role determines the label that names an inferred dimension.
Autogen hits also validate current metric metadata (including its presence), exposed kind, and source kind.
A changed descriptor rebuilds the route. Template reload clears the cache, and diagnostic planning bypasses it.
Both types of routes follow the same snapshot retention rules. Caching autogen routes and guards uses additional
memory to reduce per-cycle construction. The planner resolves algorithms after lookup using the current series kind.
Dimension state and actions receive concrete algorithms. Chart-level metadata retains the configured policy.

## Output Limit Per Context

`EnginePolicy.MaxOutputSeriesPerContext` is a fixed job policy: nil preserves the supplied template-set policy,
zero disables the limit, and negative values are rejected. Engines default to disabled; a collector may supply its
own default through `CollectorV2EnginePolicy.EnginePolicy()`. Both native and static template providers bind this
policy through `ChartTemplateSource` before their first publication.

The limit counts distinct currently observed `(chart ID, dimension ID)` pairs across all charts in one published
context, after routing, ownership and aggregation. Context keys use the same wire normalization as the emitter;
different authored names that normalize to one published context share its budget and transition reporting.
Raw metadata remains available for inspection and authoring diagnostics. Equality is admitted. Exceeding the limit
omits that entire context;
other contexts retain their complete inputs. Hidden and non-finite-valued dimensions count, while quiet historical
dimensions do not. Automatic fallback and counter raw companions follow the same rule in their respective contexts.
The check precedes authored lifecycle caps; those caps cannot make an oversized context appear to fit.

Omission publishes no values or partial aggregates for that context. Existing expiry and missing-data behavior apply.
Borrowed scratch caches are detached through the plan journal, preserving published definitions and last-seen stamps;
Abort restores the previous state. Each engine owns its context population, so scopes remain independent.

After a successful `PlanAttempt.Commit`, one bounded ordinary log summary reports new omissions and contexts no
longer omitted, with counts, the limit and at most three context examples per transition type. Unchanged admission
state is silent. Disappearance, failed collection, abort and host reset do not imply recovery. Recovery means removal
of limit suppression, not healthy measurements: resumed values may still be gaps. One-shot transitions bypass lossy
rate limiting. Input admission, fetching, source retention and total output across contexts are separate concerns.

## Lifecycle Defaults and Policy

Default lifecycle policy when a template omits lifecycle fields:

| Policy                           | Default        |
|----------------------------------|----------------|
| `max_instances`                  | `0` (disabled) |
| `expire_after_cycles`            | `5`            |
| `dimensions.max_dims`            | `0` (disabled) |
| `dimensions.expire_after_cycles` | `0`            |

Authored chart expiry preserves presence: omission uses five successful cycles, explicit zero disables expiry, and a
positive value overrides the default. The compiler resolves this into the existing integer runtime policy. Retaining
a chart does not retain or replay its measurements; metric-store retention remains independent.

Chart and dimension expiry count successful collector-store commits since the last accepted plan that observed the
chart or dimension. An empty successful collection counts. A failed collection and a retry of the same snapshot add
no cycles. If planning is skipped or the host's output is rejected, the collection still counts, but its observations
do not refresh last-seen state. For example, with expiry set to five, a chart seen only in four rejected frames
after its last accepted observation is marked obsolete if the next accepted frame omits it.

Metric collection can advance while output plans are aborted, leaving published definitions past their expiry.
When an identity returns after it was eligible for expiry in an intervening cycle, the planner recreates its staged
definition if its settings differ from the last committed emitted definition. Ordinary observations do not advance
that definition baseline. Chart metadata re-emitted by label updates or dimension creation/removal does advance it:

- Chart settings are title, units, family, context, type and priority. An expired chart also recreates when a returning
  dimension's creation settings changed.
- Dimension settings are the resolved algorithm, effective multiplier/divisor, hidden state and float/int mode.
  An expired dimension under a live chart recreates independently; unchanged dimensions keep their definitions.
- Unchanged definitions retain the existing recovery behavior. Returning exactly at the expiry boundary remains an
  ordinary observation; continuous input with an expiry of one cycle does not recreate. Disabled expiry stays disabled.

Recreation is transactional: abort retains the prior definition and a later plan retries. Definitions precede recovered
values; only old identities absent from the final plan are marked obsolete. Chart labels retain their current membership
and promotion rules. This uses ordinary Agent redefinition behavior and does not reset stored history or preserve a
collector's lost counter baseline.

## Autogen Notes

| Topic                 | Behavior                                                                                                                                       |
|-----------------------|------------------------------------------------------------------------------------------------------------------------------------------------|
| Trigger               | Unmatched series only when autogen is enabled                                                                                                  |
| Authored precedence   | All authored routes are resolved first; conditional rules and fallback apply only when none matched                                             |
| Conditional rules     | `AutogenPolicy.Rules` scope fallback selectors by source family; all applicable selectors must accept, so any rejection suppresses fallback     |
| Counter raw charts    | `AutogenPolicy.CounterRawCharts` adds a second, `absolute` route (`<metric>.raw` chart ID and context) to accepted scalar counter routes; see the chart-template `engine` section |
| Context namespace     | Autogen context = top-level `context_namespace` + the full metric name (which includes any `SnapshotMeter` prefix); empty namespace leaves the bare name. A non-empty meter prefix stacks after `context_namespace`, so pair `context_namespace` with `SnapshotMeter("")` to avoid a doubled prefix |
| Structured families   | Histogram/summary components use the base family and retain structural labels; StateSet keeps its name; MeasureSet fields use the source before `_<field>` |
| Metric metadata usage | Uses `metrix.MetricMeta` hints for title/family/unit where allowed                                                                             |
| Type ID budget        | Enforced via `AutogenPolicy.MaxTypeIDLen` + effective emit type-id prefix (`WithEmitTypeIDBudgetPrefix(...)`)                                  |
| Lifecycle             | Autogen applies `ExpireAfterSuccessCycles` to **both** chart and dimension expiry (unlike template lifecycle where they default independently) |

Rejected fallback series continue through collection and remain accounted as unmatched routing; no separate runtime
counter is emitted. Use an upstream selector or relabeling/filtering mechanism when data, rather than only fallback
charts, must be removed.

Histogram bucket charts use non-overlapping range bucket totals from
`metrix.ReadFlatten()` and are emitted as `heatmap` charts in both autogen and
template-driven paths. The `le` label remains the upper-bound identity for the
bucket dimension. Autogen and template-inferred bucket dimensions are named by
the bare `le` value (for example `0.005`, `0.025`, `+Inf`). Bucket dimensions
are ordered by numeric upper bound with `+Inf` last, not by lexical dimension
name.

`MeasureSet` autogen specifics:

- chartengine treats `MeasureSet` as a structured family, similar to `StateSet`, not as grouped scalar coincidence
- flattened `MeasureSet` inputs are expected to carry:
    - `SourceKind = MetricKindMeasureSet`
    - `FlattenRole = FlattenRoleMeasureSetField`
    - per-field metric names like `<name>_<field>`
    - a synthetic reserved field label (`measure_field=<field>`)
- the synthetic `measure_field` label is the authoritative field-identity channel; the per-field metric-name suffix remains for `MetricMeta(name)` compatibility
- gauge-like `MeasureSet` fields autogen with absolute algorithm behavior; counter-like `MeasureSet` fields autogen with incremental algorithm behavior
- A snapshot gauge field carrying NaN is observed but unavailable: it keeps its dimension alive and emits a gap.
  An all-NaN family still creates its chart and declared dimensions. Omitting the family follows normal lifecycle
  expiry instead. The write/read contract is in [metrix field availability](../../../pkg/metrix/README.md#field-availability).

### Reserved Flattened Label Keys

These label keys are treated specially by chartengine when consuming flattened structured-family or distribution inputs:

| Key / Pattern   | Meaning                                                                                                                |
|-----------------|------------------------------------------------------------------------------------------------------------------------|
| `le`            | Histogram range bucket upper-bound label                                                                               |
| `quantile`      | Summary quantile label                                                                                                 |
| `measure_field` | `MeasureSet` field identity label                                                                                      |
| `<metric-name>` | `StateSet` special case: the flattened state name is carried under a synthetic label whose key is the base metric name |

Notes:

- `le`, `quantile`, and `measure_field` are static reserved flattened-label keys in chartengine.
- `StateSet` is different: it does not use a global static key; it uses the base metric name itself as the synthetic flattened label key.
- These keys are part of the flatten contract between `metrix` and chartengine. Reusing them as ordinary user labels on those flattened inputs is not supported.
- Chart label promotion excludes the member key of every flattened contributor (see
  [Chart Label Intersection](#chart-label-intersection)).

## Runtime Metrics

`chartengine` self-instruments to a runtime store by default (disable with `WithRuntimeStore(nil)`).

| Family                    | Examples                                                       |
|---------------------------|----------------------------------------------------------------|
| `ChartEngine/Build`       | build success/error/skipped counters, build duration summaries |
| `ChartEngine/Actions`     | action counters by kind                                        |
| `ChartEngine/Series`      | scanned/matched/filtered series counters                       |
| `ChartEngine/Route Cache` | hit/miss/entries/prune counters                                |
| `ChartEngine/Lifecycle`   | removal counters by scope/reason                               |
| `ChartEngine/Plan`        | gauges for chart instances/inferred dimensions                 |

`WithRuntimeSampleObserver` also hands each build's samples to a callback; jobs that aggregate across engines pass
`WithRuntimeStore(nil)` and a `RuntimeAggregator`'s `Observe`. The aggregator flushes its rollup into a runtime store
once per cycle; when the store implements `metrix.RuntimeBatchWriter`, a flush publishes one snapshot.

## Engine State

| Area               | Design                                                                                                                                      |
|--------------------|---------------------------------------------------------------------------------------------------------------------------------------------|
| Program            | Immutable compiled IR per revision                                                                                                          |
| Engine state       | Serialized under `Engine.mu` for load/build transitions                                                                                     |
| Route cache        | Series ID, revision and flatten role govern reuse. Autogen also validates metadata and kinds. Pruned by successful sequence.               |
| Materialized state | Tracks existing chart/dimension instances for incremental create/update/remove decisions; persists across cycles; direct Load resets it, active sets preserve unchanged entries |
| Attempt staging    | A build stages lifecycle changes in the materialized state in place and records the committed values it overwrites in the attempt's journal; Commit keeps the changes, Abort (or a failed build) replays the journal, so later plans only ever start from committed state. After a commit, a chart, dimension or scratch map whose deletions since its last rebuild exceed its live size is rebuilt, so capacity follows live cardinality after a spike |
| Build scratch      | The chart state map and block, the materialization order and the journal's record slices are owned by the engine under `Engine.mu` (shared with a candidate view). When a build ends, including failure or panic, it returns reusable chart scratch emptied and refreshes the next build's sizing hint. The journal gives its slices back on commit or rollback. Nothing a plan, an attempt or committed state holds points into returned scratch. At 1024 entries or more, scratch is dropped when the build uses less than a quarter of the retained size. For chart scratch, the retained size accounts for slice capacity and map growth, including candidates pruned before materialization |
| Determinism        | Sorted chart IDs and inferred dimensions provide stable action ordering                                                                     |

## Performance Validation

For changes to synchronous emission, start with `BenchmarkBV2CycleLabeledEntities`. An improvement to
`PrepareEmission` can be invisible in `collecttest.BenchmarkPublication` because that helper builds owned plans.

| Question | Benchmark | Timed work |
| --- | --- | --- |
| What does a steady JobV2 cycle cost? | `BenchmarkBV2CycleLabeledEntities` | Warm `runOnce` with 300 or 2,100 labeled series in one scope, from synthetic metric writes through synchronous emission to `io.Discard`. |
| How does the job scale across hosts? | `BenchmarkBV2CollectAndEmitMultiScope`, `BenchmarkBV2CollectAndEmitRetainedScopes` | The same job path with one series per scope. The first varies live scopes (1, 8, 64). The second alternates observing all 64 and half of them. |
| What does publication cost for a specific collector? | `BenchmarkPublication` in a collector package | Template capture, metric commit, scope discovery, reads, `PreparePlanWithOptions`, serialization into a buffer, plan commit and runtime metrics flush. |
| How much time goes into planning? | `BenchmarkBuildPlanBySeriesCardinality`, `BenchmarkAutogenMixedChurn` | Build and commit owned plans from prepared readers. Collection, metric commit and serialization are outside the timer. |

The JobV2 fixtures exclude scheduling, external collection I/O and Agent backpressure.
The collector helper stops the timer around `BeginCycle` and `Collect`, including writes. It visits only fresh
visible scopes and skips JobV2 output admission. Its `charts/cycle` is the nonzero count of chart updates that
matched across the last three warmup cycles. It does not count dimensions or average the timed iterations.

Run the corresponding commands from `src/go`.

```bash
go test -run '^$' -bench '^BenchmarkBV2CycleLabeledEntities$' -benchmem ./plugin/framework/jobruntime
go test -run '^$' -bench '^BenchmarkBV2CollectAndEmit(MultiScope|RetainedScopes)$' -benchmem ./plugin/framework/jobruntime
go test -run '^$' -bench '^BenchmarkPublication$' -benchmem ./plugin/go.d/collector/prometheus
go test -run '^$' -bench '^Benchmark(BuildPlanBySeriesCardinality|AutogenMixedChurn)$' -benchmem ./plugin/framework/chartengine
```

Compare repeated runs of the same workload on the same machine (for example, add `-count=6` and use `benchstat`).
Check both `B/op` and `allocs/op`. Reusing one large value block may save many bytes but only one allocation.
Treat `ns/op` as a development-machine trend.

When adding a benchmark, verify chart and dimension counts and values after warmup. In collector mode, commit
a new collection for each iteration. Replanning an already committed sequence deduplicates updates. If using a
synthetic reader, advance `LastSuccessSeq` and set `LastSeenSuccessSeq` to match for each observed series, as
`benchmarkSequenceReader` does. Otherwise the default planner filters those series out. Use `WithRuntimePlannerMode()`
for runtime-store fixtures that repeat a snapshot.

### Interpreting planner costs

Work depends on series scanned, matching routes, retained charts and dimensions, and emitted values. Public plans
own a boxed update per unchanged chart and a dimension value block sized from the previous build. JobV2 borrows
update headers and dimension values through the serialization callback. Each engine keeps one cleared value block
between calls and drops oversized storage after a large decrease in use. `TestEmissionBufferOwnership` and
`TestEmissionReusesValuesAfterScanError` cover reuse and failure handling.

Both paths reuse chart scratch and journal record slices. For unchanged charts the journal records sequence stamps
and scratch values. The planner verifies that chart IDs are strictly increasing in the previous order and sorts
again on a mismatch, a spill or a gap in the block. New or changed charts, labels and dimensions additionally
allocate their definitions. `TestAutogenWarmPlanAllocationEnvelope` guards steady allocations and
`TestPlanAbortRestoresCommittedState` covers rollback.

`BenchmarkAutogenMixedChurn` varies the fraction of identities replaced in a bounded population.
`BenchmarkCollectExpiryRemovals` isolates expiry across chart and dimension shapes. Expiry scans retained
charts and enabled dimensions but sorts only actual removals. Steady expiry allocates no removal memory.

### Context limits

Output admission reuses each candidate chart's distinct observed count: O(candidate charts + contexts) work and
O(contexts) additional state per attempt, with no second dimension set or source scan. Changed raw context aliases
are normalized once in a temporary map; canonical-only contexts need no alias map. Disabled limits allocate no
admission maps. `BenchmarkContextLimitFanIn` compares fixed-output populations at increasing fan-in;
`BenchmarkContextLimitManyContexts` measures context growth and `BenchmarkContextLimitRejectedDetail` measures
omission while preserving rollups. Rejected detail still incurs routing/aggregation cost; it is not early aggregation.

Once a chart alone exceeds the budget, its existing dimension map keeps exact distinct keys while discarding further
value/label work. A shared attempt-local marker avoids allocating a value for every rejected dimension. Ownership
replacement creates fresh chart state; no early cutoff uses provisional totals across a context. Fresh candidate maps
need no rollback records, while mutations of borrowed published caches remain journaled.

With a limit enabled, new chart candidates defer label work until they pass admission and lifecycle caps. The existing
label reconciliation pass then builds their current labels and membership before materialization. First publication,
new-chart churn and host reset can therefore replay routes once. Published charts retain ordinary membership detection
and cached labels through omission/recovery; admission itself does not add a pass.
`BenchmarkContextLimitInstances` covers many small charts and `BenchmarkContextLimitRecoveryCycle`
includes repeated growth and recovery. Candidate sizing follows the pre-admission population to avoid repeated cold
chart-state allocations for omitted contexts.

### Chart variable costs

`BenchmarkBuildPlanChartVariables` measures owned plans with one chart per instance. It compares no variable
declarations with two variables supplied for one in ten instances or for every instance. Even without declarations,
each boxed `UpdateChartAction` includes a variable slice header. JobV2 reuses the update headers, so the per-chart
allocation cost of boxing does not apply there. Both paths allocate variable storage on demand. A per-build map
holds routed variables and a separate block holds emitted variable values. The borrowed dimension block does
not include these values.
