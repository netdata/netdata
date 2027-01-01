# Query agent Functions via Netdata Cloud

This guide is part of the [`query-netdata-cloud`](./SKILL.md) skill.
Read the [SKILL.md prerequisites](./SKILL.md#prerequisites) first.

This file documents the **generic** Function transport: the URL,
the standard response envelope, the `info` discovery query, the
four Function families and where each family's data lives in the
response.

For three of the four families there is a dedicated guide:

- **Logs** family (table-history with facets+histogram):
  [query-logs.md](./query-logs.md)
- **Topology** family (graph: actors+links):
  [query-topology.md](./query-topology.md)
- **Flows** family (network-flow records):
  [query-flows.md](./query-flows.md)

The **table-snapshot** family (full dataset in each response) is
covered here.

For querying agents directly (without going through Cloud) -- which
includes the transparent Cloud-token to agent-bearer mint flow --
see the sibling skill
[`query-netdata-agents`](../query-netdata-agents/SKILL.md).

---

## Mandatory Requirements (READ FIRST)

Follow [Choose The Task](./SKILL.md#choose-the-task) for explain, review and execution requests, and
[Safe Execution](./SKILL.md#safe-execution) for local setup, credentials and response handling.

- For a known read-only Function that supports `info`, use `{"info":true}` to discover its current parameters.
  Confirm support and behavior before invoking an unfamiliar Function; `info` is not a universal safety switch.
- **Function names are case-sensitive** (e.g. `systemd-journal`, `topology:snmp`, `flows:netflow`).

---

## Function classes

The Functions v3 protocol (`<repo>/src/plugins.d/FUNCTION_UI_REFERENCE.md`)
describes two common table formats. Check the accepted parameters.
`has_history: true` alone does not imply support for log pagination.

| Class | `has_history` | Frontend behavior | Examples |
|---|---|---|---|
| **Simple Table** | `false` | Backend returns the whole current dataset; frontend filters/sorts/searches in-memory | `processes`, `network-connections`, `network-interfaces`, `block-devices`, `mount-points`, `containers-vms`, `systemd-services`, `netdata-streaming`, `netdata-api-calls`, `netdata-metrics-cardinality`, `<db>:top-queries`, `<db>:running-queries`, `mysql:deadlock-info`, `mysql:error-info` |
| **Log Explorer** | `true` | Backend filters / facets / histograms before sending; supports infinite scroll, anchor pagination, delta and PLAY modes | `systemd-journal`, `windows-events`, `macos-logs`, `otel-logs` |

Two additional `type` values are used by purpose-built Functions
that build on the same envelope but emit non-tabular `data`:

| `type` | Response shape | Examples | Guide |
|---|---|---|---|
| `topology` | `data.actors`/`data.links` graph plus compact-schema sections (`data.evidence`, `data.tables`, `data.overlays`) | `topology:network-connections`, `topology:streaming`, `topology:snmp` | [query-topology.md](./query-topology.md) |
| `flows` | `data.flows[]` plus `data.facets` / `data.columns` / `data.stats` over a time window | `flows:netflow` (covers NetFlow / sFlow / IPFIX) | [query-flows.md](./query-flows.md) |

For full protocol semantics (facet pills, histograms, charts
configuration, anchor/delta/PLAY modes, error handling, edge
cases), the authoritative source is
`<repo>/src/plugins.d/FUNCTION_UI_REFERENCE.md`. This skill
summarizes the surface that matters for a Cloud API client;
the reference covers everything else.

---

## Standard response envelope

Every Function -- regardless of family -- wraps its output in this
envelope. Verified live against the agent's `systemd-journal`,
`topology:snmp`, and `flows:netflow` Functions, and against the
agent emit code at
`src/web/api/functions/function-metrics-cardinality.c:26-39,92`
plus per-collector wrappers.

| Key | Type | Required | Notes |
|---|---|---|---|
| `status` | int | yes | HTTP-style status (200, 400, ...) |
| `v` | int | yes | Function schema version (currently `3` or `4` depending on Function) |
| `type` | string | yes | Family discriminator: `table`, `logs`, `topology`, `flows` (some Functions emit a custom string -- treat unknown values as `table`-like) |
| `help` | string | typical | Human-readable description |
| `accepted_params` | array<string> | typical | Parameter names accepted in the body |
| `required_params` | array<object> | typical | Per-parameter widget descriptors -- see "info=true discovery" below |
| `has_history` | bool | typical | Whether the Function honors `after` / `before` |
| `update_every` | int | typical | Suggested refresh interval in seconds |
| `data` | array OR object | conditional | Family-specific result. **Absent on `info=true` calls and on errors.** Array for `logs` and `table` families; object (with `actors`/`links` or `flows`/`columns`/`stats`) for `topology` and `flows` |
| `columns` | object | logs / table | Column-metadata, keyed by column name. Each entry has `index` (position inside each row of `data`), `name`, `type`, `visible`, `sort`, `summary`, `filter`, ... |
| `facets` | array | logs / flows | Per-field value distribution and option counts |
| `histogram` | object | logs (when requested) / table (optional) | Chart over time: bucketed counts of logs, or values that explain the rows of a table. A `null` value means no data, not `0` |
| `pagination` | object | logs | `anchor`, `direction`, `last`, etc. |
| `presentation` | object | topology / flows | Visualization metadata for the Cloud UI |
| `expires` / `last_modified` / `partial` / `message` | scalar | optional | Caching, freshness, partial-result diagnostics |
| `versions` | object | optional | Source/version hashes for client cache invalidation |

`status >= 400` responses follow the same envelope but include an
`errorMessage` / `errorMsgKey` instead of `data`.

---

## `info=true` discovery

For a read-only Function that supports discovery, pass `{"info": true}` and inspect `accepted_params` and
`required_params`. Use the running Function's metadata and implementation contract to construct its request.
An arbitrary Function may ignore `info` or perform an operation; establish its behavior before calling it.

```bash
source "$(git rev-parse --show-toplevel)/docs/netdata-ai/skills/query-netdata-agents/scripts/_lib.sh"
agents_load_env
NODE="YOUR_NODE_UUID"
FN="systemd-journal"

PAYLOAD="$(cat <<'EOF'
{ "info": true }
EOF
)"

agents_query_cloud POST \
  "/api/v2/nodes/$NODE/function?function=$FN" \
  "$PAYLOAD"
```

### `required_params` widget schema

Each entry of `required_params` is a UI-widget descriptor that
tells a client what to render and what values are valid. Verified
against the emit code in
`src/collectors/network-viewer.plugin/network-viewer.c:1601-1731`
and across the topology / logs / flows Functions.

| Field | Type | Required | Purpose |
|---|---|---|---|
| `id` | string | yes | Parameter id (the body key) |
| `name` | string | yes | Display label |
| `help` | string | typical | Tooltip / help text |
| `type` | string | yes | Widget kind -- see table below |
| `options[]` | array | for select/multiselect/autocomplete | Each option: `{ "id": "<value>", "name": "<label>", "defaultSelected": <bool>? }` |
| `unique_view` | bool | optional | Single-select enforces single-value semantics |
| `multiselect` | bool | optional | Multi-value semantics |
| `pattern` | string | optional | Regex/glob input for `text`/`pattern` widgets |
| `default_value` | scalar | optional | Pre-filled value |
| `depends_on` | string[] | optional | Other parameter ids (`__job` included) whose values this parameter's choices belong to: after changing one of them, omit this parameter and every parameter that depends on it, directly or through others, and the Function applies its defaults |
| `accepts_unlisted` | bool | optional | The Function also accepts values `options[]` does not list |

Other optional fields, such as `unset_on_not_found` and `focus`, are described in
`<repo>/src/plugins.d/FUNCTION_UI_REFERENCE.md`.

Widget `type` values seen in source:

| `type` | Meaning |
|---|---|
| `select` | Single-choice dropdown |
| `multiselect` | Multi-choice; each option may have `defaultSelected:true` |
| `autocomplete` | Text input backed by an autocomplete query (the Function itself answers via `mode:"autocomplete"` or similar) |
| `text` | Free-form text |
| `checkbox` | Boolean toggle |
| `range` | Numeric range / slider (newer Functions) |
| `pattern` | Pattern / regex input (newer Functions) |

The widget array is the contract between the agent and any UI or
script. To programmatically construct a valid body for a Function,
walk `required_params` and emit the body shape it implies. There
is no central widget builder API in source -- each collector emits
the array directly via `buffer_json_*` calls -- so the agent's own
`info=true` response is the only authoritative place to read the
schema for a specific node version.

---

## Endpoints

### List Functions on the nodes in a room

`POST /api/v3/spaces/{spaceID}/rooms/{roomID}/functions`

```bash
source "$(git rev-parse --show-toplevel)/docs/netdata-ai/skills/query-netdata-agents/scripts/_lib.sh"
agents_load_env
SPACE="YOUR_SPACE_ID"
ROOM="YOUR_ROOM_ID"

PAYLOAD="$(cat <<'EOF'
{
  "scope":     { "nodes": [] },
  "selectors": { "nodes": ["*"] }
}
EOF
)"

agents_query_cloud POST \
  "/api/v3/spaces/$SPACE/rooms/$ROOM/functions" \
  "$PAYLOAD"
```

Response top-level: `functions[]` (each entry: `name`, `version`,
`help`, `ni[]`, `tags`, `access[]`, `priority`), `nodes[]` (each
`{ ni, mg, nd, nm, st }`), `agents[]`, `versions`. Match
`functions[].ni` to `nodes[].ni` to find which nodes expose a
given Function.

### Invoke a Function on a node

`POST /api/v2/nodes/{nodeId}/function?function={functionName}`

```bash
source "$(git rev-parse --show-toplevel)/docs/netdata-ai/skills/query-netdata-agents/scripts/_lib.sh"
agents_load_env
NODE="YOUR_NODE_UUID"
FN="processes"

PAYLOAD="$(cat <<'EOF'
{}
EOF
)"

agents_query_cloud POST \
  "/api/v2/nodes/$NODE/function?function=$FN" \
  "$PAYLOAD"
```

The `processes` Function returns a current snapshot. Its handler
(`src/collectors/apps.plugin/apps_functions.c:function_processes`) parses arguments from the Function string and
ignores the JSON payload; `last` and `timeout` in that body do not limit or sort its rows. Use its Function contract
for arguments; its info request uses `function=processes%20info` with an empty JSON body.

Optional headers:

| Header | Purpose |
|---|---|
| `X-Transaction-Id: <uuid>` | Correlation id propagated to the agent. Optional. |

---

## Frequently registered Functions

Function availability is per-node. The listing endpoint above is
the only authoritative source. Below are common Functions on a
stock Linux Netdata install (verified live):

| Function | Family | What it returns |
|---|---|---|
| `processes` | table | Live process list with CPU / memory / I/O / page faults / PPID |
| `network-connections` | table | Active sockets/connections (proto, state, addresses, ports, perf metrics) |
| `network-interfaces` | table | Per-interface traffic, packet counts, drops, link status |
| `block-devices` | table | Per-block-device read/write throughput, ops, latency, utilization |
| `mount-points` | table | Filesystem mount points with space and inode usage |
| `containers-vms` | table | Active containers and cgroups with resource usage |
| `systemd-services` | table | systemd service cgroups with process counts and resource use |
| `netdata-streaming` | table | Parent-child streaming/replication status, data-flow metrics, ML status |
| `netdata-api-calls` | table | Active and recent Netdata API requests with timings |
| `netdata-metrics-cardinality` | table | Cardinality stats (instances, time-series per context/node) |
| `systemd-journal` | logs | systemd journal entries -- see [query-logs.md](./query-logs.md) |
| `windows-events` | logs | Windows event log channels (Windows nodes only) |
| `macos-logs` | logs | macOS unified log entries (macOS nodes only) |
| `otel-logs` | logs | OpenTelemetry log entries (when the OTEL log receiver is enabled) |
| `topology:snmp` | topology | LLDP/CDP/FDB/STP-derived L2 topology -- see [query-topology.md](./query-topology.md) |
| `flows:netflow` | flows | NetFlow / sFlow / IPFIX records -- see [query-flows.md](./query-flows.md) |

Database collectors register a per-collector family of Functions
when active: `<collector>:top-queries`, `<collector>:running-queries`,
`<collector>:deadlock-info`, `<collector>:error-info` -- e.g.
`postgres:top-queries`, `mysql:top-queries`, `mssql:deadlock-info`.
The listing endpoint reports them when the collector is enabled.

`mssql:top-queries` ranks queries over a fixed period, 7 days by default, and ignores `after` and `before`. Its `help`
and sort choices name the period. When the first row names the plan cache, the period filters plans by last
execution. Totals include all executions since each plan was cached. A saved sort unavailable after a source
change falls back to the default. Check `default_sort_column` in the response.

`mssql:query-history` adds columns and estimates which queries overlapped `after` to `before` (the last hour by
default). Use `__sort` with `totalCpu` or `totalReads` in both Functions. Use `totalLockWait` when Query Store
provides wait statistics. Totals cover whole Query Store intervals, 1 hour by default. In Query History, check
`Interval Start` and `Interval End`. For late finishes, the earliest finish minus the longest duration must precede
`before` by more than 1% of the window, capped at 1 minute. Skip leading rows with `rowOptions` severity `warning` when
ranking queries. Their `Query` names affected databases and explains the missing data. Treat `null` as unavailable.
Wait totals can be partial, and turning off wait capture preserves earlier samples.

When these numbers come from Query Store, `help` names the databases where it is off, because their queries are missing.
`Query` leaves out the parameter list, such as `(@id int)`. Rows with the same `Query` and `Database` can differ in
their parameter types. Their `statementId` differs, and `help` of `mssql:query-plan` has the text with the list.

`mssql:query-plan` shows one Query Store plan. Use `function=mssql:query-plan%20info` to list jobs, then repeat
with `{"selections":{"__job":["<job-id>"]}}` to list queries for `statement`. A `statementId` from
`mssql:query-history`, `mssql:plan-history` or Query Store results in `mssql:top-queries` works even for an
unlisted query. Set `plan` to `auto`, the plan with the most time, or to the row's `planId`. In Top Queries and
Query History that is the plan of the last execution.
Each row is an operator in plan order. `Parent` holds the `Order` of the operator that uses its rows.
Costs and `Est. Rows` are estimates. `help` starts with the query and names databases without Query Store.
Run totals in `help` combine plans with the same operators. Compile time and forcing status belong to the displayed ID.
`?` hides a value that Netdata cannot match to the query text.

`mssql:plan-history` lists changes between `after` and `before` (the last 24 hours by default), with averages
per run before and after. Sort by `Extra CPU` (the default), `Extra Time`, `Extra Reads` or `Last Change` with
`{"selections":{"__sort":["Last Change"]}}`. `Extra Time` includes waiting, so a plan change with a high `Extra Time`
and a low `Extra CPU` is often not the reason. Set `statement` to the `statementId` of a row of
`mssql:query-history` to list the changes of that query only.
`Last Change` uses the recorded completion that shows a change. Query Store can miss an earlier return within
one interval. Check `Note` for excluded runs and compare `Rows Before` with `Rows After` to assess
changes in workload. To inspect either plan in `mssql:query-plan`, keep the same `__job`, pass the row's
`statementId` as `statement`, and pass `planId` or `previousPlanId` as `plan`.
Leading rows with `rowOptions` severity `warning` name unreadable databases. A row with severity `notice` says that the
selected query has no plan change in the timeframe.

`mssql:running-queries` lists the running requests, and the idle sessions
that block others or hold an open transaction. `Blocked By` names every
session a row waits for, `Parent` holds the `Row ID` of the first one, and
`Blocked Sessions` counts the sessions nested below the row. A session that
waits for several others counts only below the first, so use `Blocked By`
to find every blocker. For a query that waits for memory (`Wait Type`
`RESOURCE_SEMAPHORE`), the first is the session that holds the most in the
same queue of SQL Server, and `Blocked By` names up to five holders and how
many more there are.
For an idle session, `Query` is only the last one
it ran and may not be the one that took the locks. SQL Server does not keep
the earlier ones. `Note` says so, and for how long its transaction is open.
`mssql:deadlock-info` lists retained deadlocks from `after` to `before`, newest
first. Without `after` it starts at the oldest report. The list fits 1,000 deadlock
and session rows and keeps the newest deadlock whole. A session's `Parent` is
its deadlock's `Row ID`. `Blocked By` names the sessions that held what the row
waited for. `75 (ahead in queue)` means that session 75 only asked for the same
lock earlier. `Database ID N` means the name was missing. An empty
`Query` can mean a missing frame or truncated `Batch`. `view:patterns` ranks the
top 500 patterns across the timeframe, including occurrences omitted from the list.
`Unidentified statements` counts deadlocks excluded from ranking. Inspect them
in `view:deadlocks`, where `Same Pattern` and `Pattern` are empty.
When both sources hold the graph, its `system_health` time determines the window.
Narrow the timeframe to see rows omitted under `More deadlocks`.
`Not recorded` marks unavailable time. Read `May be incomplete` for source errors,
unreadable reports or uncertain periods such as earlier session runs.
`Latest report` gives context only. An empty result with warnings cannot rule out deadlocks.
`mssql:error-info` lists up to 1,000 errors, newest first, from `after`
(default oldest event) to `before` (exclusive). For older errors, use the
`More errors` time in Unix seconds as `before`. Lists may overlap by one
second. Only the newest 1,000 errors in any one second are accessible.
Check notices (empty `Error`) before ruling out failures. `system_health`
omits most ordinary errors. `Application`, `Login`, `Host` and `Database` are
empty when unrecorded. For failed logins (18456), read `Message` for the login
and reason. A client timeout raises no SQL Server error.
`mssql:query-waits` adds up which queries the sessions ran between `after`
and `before` (default last hour) and what they waited for. `view` divides
the time by `query`, `wait_category`, `wait_type`, `application`, `host`,
`login` or `database`. Take IDs for `statement` and `application` from the
options in a data response; `info` has none. `histogram` has the average
number of active sessions for each part of the timeframe, `null` without
samples. Times are estimates from 10-second samples: `Seen In` tells how
many samples a row is from. When samples are missing, the first row has the
`Row ID` `unsampled` and tells for how much of the timeframe, such as
`40% not recorded`. All times can then be too low. `Gaps` lists the longest
times without samples.
`mssql:blocking-history` ranks blockers by estimated blocked session time
between `after` and `before` (default last hour). To find who blocked most,
set `view` to `application`, `host` or `login`: rows of single blockers add
up to less. `application` selects one, with an ID from the options in a
data response. `Waited For` tells what the blocked sessions waited for, such
as `Lock` or `Memory`. The blocker of a query that waits for memory is the
session that holds the most, or the one that blocks it. The row `unsampled`
tells how much of the timeframe has neither samples nor SQL Server reports,
so it can say less than in
`mssql:query-waits`. The row `blockers_missing` means that samples lack
some blockers, so the ranking can be wrong. `Note` marks blockers that were
idle in their last sample, as in `mssql:running-queries`: do not take their
`Query`, or `Main Query` in the other views, for the cause. SQL Server
reports are best effort, so an empty result cannot rule out blocking.
`mssql:session-history` (logs) shows requests and blockers sampled every
10 seconds, plus recovered reports. All three use `server` instead of
`__job` and serve retained history even after a job is disabled or
removed. Enable recording with `functions.session_history.enabled`.
`postgres:query-plan` returns a plan of one statement: one the server
recorded, or the estimated generic plan. Its `info` response lists
candidates for the `statement` parameter, leaves out statements that can
never show a plan, and disables the ones Netdata does not plan unless the
server recorded plans for them. The `rowId` of a `postgres:top-queries`
row is also accepted as `statement`, listed or not. If a selected
statement returns HTTP 400, read the response message for the reason.
Each data row is one plan node, in plan order: `Node` holds its label
without indentation, `Parent` the `Order` of the node it feeds, and
`Depth` its level, so rebuild the plan tree from those columns.

The four HA Functions appear while at least one group runs on the node.
`ha-status` lists running groups in `view:members` (default) or `view:units`. `ha-takeover`,
`ha-standby` and `ha-resume` change the node's member of the group
named by `group:<name>`. A call without it lists the running groups
and changes nothing. They need admin access (permission to edit the
node's configuration) and answer 403 to other callers
(`src/go/plugin/ha/ARCHITECTURE.md`, "An operator intervenes").

---

## Examples (table-snapshot Functions)

For logs / topology / flows examples, see the per-family guides
linked at the top.

### Example 1: current processes snapshot

```bash
source "$(git rev-parse --show-toplevel)/docs/netdata-ai/skills/query-netdata-agents/scripts/_lib.sh"
agents_load_env
NODE="YOUR_NODE_UUID"

PAYLOAD="$(cat <<'EOF'
{}
EOF
)"

agents_query_cloud POST \
  "/api/v2/nodes/$NODE/function?function=processes" \
  "$PAYLOAD" \
  | jq '.data | length, (.[0:3])'
```

### Example 2: discover a Function's parameter widget set

```bash
PAYLOAD="$(cat <<'EOF'
{ "info": true }
EOF
)"

agents_query_cloud POST \
  "/api/v2/nodes/$NODE/function?function=network-connections" \
  "$PAYLOAD" \
  | jq '.required_params | map({id, type, name, options: (.options | length // 0)})'
```

### Example 3: list the Functions on a single node

```bash
PAYLOAD="$(cat <<'EOF'
{
  "scope":     { "nodes": ["YOUR_NODE_UUID"] },
  "selectors": { "nodes": ["*"] }
}
EOF
)"

agents_query_cloud POST \
  "/api/v3/spaces/$SPACE/rooms/$ROOM/functions" \
  "$PAYLOAD" \
  | jq -r '.functions[] | "\(.name)\t\(.tags // "")\t\(.help)"'
```

---

## Limits and gotchas

- **Cloud default timeout is 120 s** for Function calls; pass
  `"timeout": <ms>` in the body for slower Functions but Cloud
  may impose its own ceiling.
- **Response is NOT streamed.** The Cloud proxy collects the full
  agent response and returns it in one body. For potentially
  huge results (logs, flows), narrow the time window or use the
  Function's pagination (`last`, `anchor`) rather than relying on
  streaming.
- **Reachability:** historical Cloud observations associate stale nodes with HTTP 400 and
  `errorMsgKey: "ErrInstanceNotReachable"`. Check current node discovery and the actual error response.
- **Permission:** historical guidance names `PermissionFunctionExec` and distinguishes `scope:all` from
  `scope:grafana-plugin`. Exact Cloud gates and status mappings are not verified against a current server owner;
  check target-space role, token scope and endpoint restrictions before changing access.
- **Plan:** a Function whose `access[]` includes `commercial` (for example `flows:netflow`, `otel-traces`, `otel-logs`,
  `snmp:traps`, the `topology:*` maps except `topology:streaming`, `rum-*` and `synthetics-*`) returns 403 for a Space
  without a paid plan or trial. The Agent sets `errorMsgKey: "ErrCommercialRequired"`; a Cloud proxy that does not
  forward Agent keys reports `AgentError` with the same `errorMessage`, so check the message too.
- **Function names are case-sensitive.** Wrong casing can cause a request failure.
- **`info=true` does NOT bypass auth.** ACL is enforced on every
  call regardless of body.
- **Use the running Function's supported discovery mechanism and contract.** Tables can drift relative to the
  running version; follow [the discovery guidance](#infotrue-discovery) for that Function.
