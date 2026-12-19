# Netdata PromQL dashboards for Grafana

These twelve importable dashboards use the Netdata PromQL API and the metrics collected by Linux Agents and Parents.
They are also representative integration workloads: selectors, aggregation, ranking, arithmetic, vector matching,
boolean comparisons, rates, temporal functions and subqueries all run against retained DBengine data.

| File | Dashboard | Panels |
|---|---|---:|
| [fleet-overview.json](fleet-overview.json) | Fleet Overview: CPU, RAM, load and sample freshness | 8 |
| [host-resources.json](host-resources.json) | Host Resources: CPU modes, memory, load, temporal CPU summaries and context switches | 8 |
| [storage-network.json](storage-network.json) | Storage & Network: filesystems, disk activity and interface traffic | 10 |
| [applications.json](applications.json) | Applications: CPU/RSS rankings, processes, threads, I/O and page faults | 10 |
| [fleet-bandwidth.json](fleet-bandwidth.json) | Fleet Bandwidth: totals, shares, rates, interface errors and drops | 14 |
| [fleet-applications.json](fleet-applications.json) | Applications Across Nodes: CPU cores, RSS, members, shares and label transformations | 14 |
| [fleet-capacity.json](fleet-capacity.json) | Fleet Capacity: weighted memory, CPU distribution and affected-node counts | 12 |
| [history-comparisons.json](history-comparisons.json) | History and Forecasts: offsets, derivatives, extrapolation and temporal distributions | 12 |
| [data-availability.json](data-availability.json) | Data Availability: presence, freshness and missing recent members | 12 |
| [service-instances.json](service-instances.json) | Service Instances: Nginx, HTTP checks, containers and bucket distributions | 12 |
| [database-instances.json](database-instances.json) | Database Instances: PostgreSQL transactions, ratios, connections and locks | 12 |
| [alert-expressions.json](alert-expressions.json) | Alert Expression Workloads: filters, joins, multi-window conditions and absence | 12 |

## Import and use

1. Install a PromQL-enabled Agent using [the installation guide](../GETTING_STARTED.md).
2. Add a Prometheus datasource pointing to the Agent or Parent. Use POST and the collection interval of the source
   data; the playground uses 1s. For counters with historical negative presentation, add `options=absolute` to the
   datasource's custom query parameters. Provisioned datasources require the same setting under
   `jsonData.customQueryParameters` in their provisioning configuration.
3. In Grafana, choose **Dashboards → New → Import**, upload one JSON file, and select its destination folder.
4. Choose your datasource in the dashboard's **Data source** dropdown. Its saved default UID is `netdata-promql`.
   Choose a host from **Host**; the saved single-host default is `promql`, which must be changed if absent locally.
5. Select application groups, devices, interfaces or mount points where applicable. The host selector lists hosts
   with retained `system.cpu` data in the selected time range; it is not a complete inventory of every retained host.

The files use Grafana's [Classic JSON model](https://grafana.com/docs/grafana/latest/visualizations/dashboards/build-dashboards/view-dashboard-json-model/)
with standard Prometheus query variables. They were exercised on Grafana 13.2.4. They can also be created through
[the dashboard resource API](https://grafana.com/docs/grafana/latest/developer-resources/api-reference/http-api/dashboard/)
by placing the JSON in the resource's `spec`. Each file has a distinct stable UID; imports should not overwrite
unrelated dashboards. The cross-dashboard menu selects dashboards tagged `promql-playground` and carries the current
variables and time range. Label selectors use datasource-default `${variable}` interpolation, which handles both
PromQL string escaping and multi-value regex escaping. Do not replace it with generic `${variable:regex}` formatting:
for example, a selected `/` mount otherwise becomes an invalid PromQL string escape.

The measurement helper records the result type, its original order-sensitive hash, and a separate hash of sorted
complete vector/matrix row encodings. The latter preserves duplicates, labels, timestamps, values and histograms;
it separates row order from content without discarding the original ordering check. Scalar/string order remains
unchanged. Older captures containing only `result_sha256` cannot distinguish reordering from changed contents.
Use private compressed complete-response captures when diagnosing a mismatch; counts and hashes alone cannot
reconstruct absent historical values.

For before/after diagnosis, pass `--responses` with an existing private scratch directory. Each completed JSON
response, including a PromQL error response, is saved as a separate mode-0600 gzip file; its filename, sizes and
compressed/uncompressed hashes accompany the measurement. These bodies contain real metric labels and values:
keep them private and out of Git. Per-request latency excludes archival work, while whole-cohort time includes it;
use the same capture setting on both sides. An archival failure stops the run. This option cannot recover response
values omitted by historical captures.

Metric titles, types and native units are available through `/api/v1/metadata`, including Grafana’s datasource
proxy.

The default is 15 minutes, with a 30-second minimum panel interval and 1-minute refresh. These are dashboard settings,
not new engine resource limits. Empty series remain empty; no expression substitutes zero for unavailable data.
Native MiB, GiB, KiB/s and decimal kbit/s magnitudes are retained without additional byte conversions.

## Metric semantics

| Metrics | Query interpretation |
|---|---|
| `system_cpu`, `system_ram`, `system_load`, `disk_space`, `disk_util` | Gauges; query directly |
| `system_ctxt`, `system_net`, `net_net`, `net_packets`, `disk_io`, `disk_ops` | Incremental dimensions; use `rate(...[$__rate_interval])` |
| `app_cpu_utilization` | Gauge; sum user/system dimensions. 100% means one CPU core, not the entire host |
| `app_mem_usage`, `app_processes`, `app_threads` | Gauges; application RSS totals can count shared pages more than once |
| `app_disk_physical_io`, `app_mem_page_faults` | Already-computed rate gauges; do not apply `rate()` again |

Application I/O writes are presentation-negated gauges, so their panel uses `abs()` for positive display. Historical
network/disk counters need `options=absolute` **before counter reconstruction and rate evaluation**. Applying
`abs(rate(...))` afterwards cannot repair false counter-reset detection. This option leaves gauges unchanged.
New counter pages already reconstruct positive values. See [retained-data behavior](../../../src/web/api/promql/README.md#retained-data-behavior)
for the remaining limitations of historical and coarse-tier reconstruction.

Fleet network totals are not formed by summing physical and virtual interface charts together. Host and chart identity
remain in aggregation keys where required; selectors use only underscore aliases to avoid duplicating dotted aliases.
Host filters match names: if multiple hosts share a name, the selection includes each host, with host IDs retained in
query grouping. Legends show the names.

The CPU peak and percentile panels use explicitly sampled subqueries: 30-second samples over 5 minutes and 1-minute samples
over 30 minutes. They do not claim to capture every one-second spike. CPU busy includes I/O wait because it is 100 minus idle.
Application trends select the top ten at the **end of the selected range**, using `@ end()`, and show their available
history throughout that range. Changing rank no longer creates holes in a line. Actual source gaps remain visible;
points are neither connected across gaps nor replaced with zero. Applications absent at range end are excluded.
Membership is recalculated when the range changes or refreshes. CPU and RSS rank application groups; I/O and faults
rank individual dimension streams. Rankings span the selected hosts and applications. The CPU/RSS summary bars use
the same aligned endpoint as their trend selection. They request invariant `@ end()` range values and reduce
them to one value per application before sorting the bars. Instant requests use a different timestamp in Grafana
and can otherwise disagree with the trend ranking. Summary totals retain their existing instant-query behavior.
Freshness only describes hosts whose samples remain within lookback; absence does not mean healthy. Threshold counts
are examples of expressions, not installed alert rules.

## Practical fleet workload catalogue

The dashboards preserve their expressions so they remain useful regression workloads. A successful dashboard does
not establish full PromQL compatibility, complete retained history or production capacity for every query shape.

The twelve dashboards contain **136 panel expressions**. The original four dashboards remain regression workloads;
[workloads.py](workloads.py) generates the eight expanded dashboards and [workload-catalogue.json](workload-catalogue.json).
The catalogue references each actual dashboard target instead of maintaining a second copy of its expression.
Run `python3 workloads.py --check` from this directory to verify generated files. The
[integration checks](../README.md#run-the-checks) run this check and the tests in `test_workloads.py`; two of them need
the engine's query helper. The expanded dashboards start with all CPU-reporting hosts selected and **automatic refresh
disabled**: they are deliberately broad diagnostic workloads, and slow queries should not overlap indefinitely. Use
the host selector to compare one host, several hosts and the fleet.

The fleet views distinguish these meanings:

- Bandwidth sums each node's ingress and egress separately. Traffic between two selected nodes appears at both
  endpoints; this is not unique physical traffic across a fleet boundary. Interface errors/drops can also overlap
  across physical and virtual interfaces.
- Application CPU totals sum user/system gauges across nodes; dividing by 100 expresses cores. RSS totals are MiB
  and can count shared pages more than once. Application member counts mean reporting hosts, not desired replicas.
- Fleet RAM utilization divides summed used RAM by summed total RAM. Mean host CPU percentages give each host equal
  weight and are explicitly different from a capacity-weighted fleet percentage.
- Per-instance results retain host and chart identities. PostgreSQL collectors use incremental transaction/deadlock
  dimensions even when the context name ends in `_rate`. Container CPU also requires `rate()`, unlike application CPU.
- PostgreSQL cache ratio is **miss percentage**. Query-duration buckets repeatedly observe the ages of active queries;
  they are not completed-query latency. HTTP state duration counts the current state, so failure-duration queries gate
  it with a failed status. Missing checks cannot be inferred healthy from a response-time panel.
- Alert thresholds are illustrative expression workloads. Filter comparisons preserve affected identities and values;
  `bool` is used deliberately for counts/flags. No rule scheduling, hold-duration state or notification system is installed.
  Disappearance checks compare current observations with a recent historical population, not a desired-instance inventory.

### Histogram and alert coverage limits

The inspected live collector histogram contexts expose **disjoint buckets without `le`**. Renaming the bucket label to
`le` would not restore cumulative classic buckets and would make `histogram_quantile()` misleading. The suite therefore
shows honest bucket distributions and count rates, and records classic cumulative-histogram projection as unqualified.
OTel histogram buckets are already rate gauges and must not receive another `rate()`; the inspected OTel latency family
had retained metadata but no points in the recent inspected interval. Native histogram storage is also not available
through the float-only live adapter. Existing controlled engine histogram tests are separate from these live limitations.

SRE-shaped cases include error/total ratios, label normalization, matching joins, absent members, historical offsets,
`increase`, multi-window conditions and `unless`. The source inventory remains in
[the conformance suite](../../../src/crates/promql-engine/tests/promql-conformance/sre_inventory.py).
The dashboard adaptations do not reproduce SRE metric names or validate recording-rule dependency scheduling.

### Repeat measurements

[measure.py](measure.py) reads expressions directly from the catalogue's dashboard targets. Supply the API endpoint,
a new compressed output file under an existing directory, and an explicit scope. For example, from this directory:

```sh
python3 measure.py --url http://localhost:19999 --scope fleet \
  --output /path/to/existing/results/fleet-15m.jsonl.gz \
  --duration 900 --step 30 --concurrency 1
```

Use `--host node-a --scope host`, or repeat `--host` with `--scope group`; omitted hosts with `--scope fleet` select all.
`--select nd-pql-fleet-bandwidth` selects one dashboard, and repeated selectors form a cohort. `--instant` evaluates
panel expressions at one timestamp for alert-style runs. `--repeats`, `--concurrency 1|2|4|8`, `--end`, and `--deadline`
make comparison conditions explicit. `--plan` prints request counts without contacting the server or writing evidence.
The request deadline belongs to the benchmark; it does not configure an engine resource limit.

The runner records HTTP status, elapsed time, response size, result counts/digest, annotations counts and requested
statistics, flushing compressed records as requests finish. It does not store runtime host names or returned labels.
Empty results remain `empty`, never a language-coverage pass. Metadata availability alone also does not establish data
availability. Requests use the datasource's documented one-second scrape interval for rate-window interpolation;
actual browser interpolation/resolution must be checked separately when changing datasource settings.

`stats=all` now supplies [evaluation resource observations](../../../src/web/api/promql/README.md#optional-evaluation-resource-observations).
Memory categories are not summed as a total; regex memory is estimated and shared/borrowed categories are references.
Page encounters and sample batches are not physical disk reads. Successful snapshots precede response assembly, and
failure snapshots come from the execution report. Caller concurrency is measured separately. No caches are flushed;
first-pass and repeated live measurements are not claimed isolated cold-cache or warm-cache benchmarks.

## Frozen baseline workload

Run `python3 baseline.py` in this directory to print the 360 historical requests, their nine cohorts and the additional qualification cases. The original runner submitted each repeat in catalogue order and recorded requests as they finished. The manifest restores submission order from the hash-bound catalogue. It freezes executed templates, rate windows and endpoint modes. Two historical expressions placed `offset 1h` inside a host regex. Their four requests returned empty and provide no offset coverage. The manifest reads two recorded captures that stay in this directory as its inputs: `practical-measurements.jsonl.gz`, the original submission, and `journal-order-after-measurements.jsonl.gz`, the reference capture whose nine timeouts select the timeout-panel extracts. The generator verifies both compressed and uncompressed capture hashes. `--end UNIX_SECONDS` moves the clocks while preserving each original duration and step.

Run a cohort through `measure.py --baseline-cohort NAME --url URL --output NEW.jsonl.gz`. Supply the recorded number of distinct `--host` arguments for host or group scope. Use the same `--end` and hosts on both measured sides. `--plan` prints the bound plan without making requests. The cohort fixes the selectors, endpoint, scope, repeats, concurrency and deadline. Its output records the manifest and host-selection digests. Each completed HTTP response records its transaction ID so private plan and memory receipts can be joined even when body capture is disabled. Separate comparisons must establish dataset, metadata, tier/span and counter-basis identity. For a reference that times out, repeat the same cohort with `--reference-deadline SECONDS` and a new output file. Its plan records `reference_only`, the original deadline and the extended deadline. Use that result to check values. Keep the original run for timing and timeout counts.

`leaves-*` includes the designated plain selector, rate, constructed average and timeout-panel extracts. Subquery extracts use the parent evaluator's aligned child grid and strict lower boundary. One seven-day extract has 20,170 evaluations. It exercises Netdata's public range endpoint beyond the pinned Prometheus HTTP limit of 11,000 steps (11,001 inclusive grid positions). `tier-count` is the pre-registered exact-count candidate. `controls` includes an input-free constant, the selective PostgreSQL metric selector and a broad matcher with a deliberately absent dimension. `controls-host` reads a single host's used-RAM selector. For storage controls, `control_exercised` requires a nonempty answer and fetched samples. For the broad metadata reference it requires an empty answer and positive metrics visited. These cases are additional to the 360. The control cohort writes the IDs of unmet controls and exits unsuccessfully if a case skips its intended work. A changed prefilter can legitimately avoid traversal on the candidate. Use the matched reference and result to document that change.

The manifest's `memory_controls` names three memory controls from two requests that completed in the reference
capture, each with its recorded peak bytes in one memory category. Record a timeout case's peak as partial. Whole-request peaks for a
timeout case require completed reference runs on both sides under the same extended deadline. Keep the original
deadline for the 360-request latency gate. For new runs `semantic_sha256` covers the entire response envelope,
including ordering and diagnostic text, with timing and resource statistics removed. A transport failure has no
comparable result digest.
