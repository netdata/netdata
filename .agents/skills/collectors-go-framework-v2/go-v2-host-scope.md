# Go V2 Host Scope And Virtual Node Emission

## Scope

This spec records the framework contract for Go collector v2 host-scope routing.
It applies to `pkg/metrix`, `plugin/framework/jobruntime`,
`plugin/framework/chartengine`, and v2 collectors that emit metrics for remote
or virtual-node targets.

## Metrix Host Scope

- `metrix.HostScope{}` is the default host scope.
- Unscoped writes are equivalent to writes in the default scope.
- A non-default host scope carries:
  - `ScopeKey`: stable scope partition key;
  - `GUID`: Netdata host/vnode GUID;
  - `Hostname`: Netdata host/vnode hostname when defining the host;
  - `Labels`: deterministic host/vnode labels.
- Series identity includes host scope. The same metric name and labels can exist
  in default scope and multiple non-default scopes without collision.
- `Read()` without `ReadHostScope` returns default-scope series only.
- `Read(ReadHostScope(key))` returns only that scope's series.
- Scoped lookup, metadata, and iteration use immutable per-scope indexes. Their
  work is proportional to the selected scope, not to peer-scope series.
- `Reader.HostScopes()` enumerates all scopes present in the snapshot and is not
  filtered by the reader's active host scope.
- `Reader.MetricMeta(name)` is scope-local. A fresh reader may fall back to stale
  metadata only in the active scope; neither fresh nor raw readers may return
  peer-scope metadata.
- CollectorStore readers implement the optional
  `metrix.FreshVisibleHostScopesReader` capability. It returns only scopes with a
  series visible under freshness-filtered semantics.
- Flattened synthetic series preserve the source host scope.
- CollectorStore builds one complete flattened projection per exact published
  snapshot and shares it across raw/fresh scoped readers. Success, failure, and
  abort snapshots do not reuse a projection across their metadata boundary.
- RuntimeStore remains per-read and does not expose the fresh-visible-scope
  capability.
- Scope metadata conflicts in one collect cycle are data errors surfaced through
  `CommitCycleSuccess() error`, not panics.

## Jobruntime V2

- Per-job status/duration chart placement, semantics, and publication/cleanup:
  `src/go/plugin/framework/jobruntime/README.md#per-job-collection-charts`.
- V2 jobruntime owns host/vnode orchestration. Chartengine remains host-agnostic.
- One `chartengine.Engine` is used per host scope for a job.
- Scope engines are created lazily.
- `postCheck` requires `FreshVisibleHostScopesReader`; an incompatible metric
  store fails before collection starts.
- After a successful commit, jobruntime obtains live scopes directly from the
  shared flattened snapshot's fresh-visible catalog. It does not probe every
  scope with another flattened read.
- Default-scope metrics continue to emit under the job-level vnode when one is
  configured, otherwise under the collector's generated vnode (`VirtualNode()`),
  otherwise under the global host.
- Jobruntime reads `VirtualNode()` when it prepares each emission, after a
  successful `Collect` and so never before a successful `Check`, and at job
  cleanup; never for a job with a configured vnode. A nil result targets the
  global host, and a changed GUID switches hosts. An identity read from the
  target is therefore established in `Check` and kept for the job's life
  (`src/go/plugin/wmi/collector/windows/host_scope.go`).
- Explicit non-default scopes emit under their `metrix.HostScope` GUID, subject to configured host authority.
- Collection and `metrix.CommitCycleSuccess()` are still all-or-nothing.
- Post-collect plan/apply/commit is per-scope partial success. A failed scope
  aborts its own publication changes and does not block unrelated scopes.
- Disappeared scopes are retained and read with empty scoped readers until the
  per-scope chartengine emits lifecycle removals. After successful removal
  emission, jobruntime releases scoped publication owners and destroys the scope
  engine.
- Job cleanup releases publication owners after chart cleanup, subject to vnode staleness suppression.

## Host Publication

Publication and contributor lifetime contracts are owned by
`src/go/plugin/framework/hostoutput/README.md#metadata-ownership` and
`src/go/plugin/framework/hostoutput/README.md#lifetime-and-removal`; cleanup follows
`src/go/plugin/framework/hostoutput/README.md#cleanup-and-staleness`.

## Chartengine Runtime Metrics

- Per-scope engines do not register per-scope runtime components.
- Jobruntime feeds chartengine runtime samples into one job-level
  `chartengine.RuntimeAggregator`.
- Aggregated runtime metrics do not include host-scope/workload labels.
- Counter-like runtime metrics are summed across samples.
- Gauge-like size metrics represent the latest successful build rollup, summed
  across successful engines in that rollup.
- `build_seq_violation_active` is `1` when any observed engine reports a
  sequence violation in the rollup, otherwise `0`.

## Collector Contract

- V2 collectors that need per-target virtual nodes should write target metrics
  through `meter.WithHostScope(scope)` or equivalent scoped vec/instrument
  bindings.
- V2 collectors should leave metrics unscoped when those metrics belong to the
  default job vnode/global host.
- Collector-generated scope keys must be deterministic and stable for the target
  host/vnode identity.
- Collector-generated host labels should include `_vnode_type=<source>` when a
  collector creates virtual nodes from an internal mechanism rather than a
  user-defined vnode entry. The value must identify the mechanism or source
  without embedding high-cardinality target values.
- Azure Monitor resource-tag virtual nodes use `_vnode_type=azure_workload`.
  Their GUID and `ScopeKey` are the deterministic SHA1 UUID of
  `azure_monitor:` plus the trimmed, case-preserved tag value.
- Collectors are responsible for bounding or documenting scope cardinality risk.
- Vnode identity MUST be carried by `metrix.HostScope`, never by ordinary metric labels.
- Past pain: an older refactor had to retroactively split job-name validation per vnode/domain because earlier
  collectors had not accounted for it; decide vnode placement when the collector is designed, not after.
