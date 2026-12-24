# Functions Validation (CLI + Containers)

**Place in the documentation set.** The project skill `.agents/skills/topology-authoring/SKILL.md` cites sections
of this document by heading anchor, and `.agents/sow/audit.sh` fails when a cited heading no longer exists, so
renaming or removing a heading here updates the skill in the same change.

## TL;DR
- Bring up databases with Docker Compose.
- Start `go.d.plugin` normally and send Function requests through its stdin protocol.
- The current CLI has no `--function` or `--function-args` flags. `--config-dir` remains available as `-c`.
- Config files live under `./config/go.d`.
- Extract each Function JSON result and validate it against the canonical schema.
- The container E2E scripts still use the removed CLI flags and need migration before they can validate current builds.

## Start containers
```
docker compose up -d
```

## Example CLI run (Postgres)
Run from the repository root:

```bash
(cd src/go && go build -o /tmp/go.d.plugin ./cmd/godplugin)
/tmp/go.d.plugin -c src/go/tools/functions-validation/config -m postgres
```

For an automated pipe-based harness, keep stdin open and consume stdout continuously. In non-terminal mode,
wait for the job's `CONFIG ... create ... job` announcement, then enable that exact job through DynCfg. For a
job announced as `go.d:collector:postgres:local`, send:

```text
FUNCTION enable-local 30 "config go.d:collector:postgres:local enable" 0xFFFF "method=api,role=test"
```

After `FUNCTION GLOBAL "postgres:top-queries"` is announced, send requests on the same stdin:

```text
FUNCTION query-info 30 "postgres:top-queries info" 0xFFFF "method=api,role=test"
FUNCTION query-data 30 "postgres:top-queries __job:local" 0xFFFF "method=api,role=test"
```

Match each response by its request ID in `FUNCTION_RESULT_BEGIN`, and save only the JSON body up to
`FUNCTION_RESULT_END`; stdout also carries charts and configuration messages. `info` describes the method and
is not a data sample. A collector that publishes collected snapshots may return unavailable until its first
collection. Send `QUIT` and wait for this process when the harness finishes.

The framing is shared by all job-backed Functions; use the module, method and announced job from the tested
collector. Single-instance collectors do not expose `__job`. Sources: `pkg/cli`, `plugin/agent/policy/runmode.go`
and the process-level examples in `plugin/agent/jobmgr/internal/jobmgrtest/agent_predicate_helpers.go`.

## Validate output

```
echo '{"status":200,"type":"table","columns":{},"data":[]}' | \
  (cd src/go && go run ./tools/functions-validation/validate)
```

Data responses of the logs Functions that `plugin/go.d/pkg/eventjournal` answers through the journal SDK do not
match the schema: the SDK lists `facets` as an array and sets `help` to null. Validate their `info` response (it
passes for `postgres:plan-history`), and check their data by reading entries back through the handler.

## Validate topology v1 fixtures

```
(cd src/go && \
  go run ./tools/functions-validation/validate \
    --schema ../plugins.d/FUNCTION_TOPOLOGY_SCHEMA.json \
    --input tools/functions-validation/fixtures/topology-v1/network-connections.json)
```

Topology v1 validation uses the JSON Schema and additional compact-table
semantic checks: decoded column lengths must match `rows`, dictionary indexes
must be in range, actor/link references must point to existing rows, and
correlation rules must reference existing actor/link types and point/claim key
columns.

For direct scalar columns declaring `aggregation: "set"`, semantic validation
accepts scalar cells and one-dimensional arrays of correctly typed members.
Null cells and null members require `nullable: true`; empty sets are valid.
Nested arrays and wrong-typed members are rejected with a row/member location.
Column metadata and integer reference encoding remain unchanged. Generic JSON
Schema validation alone does not enforce the column-to-member relationship.

When changing typed-set validation, test all codecs, mixed scalar/set rows,
member types, empty sets, nullability, nil Go slices, nested direct sets, and
unchanged reference/array/json behavior. Validate producer-derived aggregates
with this CLI; generic JSON Schema and optional Python fallback checks alone
do not prove typed-member validation.

Numeric regressions must also exercise builders before JSON marshaling, which
otherwise rejects non-finite values and malformed `json.Number` literals before
the topology validator sees them. Cover large unsigned cells, finite/integral
checks, and unchanged index bounds in both scalar and set form.

## Validate output (require rows)
Save the JSON body of a successful data response as `/tmp/pg.json`, then run from the repository root:

```bash
(cd src/go && go run ./tools/functions-validation/validate --input /tmp/pg.json --min-rows 1)
```

## MSSQL SQL and timeout checks

Set `MSSQL_DSN` for a test SQL Server with metric collection and Function read permissions, then run from
`src/go/`:

```bash
go test -tags=integration -race -count=1 -p 1 -v \
  -run 'TestIntegration_(TopQueriesSQL|QueryHistory|QueryPlans|PlanHistorySQL|RunningQueries|SessionTotals|SessionSampler|BlockingHistory|DeadlockInfo|XEventFileIsolation|FunctionTimeout|FunctionsDoNotWait|MetricsDoNotWait|FunctionPool)' \
  ./plugin/go.d/collector/mssql/...
```

The SQL tests execute the production aggregation and event-file queries with controlled input rows. The event-file
cases cover Windows, Linux and Azure-style paths and overlapping filename prefixes; wildcard matching alone does not
isolate a session's rollover files. These cases validate SQL behavior, not live Azure Storage access.

Run the plan tests on a disposable SQL Server with a `sysadmin` login. `PlanHistorySQL` uses controlled runtime
rows in a temporary database to test overlapping executions, interval boundaries and timestamp precision.
`QueryPlans` forces recompilation against real Query Store and checks plan changes, costs and restricted access.
The tests drop the databases and login they create.

The Query History tests use a `sysadmin` login to create temporary databases and a restricted login, then drop them.
They hold a lock for several seconds and independently verify CPU and read totals. SQL Server 2017 and later also
check wait totals and retained waits after disabling capture. On SQL Server 2016 the wait columns must be absent.

When changing interval selection, compare a fixed window before and after `sys.sp_query_store_flush_db` without
another execution. The active interval can split one plan and execution type across persisted and in-memory rows.
The tests put the window boundary between those rows and check that runtime and wait totals stay consistent.

The running-queries test needs a `sysadmin` login: it creates a database and logins with names of their own and drops
them when it ends. It holds real locks and checks which session each blocked one is nested under, what an idle blocker
shows, and what a login sees with and without the documented grant. Keep `-p 1`: while one package creates a database,
SQL Server makes the database list that Functions of the other package read wait, and their short deadlines expire.

The session-totals test checks the blocking and open transaction metrics against real locks, so nothing else may run on
the server. The running-queries test compares the number of blocked sessions that the metrics count with the rows that
name a blocker.

The session-sampler and blocking-history tests need the same server for themselves. The sampler test exercises
parallel workers with different wait types and durations. On SQL Server 2016 only the report recovery subtest
is skipped. On SQL Server 2017 and later that subtest enables advanced options, sets `blocked process threshold`
to 5 seconds and creates an Extended Events session. Cleanup restores both previous settings and drops the session.
Its small event file stays in the SQL Server log folder. Allow about two minutes. The test waits for a real report,
then releases the lock before the next live sample. It also checks that a blocker seen in reports and live
samples receives credit only once.

The deadlock tests need a `sysadmin` login. They trigger three deadlocks and read the files, ring buffer and a
separate event session using only the documented grant. They check repeated deadlocks with different victims,
a waiting statement beyond the captured batch, and matching reports across a time boundary. A small event file
stays in the SQL Server log folder. The ring buffer check skips when SQL Server returns only part of the buffer.

Run the MSSQL unit tests as well. They cover interrupted fills, retention during recovery and queries, and more
independent blocking trees than the 200-row sample limit. A complete read covers the reports available to the
Agent. SQL Server reports on a best-effort basis, so a successful read cannot prove that every lock wait was reported.

The timeout test briefly occupies each Function's pool with `WAITFOR`, then calls the Function with a shorter metrics
timeout. It verifies that waiting for a connection uses the Function budget. The Running Queries and Deadlock Info
connection tests disable idle reuse. Each checks that one physical connection serves the version probe and
every read in a call on the appropriate pool.
Isolation tests verify that every handler succeeds while the metrics connection is busy and that metrics collection
succeeds while a handler queues on the busy Function pool. Additional cases cover concurrent first use and
cancellation while waiting. These tests use normal collector initialization and create no persistent server objects.
A passing controlled-delay test establishes this timeout mode, not the cause of an unrelated production 504.

## E2E runner (legacy)

These commands document the existing container scripts. They currently invoke removed CLI flags and do not
validate current `go.d.plugin` builds; migrate their request transport before using them. The standalone JSON
validator and topology fixture validation above remain usable.
```
./e2e.sh
```
```
./e2e.sh --jobs 4
```
```
./e2e.sh --only postgres,mysql
```
```
./e2e.sh --list
```

## Per-DB E2E (single DB)
```
./e2e/postgres.sh
```

### Behavior
- Each DB script creates a workspace under `/tmp` and runs Docker Compose there.
- Ports are auto-selected per run to avoid collisions.
- Builds `go.d.plugin` into the `/tmp` workspace.
- Validates schema **and** that data rows are returned for top-queries.
- Cleans up the `/tmp` workspace on success; keeps it on failure for debugging.

## Notes
- The compose file sets credentials that match the sample configs in `./config`.
- MSSQL uses an init container to enable Query Store and seed data.
- MongoDB enables the profiler to populate `system.profile`.
- The validator reads the canonical schema at `src/plugins.d/FUNCTION_UI_SCHEMA.json`.
- Topology v1 fixtures live under `src/go/tools/functions-validation/fixtures/topology-v1/`.
