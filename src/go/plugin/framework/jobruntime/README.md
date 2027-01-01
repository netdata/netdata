# Collector job runtime

`Job` and `JobV2` manage collector lifecycle and protocol publication for V1 and V2 collectors.

## V1 Generated Vnode Metadata

Without a supplied job vnode or named vnode reference, V1 reads `CollectorV1.VirtualNode()` after each non-panicking
`Collect`. The first snapshot with a nonempty GUID and hostname selects the generated target. Later snapshots MAY
update that target's hostname, labels, and lifecycle metadata while retaining its GUID. UUID spelling aliases refer
to the same target; the runtime preserves the adopted routing spelling. Nil, incomplete, and different-GUID snapshots
retain the previous target. Changing generated routing identity requires a new job.

Changed refreshes MUST pass host-definition validation before replacing adopted metadata. Rejected candidates retain
the entire previous snapshot, including labels and lifecycle values, so ordinary measurements continue on that target.
This also applies before its first publication. Invalid initial generated metadata retains the existing output failure
behavior; rejection MUST NOT route device samples onto the local Agent instead.

The getter MUST be cheap and MUST NOT perform network I/O. Calls run on the job goroutine, serialized with `Collect`.
Collectors MUST synchronize any concurrent writes to returned data. The runtime owns its adopted labels and lifecycle
values, compares metadata in O(labels), and copies only changed snapshots. Unchanged metadata adds no snapshot
allocations and does not recreate charts or repeat host definitions.

Configured job vnodes keep precedence. Generated metadata uses the existing
[host publication contract](../hostoutput/README.md#metadata-ownership), including configured authority for shared GUIDs
and commit/abort handling. Adoption records desired metadata; publication becomes committed only with accepted output.
Rejected output retains the last published definition and retries current desired metadata on a later emission.
An empty collection without host output does not announce metadata by itself. V2 retains its existing generated vnode
and host-scope behavior.

## Runtime Readiness And Termination

A V2 collector with a long-lived receiver or background loop MAY implement `CollectorV2Runner.Run(ctx context.Context,
ready func()) error`. `Init` and `Check` prepare and validate the candidate; DynCfg `test` never calls `Run`.
Exclusive runtime resources belong in `Run`, after the predecessor has physically finished its loop and cleanup. The
hook MUST call `ready()` only after all fallible startup prerequisites succeed and its state is safe for concurrent
`Collect`. Readiness does not require a first packet or successful remote observation. Function availability may still
depend on observation data.

`ManagedRun` settles startup exactly once. Accepted readiness enables collection and running availability; duplicate
or late callbacks cannot revive canceled or failed startup. Job Manager bounds logical startup waiting with a
separate timer using the process-attempt fuse's default two-minute duration. The process-owned worker starts this timer immediately
before launching the managed loop; it applies only before readiness, not to the successful runtime lifetime. Timeout cancels the attempt but
does not release physical ownership: `Run` must return before collector cleanup begins, and cleanup must finish before
a same-job successor can acquire the runtime identity.

A normal startup error uses the existing configured autodetection retry cadence and tries. Runtime acquisition failures
retain a Failed configuration, including stock jobs; `RunFailure` reports the collector's class and whether startup may
be retried. UPDATE that accepts a replacement for activation and ENABLE that transitions a passive or disabled job
acknowledge configuration with 202 before this runtime outcome; Job Manager publishes later health separately.
ENABLE on an already-enabled job preserves its work and retry deadlines regardless of health. It returns 202 while
health is Accepted and 200 otherwise, including Failed.

Collectors may attach `collectorapi.WithRetryNotBefore(err, deadline)` to an Init, Check or retryable Run startup
failure. The absolute minimum survives diagnostic sanitization and failed-candidate cleanup; Job Manager applies it
only when existing policy permits an automatic retry. It neither enables a zero retry cadence nor overrides permanent
classification or post-readiness failure policy. Outstanding minima also constrain automatic source promotion and
reopened initial passes for the same retained candidate. A satisfied minimum is consumed at activation admission;
physical continuation preserves that admission. Manual exact acceptance/fresh enablement retains its reset semantics.
The annotation does not delay manual diagnostic calls or ordinary collection.

RESTART observes the exact activation outside the mutation lane.
Logical stop revokes output and Function admission promptly; physical cleanup still waits for their admitted work.
A startup error classified with
`collectorapi.PermanentError`, unexpected early nil return and recovered `Run` panic are non-retrying failures. Unexpected return after readiness, including nil, immediately cuts new ordinary output
and running availability, then reconciles the exact generation to Failed without automatic retry. If the failure races
with installation, settlement rechecks the live startup and terminal outcome before publishing Running. Stale events
cannot remove its successor. Already-admitted output may finish; terminal observation does not wait for a blocked `Collect` or
write lease before revoking future admission.

On requested stop, nil and cancellation-only returns are normal. Mixed or unrelated errors, recovered panics and
already settled failures remain failures. Collector error text is sanitized separately from its phase, code and retry
eligibility. For jobs with resolved secret references, only a collector's `dyncfg.PublicError` message survives; all
other lifecycle-error text, including endpoint details, is redacted. Their module logger applies the same policy to
every line through `LifecycleLogMessageSanitizer`. A recovered collector `Run` panic permits explicit restart after
successful cleanup; independent lifecycle, owner or cleanup failures retain the existing containment/quarantine
behavior. V1 collectors and V2 collectors without `Run` keep their existing collection lifecycle.

## V2 Template Capture And Publication

Metric jobs implement exactly one of `collectorapi.StaticChartTemplateProvider` or
`collectorapi.ChartTemplateSetProvider`. After successful Check, `ChartTemplateSource` captures the initial template
and optional `CollectorV2EnginePolicy`. Static YAML is read once. A native getter is called once after each successful
Collect, before metric commit, and returns a stable immutable pointer until the desired set changes. See
[chartengine's named-set contract](/src/go/plugin/framework/chartengine/README.md#named-active-template-sets).

Invalid candidates (including nil or unprepared snapshots and effective global policy changes) abort the entire staged
metric cycle. Previous committed series and presentation remain intact apart from failed-attempt metadata. Collect
errors/panics and metric-commit failures cannot publish a candidate.

After metric commit, each live or previously materialized host scope prepares the same captured candidate against its
own last published state. Complete output admission commits that scope's program, route cache and lifecycle together.
A failed scope retains its previous state and may jump directly to a newer candidate on a later collection. Successful
peer scopes are not rolled back. Empty output can commit state. There is no intermediate-version queue, cross-host
transaction, replay, or Agent acknowledgment; short writes retain existing output-poison behavior.

Cleanup inventories belong to the host that last accepted nonempty chart output. Failed or empty host switches
retain that inventory; the next nonempty admission on a different host replaces it.

Host changes stage materialized reset in the plan attempt. Rejected output preserves the old host's state, and old-host
retirements are never sent to the new host. Function-only jobs do not require a chart provider.

JobV2 calls `Engine.PrepareEmission` for each scope. `chartemit.ApplyPlan` serializes borrowed updates into a
buffer inside the callback. JobV2 copies the bytes for output admission and keeps the `EmissionAttempt` for commit
or abort. The borrowed actions are valid only inside the callback. To measure this path, use the
[JobV2 benchmarks](../chartengine/README.md#performance-validation).

## Periodic Collection Offsets

The job manager sends the same tick to its scheduled jobs and gives each job a fixed offset, so jobs with one interval
do not all collect at the same second.

- Policy: `CollectionOffset` hashes the job's full name below `min(update_every, 1 minute)`. Composition passes it to
  the job factory for every Go plugin; function-only jobs get no offset. The offset changes only with the name or the
  interval.
- Phase: the whole seconds of the offset select the ticks a job collects on, those where
  `(clock - phase) % period == 0`; the period is `update_every` plus any retry penalty. The scheduler clock starts at
  zero, so a job ready at plugin start collects within `min(update_every, 1 minute)`.
- Delay: the sub-second rest of the offset delays the run after its tick. The job loop owns the cancellable timer, so
  waiting does not block the scheduler or keep a retired job alive.
- Busy jobs: a job with an offset retains ticks while busy until their deadlines pass. New ticks expire passed
  deadlines, even if broadcasts bunch up after a scheduler pause. When a run finishes, the job drops ticks whose
  deadline the run overlapped and checks later ticks with the updated retry cadence. Only a collection that starts can
  produce a sample timestamp.
- The phase determines when the job reads a value. The Agent stores points on `update_every` boundaries
  and can interpolate between valid readings. For an `absolute` dimension, an empty or omitted `SET` in
  an accepted chart update breaks interpolation even if the update falls between boundaries.

## Chart Sample Times

Every job chart sample ends with `END <seconds> <microseconds> 1`, and its `BEGIN` carries no interval.
The default timestamp is the run's start time. With the pending flag the Agent places the sample
at that time and computes the interval since the chart's previous sample from the two times
(`pluginsd_end` and `rrdset_timed_done` in the Agent, the path of its internal collectors). Samples therefore land at
their collection time whatever happened in between: failed runs, charts a run did not observe, rejected host scopes,
scrapes slower than the update interval, chart redefinitions.

- A job's runs are sequential. A replacement starts collecting after the previous job's last run has finished.
- Times are never adjusted. The Agent ignores a sample whose time is not after the chart's last collection time: after
  a wall-clock step back it drops the stale samples and, since its own clock is behind the chart too, restarts the
  chart's counter rates at the next sample it accepts (one empty point, not one point carrying the growth of the step).
- Known equal times, where the Agent keeps the first sample: two engine charts whose IDs sanitize to one wire chart
  both send the run's time; a runtime component finalized right after a tick can get the tick's time on a coarse wall
  clock (Windows).
- V1, ordinary V2 jobs and all job self charts use actual run start after any collection offset, with subsecond
  precision. Each distinct timestamp is rendered once per run (`netdataapi.NewSampleTime`). `chartemit` rejects a
  plan with chart updates and no time.
- For a job publishing completed intervals, `collectorapi.Creator.UseTickTime` sets `JobV2Config.UseTickTime`.
  It timestamps collector charts at the whole second of the scheduled tick passed to `TickAt`, dropping subsecond
  wake-up jitter. The job's offset only selects the tick; its sub-second delay never moves the sample to the next
  second. `java.plugin` uses this grid to keep adjacent counts in separate slots. At the Agent's default
  gap threshold a missed tick then leaves a gap. The job still measures duration and health at actual run time.
  Keep the default for point-in-time scrapes and cumulative counters.
- Health: a chart's `$last_collected_t` is its last sample time (on a chart's first sample, and after an
  Agent reset, the `update_every` boundary it aligns to); per-dimension `_last_collected_t` stays the Agent's receipt
  time. Streaming v1 children forward intervals (now derived from collection times), so a v1 parent still re-anchors to
  its own receipt time on a chart's first sample, after redefinitions and after gaps over five update intervals.

Regression coverage includes `job_sample_time_test.go` (V2 scheduled and default times, failed cycle, unobserved
chart, rejected scope, slow scrape with a dropped tick, V1 failed run, empty sample, `SkipGaps`, dropped vnode frame,
rejected write) and
`TestJobSelfMetricsSampleTimes`.

## First-sample storage

A V2 collector MAY set `StoreFirst: true` in its `collectorapi.Creator` registration to enable the Agent's existing
`store_first` chart option. The factory copies this setting into `JobV2Config.StoreFirst` at construction, fixing it
for the job lifetime. It defaults to `false`, preserving the Agent's default behavior. This is collector-wide
registration metadata, not a job configuration, metric or chart-template option.

The option applies to all collector-produced charts, authored or automatic, in every host scope. It accompanies every
`CHART` definition, including later dimensions, label updates, obsoletion and cleanup: the Agent clears the option
when a definition omits it. Framework collection-status/duration charts retain their own defaults. This option does
not preserve counter baselines across a collector restart or supply custom first-interval timing.

## Per-job collection charts

Both runtimes own two self-monitoring charts. They MUST emit them on the local Agent host (`HOST ''`), outside the
configured job vnode and every collector-created host scope. They MUST NOT put these measurements into a collector's
metric store or multiply them per target scope.

| Chart ID | Context | Dimensions | Units |
|---|---|---|---|
| `netdata.<plugin>_<full-job>_data_collection_status` | `netdata.plugin_data_collection_status` | `success`, `failed` | status |
| `netdata.<plugin>_<full-job>_data_collection_duration` | `netdata.plugin_data_collection_duration` | `duration` | ms |

`<plugin>` uses the existing `cleanPluginName` transformation, for example `go.d` becomes `go_d`. Charts retain the
plugin/module identity, configured job labels, `_collect_job`, and the job's collection interval.

- V1 success means at least one collector chart was updated with a value, preserving its existing contract.
- V2 success follows its existing overall cycle result. An empty cycle without errors is successful.
  Collection, template-capture or metric-store commit errors fail the cycle. Scope emission retains partial-success
  semantics: one accepted scope can keep the cycle successful when another scope fails; failure of every attempted
  scope fails the cycle.
- Status reports complementary `success`/`failed` values on ordinary cycles. Duration is sampled only on success and
  measured before output I/O, so output backpressure is excluded. A panic does not publish self samples.
- Each sample carries its run's start time (see "Chart Sample Times").
- Autodetection and function-only jobs do not publish these charts.

`jobSelfMetrics` shares definitions, rendering and committed publication state between versions. V1 includes self
output in its existing collector-output transaction. V2 admits one separate local-host self frame after its scope
transactions settle. A rejected self frame MUST NOT commit definition/update flags or undo accepted target data.

Cleanup uses the dedicated cleanup sink and obsoletes only successfully published self charts. Vnode staleness MUST
NOT suppress their cleanup. Rejected-job cleanup emits nothing; repeated cleanup does not repeat obsoletion.

Compatibility and regression coverage live in `job_self_metrics_test.go`, including a real Prometheus collector
using an HTTP test exporter. Existing V1 and V2 collection benchmarks cover the per-job cost of these charts.
