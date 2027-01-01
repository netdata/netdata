# Plugin landscape, data types, and per-domain practices

Reference for `collectors-authoring`: the plugin landscape, the ibm.d / Rust / C / PLUGINSD notes, the build and
dev loop, the data types a collector ingests, and per-domain practices. Open when choosing where a collector lives,
which data type it produces, or how the closest existing collectors in its domain are shaped.

## The plugin landscape

| Family | Lang | Platforms | Where in repo | Scope |
|---|---|---|---|---|
| `proc.plugin` | C | Linux | `src/collectors/proc.plugin/` | Kernel `/proc` and `/sys` |
| `apps.plugin` | C | Linux/FreeBSD/macOS/Windows | `src/collectors/apps.plugin/` | Per-process and per-user/group; `processes` Function |
| `cgroups.plugin` | C | Linux | `src/collectors/cgroups.plugin/` | Containers and control groups |
| `ebpf.plugin` | C + eBPF | Linux | `src/collectors/ebpf.plugin/` | Kernel function tracing |
| `network-viewer.plugin` | C | Linux | `src/collectors/network-viewer.plugin/` | L3/L4 sockets; `topology:` Functions |
| `systemd-journal.plugin` / `windows-events.plugin` | C | Linux/Windows | `src/collectors/{systemd-journal,windows-events}.plugin/` | Log/event explorers via Functions |
| `systemd-units.plugin` | C | Linux | `src/collectors/systemd-units.plugin/` | systemd unit state |
| `windows.plugin` | C | Windows | `src/collectors/windows.plugin/` | Windows performance counters |
| `freebsd.plugin` / `macos.plugin` | C | platform-specific | `src/collectors/{freebsd,macos}.plugin/` | OS analogs of `proc.plugin` |
| `statsd.plugin` (internal) | C | All | `src/collectors/statsd.plugin/` | StatsD ingestion + synthetic_charts |
| `log2journal` | C | Linux | `src/collectors/log2journal/` | Parse application logs into the systemd journal |
| Niche C plugins | C | various | `src/collectors/<name>.plugin/` | freeipmi, nfacct, tc, xenstat, debugfs, diskspace, slabinfo, idlejitter, timex, cups, perf |
| `go.d.plugin` | Go (no CGO) | All | `src/go/plugin/go.d/` | Application integrations |
| `ibm.d.plugin` | Go + CGO | Linux, IBM i | `src/go/plugin/ibm.d/modules/` | IBM workloads (DB2, IBM i / AS-400, IBM MQ, WebSphere) |
| `scripts.d.plugin` | Go (no CGO) | All | `src/go/plugin/scripts.d/` | Nagios-compatible check scripts (`nagios` module) |
| `statsd.plugin` (Go) | Go (no CGO) | All | `src/go/plugin/statsd/` | **Experimental**, opt-in (`ENABLE_PLUGIN_STATSD`): StatsD UDP/TCP ingestion (`listen` module) |
| `ha.plugin` | Go (no CGO) | All | `src/go/plugin/ha/` | **Experimental**, built by default on Linux and Windows (`ENABLE_PLUGIN_HA`), package `netdata-plugin-ha`: high availability groups (`group` module); not a collector |
| `netflow-plugin` | Rust | Linux | `src/crates/netflow-plugin/` | NetFlow v5/v9, IPFIX, sFlow |
| `otelcol.plugin` | Go (no CGO) | Linux | `src/go/plugin/otelcol/`, `src/go/otel-collector/` | Opt-in (`[plugins] otelcol` in `netdata.conf`): runs one bundled OpenTelemetry Collector per enabled `pipeline` job, using the native pipeline file that job selects |
| `otel-plugin` | Rust | Linux | `src/crates/otel-plugin/` | OpenTelemetry metrics + logs ingestion (logs queryable via the `otel-logs` Function) |
| `charts.d.plugin` / `python.d.plugin` | Bash / Python | All but Windows | `src/collectors/{charts,python}.d.plugin/` | **Legacy** — do not add new modules |

Path conventions: internal C plugins → `src/collectors/<name>.plugin/`; Go orchestrators →
`src/go/plugin/{go.d,ibm.d,scripts.d,statsd,ha}/` with entry points in `src/go/cmd/` (`godplugin`, `ibmdplugin`,
`scriptsdplugin`, `statsdplugin`, `haplugin`); Rust plugins → `src/crates/<name>/`.

## ibm.d, Rust SDK, internal C, PLUGINSD

- **ibm.d** (CGO, IBM-vendor workloads) — use the ibm.d framework with `go generate` after touching `contexts.yaml`. See
  `src/go/plugin/ibm.d/AGENTS.md`. Don't reach for ibm.d for non-IBM CGO needs — the framework is shaped around vendor
  drivers; CGO outside the IBM ecosystem is a design discussion.
- **Rust SDK** at `src/crates/netdata-plugin/` — modules `protocol/`, `rt/`, `metrics/` (charts), `schema/`, `types/`,
  `error/`. Documentation lives in `lib.rs` doc-comments — there is no README. New Rust crates go into the
  `src/crates/Cargo.toml` workspace. Reference impl: `src/crates/netflow-plugin/`. When to call
  `PluginRuntime::run()` at startup: its doc-comment and `src/plugins.d/README.md#operation`.
  When adding a crate or changing its consumers, follow the
  [Rust CI maintenance guidance](../../../src/crates/AGENTS.md#ci-maintenance).
- **Internal C plugins** — mirror an adjacent collector under `src/collectors/<name>.plugin/`; reuse `src/libnetdata/`.
  `libnetdata.h` includes most of libnetdata so individual headers are usually unnecessary. Allocators with the `z`
  suffix (`mallocz`, `callocz`, `strdupz`, `freez`) handle failures via `fatal()`; `freez(NULL)` is safe. JSON parsing:
  json-c. JSON generation: `buffer_json_*`. Linked lists: `DOUBLE_LINKED_LIST_*` macros.
- **PLUGINSD external plugins (any language)** — spec at `src/plugins.d/README.md`. Useful when implementation language
  is dictated by an SDK that go.d / ibm.d / Rust cannot accommodate.

## Build / dev loop

- go.d unit tests: `cd src/go && go test ./plugin/go.d/collector/<name>/...`
- Single-module dev run: `timeout 15s go run ./cmd/godplugin -m <name> -d` from `src/go`. On a host with an installed
  Agent pass `-c <config-dir>`; success criteria and why:
  `src/go/plugin/go.d/docs/how-to-write-a-collector.md#validate-locally`.
- Rust: `cargo test -p <crate>`
- Whole-project install: `./netdata-installer.sh`
- For the developer-only eBPF host in the shared Go framework, use
  `src/go/plugin/ebpf/README.md` for its source-installer option and startup check.
- ebpfgo (`src/collectors/ebpf.plugin/ebpfgo.plugin`) compiles in **two** configurations and you must
  validate both; a passing run in one proves nothing about the other:
  - The CO-RE code is gated on `__has_include("<name>.skel.h")` inside an outer
    `LIBBPF_MAJOR_VERSION >= 1 && __has_include(<linux/btf.h>)` guard. When either fails, the skeleton
    includes, the CO-RE-only runtime fields, and the `NETDATA_*_CORE_SUPPORTED` define all vanish and only
    the legacy kprobe path is compiled.
  - `.github/workflows/go-tests.yml` states outright that it leaves `NETDATA_*_HAS_SKELETON` absent, so the
    libbpf-tagged CI job exercises the **legacy path only** — generating skeletons needs a BPF toolchain CI
    does not have. The CMake packaging build, by contrast, passes `-I <build>/ebpf-co-re`. So CO-RE-only code
    reaches release builds having never been compiled by the Go job.
  - Legacy path (what CI runs):
    `CGO_CFLAGS="-I<repo>/externaldeps/libbpf/include" go test -tags netdata_ebpf_libbpf -race -count=1 ./...`
  - CO-RE path: add `-I<repo>/build/ebpf-co-re` to `CGO_CFLAGS` and repeat. Confirm the path actually
    switched rather than silently repeating the legacy build — `__has_include("dc.skel.h")` must be true, or
    `gcc -E` must show the CO-RE-only call sites surviving preprocessing.
  - Failure mode this catches: a runtime field declared inside the CO-RE guard but referenced outside it.
    It compiles wherever CO-RE is on and fails everywhere else with `has no member named '<field>'`, which
    surfaces as a distro build break (EL8 ships libbpf 0.x) long after the Go job went green.
- freeipmi.plugin without IPMI hardware (Linux; target `freeipmi.plugin` needs `libipmimonitoring`): run OpenIPMI
  `ipmi_sim` as a LAN BMC and pass the plugin `hostname <addr> username <user> password <pass>`. Observed with
  libipmimonitoring 1.6.10 and OpenIPMI 2.0.33:
  - `127.0.0.1` and `localhost` select in-band access; bind `ipmi_sim` (`addr` in its LAN config) to a
    non-loopback address.
  - The LAN channel opens only after `mc_enable 0x20` in the command file.
  - `main_sdr_add` takes `0x`-prefixed bytes; `sdrcomp -r -8` compiles text SDRs to raw bytes with 8-bit ID strings.
  - Without `sensor_set_event_support <mc> <lun> <num> enable scanning ...` a threshold sensor's reading type is
    unknown, so only its state chart appears.
  - The Functions reader makes the plugin exit on stdin EOF, so keep stdin open.

## Migrating a C ebpf.plugin module to ebpfgo.plugin

The migrations land one module at a time and each reproduces the same five layers.
Inspect the current dcstat/fd implementations and their C consumers for the supported target; do not assume a
historical diff proves today's kernel attachment path. The failure classes below guide that source check.

- **Layers**: Go collector (`<mod>_{config,plan,global,targets,shared_memory}.go`,
  `<mod>_loader_{libbpf,other}.go`) -> CGO runtime (`libbpfloader/<mod>_libbpf.{c,go}`,
  `<mod>_types.go`) -> shared-memory producer (a new `EBPFGO_SHM_FLAG_*` bit plus per-module maps in
  `ebpf_shared_memory_store.go`) -> C consumers (`apps.plugin`, `cgroups.plugin/cgroup_ebpfgo_<mod>.c`)
  -> removal of the C module and everything it alone kept alive.
- **Do not trust the C module's attach-target list.** It is a plain symbol list resolved against
  `/proc/kallsyms` (`ebpf_load_addresses`, exact `strcmp` + `T/t/W/w` filter), and it goes stale silently:
  when the kernel moves a syscall onto a different inner function, the old symbol usually still EXISTS,
  so the probe attaches, the module loads, and the counter sits at zero forever. fd hit exactly this —
  `close(2)` stopped calling `close_fd()` once `file_close_fd()` appeared, and both the C module and its
  first Go port reported zero closes on every affected kernel. Before porting a target list, read the
  current `SYSCALL_DEFINE*` in the kernel source and confirm the symbol is still on the path.
- **Prefer the syscall wrapper for syscall-shaped metrics.** `__x64_sys_<name>` / `__arm64_sys_<name>` /
  ... and the unprefixed `sys_<name>` on architectures without `CONFIG_ARCH_HAS_SYSCALL_WRAPPER` (32-bit
  arm, powerpc) return exactly what userspace sees, so both the call count and the `PT_REGS_RC < 0` error
  test are correct on every kernel version. Inner helpers are a fallback for kernels predating the
  wrappers. Watch the return TYPE: a helper returning `struct file *` makes the shipped program's
  `(int)ret < 0` error test meaningless. Known trade-off: the wrapper is per-ABI, so on x86_64 it misses
  32-bit processes.
- **Object prefix is not the run mode.** Legacy objects come in `p`/`r` pairs
  (`BuildObjectPathWithFlavor`'s `isReturn`). The prefix selects which BPF *programs* the object
  contains, not what the operator asked for: a module whose upstream buffer/arena programs read
  `PT_REGS_RC` (fd) MUST load the `r` family in every mode, because those are the only programs that
  exist. Decide this from the upstream `*_buffer.bpf.c`, never from `ebpf load mode`.
- **`ebpf load mode` gates charts, not attachment.** The C modules attached both entry and return
  probes unconditionally and only branched on `em->mode` when creating charts. Reproduce that split.
- **A producer-side option needs a header flag to reach out-of-process consumers.** `apps.plugin` and
  `cgroups.plugin` cannot see the collector's config, so anything that changes which charts they may
  create has to travel as an `EBPFGO_SHM_FLAG_*` bit — see `EBPFGO_SHM_FLAG_FD_ERRORS`. A new bit in the
  existing header `flags` word is not a layout change and needs no `_vN` segment rename.
- **Match the chart algorithm to the module.** The C dcstat charts use `absolute`, so the Go port publishes
  interval totals. The cachestat and fd charts use `incremental`. Their ports publish per-interval
  deltas and the *consumer* accumulates them into monotonic totals
  (`apps_ebpf_accumulate_cachestat` / `apps_ebpf_accumulate_fd`). Getting this backwards silently
  rescales every existing chart. The shipped base cachestat probe sets `ct` when it creates a PID
  entry. To recognize a repeated v6 cachestat row, compare `ct` and the cumulative counters at both
  ends of the interval with the last consumed sample, including after a missing row.
- **Retain the `enum ebpf_pids_index` slot.** It indexes the legacy ebpf.plugin SHM `threads` bitmask,
  so renumbering changes what every surviving module's bit means. Delete the struct field, keep the slot.
- **Resolve attach targets in candidate order**, using `ebpf_kallsyms.go` (`selectKallsymsPrefix` for a
  compiler-suffixed static symbol, `selectKallsymsCandidateSets` for ordered exact names, one pass for
  several targets). Candidate order encodes a kernel-version preference; symbol-table order is address
  order and picks arbitrarily when two candidates coexist.
- **Cap the base-flavor selector.** Base objects stop earlier than buffer/arena
  (`<mod>MaxBaseSelector`), and some modules skip a rung entirely — fd ships no `.5.10.` base object.
  Use the wide `(1 << 12) - 1` kernels mask so buffer/arena can reach selector 11 and let the cap bound
  the base flavor.
- **Generated integration docs are a separate post-merge PR** — do not regenerate
  `integrations/*.md` or `integrations.{js,json}` in the migration PR.
- **Taxonomy is dormant.** Current delivery follows
  `.agents/skills/integrations-lifecycle/consistency.md#the-dormant-collector-taxonomy`; do not author new taxonomy
  files or reproduce a retired CI step as part of an ordinary migration. If explicitly working on the prototype,
  `integrations/check_collector_taxonomy.py` (`check_touched_coverage`) checks same-directory file existence;
  `integrations/gen_taxonomy.py` (`process_taxonomy_file`) and `integrations/schemas/taxonomy_collector.json` own optout
  handling. `integrations/_common.py` (`TAXONOMY_SOURCES`) owns source registration and its non-recursive glob boundary.

## Dealing with data types

A collector ingests one or more of these data types. Each has its own pattern.

### Metrics (time-series numeric data)

The default. Emitted through `BEGIN/SET/END` (PLUGINSD) or framework equivalents. Shape via
`./collector-practices.md#3-structuring-dashboards`. Storage, chart-context alerts, enabled ML, streaming and Cloud
access all contribute to cardinality cost; not every deployment enables every consumer or streams every metric.

### Logs

Two paths:

- **Structured journaling.** `src/collectors/log2journal/` parses application/access logs (configurable YAML rules in
  `log2journal.d/`, e.g. `nginx-json.yaml`, `default.yaml`) into Journal Export Format. A journal transport such as
  `systemd-cat-native` sends those records to journald; `systemd-journal.plugin` exposes them through the log explorer
  Function. The pipeline is owned by `src/collectors/log2journal/README.md#processing-pipeline`.
- **OTEL log signals.** `src/crates/otel-plugin/` ingests OTLP logs into a write-ahead log with indexed segments
  (`src/crates/otel-ingestor/`, `sfsq`), queryable via the `otel-logs` Function in the Logs tab.

Platform-specific events: `windows-events.plugin` (Windows event log).

Log-ingestion plugins preserve event records for exploration. An explicitly designed log-to-metric collector is
also valid: `src/go/plugin/go.d/collector/weblog/collect.go` parses log lines and emits a metric snapshot, as does
`squidlog`. Choose the intended product surface; metrics do not preserve the original records or replace log search.

### Live snapshots (Functions)

Interactive, on-demand tabular data: process lists, network connections, FDB tables, log entries, journal queries,
topology snapshots, flow records. Functions complement metrics; they don't replace them.

Build a Function when the answer is **interactive/tabular live data**. If the answer is a numeric time series, that's a
metric. Exception: a table whose series change with every request, such as the biggest queries of a timeframe, can carry
one chart over time (`src/plugins.d/FUNCTION_UI_DEVELOPER_GUIDE.md#time-charts`).

Response shape is one of `info_response`, `data_response`, `topology_response`, `flows_response`, `error_response`,
`not_modified_response` (defined in `src/plugins.d/FUNCTION_UI_SCHEMA.json`). New topology payloads use the dedicated
production topology contract in `src/plugins.d/FUNCTION_TOPOLOGY_SCHEMA.json`. For Go, use builders in
`src/go/pkg/funcapi/`; Go topology producers should use `src/go/pkg/topology/v1` for the v1 response model and
compact-table helpers. For Rust, implement the `FunctionHandler` trait from the SDK runtime
(`src/crates/netdata-plugin/rt/`).

Functions run concurrently with the collection loop — they must not block it. C plugins also share its stdout:
response serialization is stated above the `*_to_stdout()` helpers in
`src/libnetdata/functions_evloop/functions_evloop.h`. Validate during development with
`src/go/tools/functions-validation/`.

Reference implementations: `src/collectors/network-viewer.plugin/` (topology + connections),
`src/collectors/systemd-journal.plugin/` (log explorer), `src/collectors/apps.plugin/` (processes).

Backend docs: `src/go/plugin/framework/functions/README.md` (Go), `src/crates/netdata-plugin/rt/src/lib.rs` (Rust
`FunctionHandler`). UI/protocol: `src/plugins.d/FUNCTION_UI_DEVELOPER_GUIDE.md`,
`src/plugins.d/FUNCTION_UI_REFERENCE.md`. Topology contract: `src/plugins.d/FUNCTION_TOPOLOGY_DEVELOPER_GUIDE.md`,
`src/plugins.d/FUNCTION_TOPOLOGY_SCHEMA.json`.

### Topology / interconnections / links

Topology is its own data type — directed/undirected graphs of nodes and links. Sources and consumers:

- **SNMP-discovered topology** (`src/go/plugin/go.d/collector/snmp_topology/`) — LLDP/CDP neighbors, BRIDGE-MIB FDB,
  Q-BRIDGE FDB, ARP tables, STP. Builds on SNMP profiles; extending profiles is usually the right starting point.
- **Live socket topology** (`src/collectors/network-viewer.plugin/`) — local L3/L4 sockets and their inferred
  connections.
- **Streaming graph** (`src/streaming/`) — Netdata parent/child topology.
- **Topology library** at `src/go/pkg/topology/v1` — production Go payload
  helpers for new topology producers. The non-v1 root
  `src/go/pkg/topology/` payload model has been retired and must not be
  reintroduced for topology work.

Topology is consumed via Functions (`topology:*` family), not via metrics. The cardinality of network edges is too high
for time-series storage and the use case is interactive lookup.

### Data enrichment via netipc

When a collector needs data from another collector to enrich its output (a network collector wanting cgroup labels, an
`apps` collector wanting cgroup PIDs, a flow collector wanting interface metadata), use **netipc**. Don't shell out,
don't open private sockets, don't poll log files.

Both client and server roles exist in C, Go, and Rust:

- C: `src/libnetdata/netipc/`
- Go: module `github.com/netdata/plugin-ipc/src/go`, packages under `pkg/netipc/` (a module dependency, not vendored)
- Rust: `src/crates/netipc/`

`cgroups.plugin` (`src/collectors/cgroups.plugin/cgroup-netipc.c`) is a real example of a netipc server offering cgroup
metadata to other plugins. Upstream spec, tests, fuzz suite: <https://github.com/netdata/plugin-ipc>.

## Common practices per collector domain

These are descriptive patterns — what existing Netdata collectors do. Use them as defaults; deviate with reason.

### Database collectors

DB collectors often pair metrics (uptime, connections, query rates, replication lag, lock counts, cache hit ratios) with
**Functions for live query analysis**: top queries, slow queries, currently-running queries, locks. Real examples:

- **MySQL** (`src/go/plugin/go.d/collector/mysql/`) — metrics + `mysqlfunc/top_queries.go` + processlist via
  `collect_process_list.go`.
- **PostgreSQL** (`src/go/plugin/go.d/collector/postgres/`) — metrics + `pgfunc/top_queries.go` +
  `pgfunc/running_queries.go` behind `pgfunc.Deps`, on their own connection pool (the metrics connection when the
  server refuses a second one). `pgfunc/query_plan_session.go` is the reference for EXPLAIN of statement text from a
  statistics view. It runs on a connection of its own per request, in a read-only transaction with statement and
  lock timeouts. A lexical gate admits read statements only. The server also enforces a single statement through
  the extended protocol, because the simple protocol runs every statement in the text.
- MongoDB / Redis are metrics-only today, but the same Function pattern fits if the use case demands it.

Before adding a query Function, decide whether it is in scope for the current
work and record the product/design decision. The operator value of seeing
"what's slow right now" is high and the pattern is established, but Functions
are still a feature surface, not something to add accidentally during unrelated
metric work.

### Network and SNMP collectors

Network/SNMP collectors typically pair metrics with **topology Functions** and FDB / ARP / LLDP enrichment:

- **`snmp` + `snmp_topology`** (`src/go/plugin/go.d/collector/snmp_topology/`) — topology Functions (`func_topology.go`,
  `func_topology_handler.go`, `func_topology_managed_focus.go`, `func_topology_options.go`,
  `func_topology_presentation.go`, `func_topology_depth.go`) on top of SNMP profile data.
- **`network-viewer.plugin`** (`src/collectors/network-viewer.plugin/`) — `topology:` Functions for live socket-level
  topology.

Each managed device is normally its own job with a job-level `vnode`; emitting several virtual nodes from one job is the
product decision in `./collector-practices.md#19-remote-monitored-systems-and-vnodes`. FDB/ARP/STP data lands as
topology Functions, not metrics — the
cardinality is too high for metrics and the use case is interactive lookup.

### Container / orchestration collectors

Container collectors pair container metrics with **enrichment via netipc**:

- `cgroups.plugin` exposes a netipc server (`src/collectors/cgroups.plugin/cgroup-netipc.c`) that other plugins query to
  map PIDs/cgroups to container/pod identity.
- `apps.plugin` and `network-viewer.plugin` consume this enrichment to label processes and connections with container
  metadata.

When adding a new orchestration source (Kubernetes API, Docker events, Nomad, etc.), think about who downstream needs
the labels and whether to expose them via netipc.

### Web servers and reverse proxies

Web server monitoring can pair metrics (requests, status codes, latency, upstream errors) with **access-log Functions**
when the log format can be parsed:

- `log2journal` parses NGINX/Apache/HAProxy access logs (rules under `src/collectors/log2journal/log2journal.d/`).
- The journal explorer Function makes the parsed entries searchable in the dashboard.

Free-form logs can be parsed with PCRE2 patterns, as documented in
`src/collectors/log2journal/README.md#processing-pipeline`.
Assess parsing support and available evidence; unstructured does not mean unparseable.

### Flow protocols (NetFlow / sFlow / IPFIX)

The Rust `netflow-plugin` (`src/crates/netflow-plugin/`) ingests flows and exposes them via Functions (`flows_response`
shape). Flows are per-record, high-cardinality, and not suitable for traditional metric storage. Reference fixtures and
provenance discipline live under `src/crates/netflow-plugin/testdata/`. Topology enrichment (interface names, AS
metadata) typically comes from netipc or from SNMP-collected interface data.

### Application servers and middleware

Java app servers, message queues, application middleware — JMX/HTTP/protobuf metrics are the default; some pair with log
exploration via journal or OTEL log signals when the workflow benefits from it. Mirror the closest existing collector.

### OS/kernel collectors

Internal C plugins under `src/collectors/`. Reuse shared metric definitions from `src/collectors/common-contexts/`;
follow chart-priority conventions in `src/collectors/all.h`; lean on `src/libnetdata/` rather than reimplementing
utilities.
