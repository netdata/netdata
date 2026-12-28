# Function methods

`funcapi` defines collector and process Function declarations, handlers, selectors and responses.
Job Manager owns publication, job routing, execution and response framing. The
[process boundary](../../plugin/framework/functions/README.md) owns protocol input.

## Function access

The Agent checks the access mask from the Function registration before invoking the handler.
Set the `FunctionConfig` flag that describes the intended audience. When flags are combined,
the strongest requirement applies.

| Flag | Required permissions | Published mask |
|---|---|---|
| None | No Function-specific permissions | `0x0000` |
| `RequireSameSpace` | Signed in and a member of the Agent's Space | `0x0003` |
| `RequireCloud` | Same-Space membership and sensitive-data access | `0x0013` |
| `RequireCommercial` | Same-Space membership, sensitive-data access, and a commercial Space | `0x0017` |

## Function registration

The controller advertises version 3 and a 60-second timeout by default.
`FunctionConfig.TimeoutSeconds` sets the advertised budget in whole seconds.
Use `MethodTimeoutHandler` to enforce a shorter handler deadline independently of the caller.

For a GET-only snapshot, set `Version: 1` and `RawRequest: true`, leave `ManagedInfo` disabled
and return a complete v1 envelope via `RawResponse` for both info and data. Clients use the
advertised version to select the request transport. Check `RawMethodRequest.HasPayload` to
reject payload frames even when the body is empty.

## Accepted selector forms

`ParamOption.Aliases` and `ParamConfig.ValueSeparator` serialize optional discovery metadata for alternate input
forms already accepted by a producer. They do not change `ResolveParam` or enable new parsing automatically.
Advertise only forms the request path actually accepts. Consumers normalizing values against this metadata must match
opaque canonical option IDs before considering aliases or joined-value splitting. Structured JSON `selections` preserve
literal IDs; legacy Go structured Function command arguments split commas before resolution, independently of this metadata.
Use JSON selections for IDs containing commas; see the
[Function contract](../../../plugins.d/FUNCTION_UI_DEVELOPER_GUIDE.md#accepted-option-forms).

## Selector relationships and row links

`ParamConfig.DependsOn`, `UnsetOnNotFound` and `AcceptsUnlisted` serialize as `depends_on`, `unset_on_not_found`
and `accepts_unlisted`: which selectors' values a selector's choices belong to, that the producer answers 404 for a
received value that no longer exists, and that it accepts values its options do not list. They describe the producer
and change neither `ResolveParam` nor request parsing. `UnsetOnNotFound` and `AcceptsUnlisted` are for `RawRequest`
methods only: a structured request is validated against the options before `Handle` runs, so the Function controller
rejects both flags in the declarations and managed responses of structured methods (a `RawResponse` passes through
unchanged). `ValidateParamDependencies` rejects a dependency on an unknown
selector, on the selector itself or through a cycle; `JobParamID` is accepted even where the framework adds no job
selector. Managed Function publication and responses reject invalid declarations.

`FunctionResponse.RowLinks` adds `row_links` to managed data responses, never to info: actions that open another
Function of the same node with selections taken from a row column or a request selector. `ValidateRowLinks` checks
them against the response's columns and final selectors, after declaration and handler parameters are merged and the
job selector is added; an invalid link fails the response with 500. A `RawResponse` producer writes `row_links` into
its own envelope; `RowLinks` is ignored there. Wire semantics belong to the
[Function contract](../../../plugins.d/FUNCTION_UI_DEVELOPER_GUIDE.md#selector-relationships) and its
[row links section](../../../plugins.d/FUNCTION_UI_DEVELOPER_GUIDE.md#row-links-and-comparisons).

## Tree rows

`ColumnMeta.TreeParent` (and `Column.TreeParent`) serializes as the column's `tree_parent`: the column holding each
row's parent, as the parent row's `UniqueKey` value, so the dashboard can draw the declaring column as a tree.
`ValidateTreeParent` requires at most one declaration, naming another column, and a `unique_key` column; the Function
controller answers a managed data response that fails it with 500. Wire semantics belong to the
[tree rows section](../../../plugins.d/FUNCTION_UI_DEVELOPER_GUIDE.md#tree-rows) of the Function contract.

## Time charts

`FunctionResponse.TimeChart` adds one chart over time to a managed data response, never to info: stacked bars that the
handler computed, such as the sessions of each query of the table. The handler sets the start, the width and the number
of the bars, and the series in stacking order with one value for each bar. `math.NaN()` is a bar without data, which is
not 0. The framework writes the chart as `histogram`, in the format of log histograms, and answers a response with a
chart that fails `ValidateTimeChart` with 500. A `RawResponse` producer writes `histogram` into its own envelope;
`TimeChart` is ignored there. Wire semantics belong to the
[time charts section](../../../plugins.d/FUNCTION_UI_DEVELOPER_GUIDE.md#time-charts) of the Function contract.

## Topology focus metadata

`ParamConfig.Focus` declares optional roots/depth roles for aggregate-first topology focus. `RequiredParam` clones
the descriptor and nested slices so emitted metadata does not share mutable ownership with declarations.
`ValidateFocusParams` checks role uniqueness, canonical sentinel options, depth values and traversal declarations;
managed Function publication and responses reject invalid declarations. Data-bound references are checked by
`topologyv1.ValidateDecodedResponse`, not by metadata-only discovery. The descriptor changes neither parameter
resolution nor direct filtering. Wire semantics belong to the
[topology contract](../../../plugins.d/FUNCTION_TOPOLOGY_DEVELOPER_GUIDE.md#aggregate-first-focus).

## Process Function providers

Use `agent.Config.ProcessFunctions` (or `composition.Config.ProcessFunctions`) for
Functions whose handler and data belong to the plugin process. By default these
Functions remain queryable even with all collectors disabled. Each `funcapi.ProcessFunctionProvider` has a stable
`ID`, a `Functions func() []FunctionConfig` callback and a `NewHandler func() MethodHandler`
factory, or a `NewHandlerWithContext func(ProcessFunctionContext) MethodHandler` factory.
Exactly one factory is required.
The default public name is `ID:method`; `FunctionName` and `Aliases` retain their normal meaning.

For example, the command composition root can inject an existing history reader.
In this schematic example, `historyfunc` represents your handler package and
`historyReader` represents your process-owned history reader:

```go
agent.Config{
    ProcessFunctions: []funcapi.ProcessFunctionProvider{{
        ID: "history",
        Functions: func() []funcapi.FunctionConfig {
            return []funcapi.FunctionConfig{{ID: "events", RawRequest: true, ManagedInfo: true, HasHistory: true}}
        },
        NewHandler: func() funcapi.MethodHandler { return historyfunc.New(historyReader) },
    }},
}
```

Use the context-aware factory when a process Function needs framework-owned configured vnode identity.
`ProcessFunctionContext.LookupVnodeGUID(name)` resolves the exact configuration name to its canonical GUID,
including vnodes without running jobs or acquired metadata. It reads current committed configuration on every
call; it does not retain removed names or interpret display hostnames as names. The lookup is concurrency-safe,
read-only and owned by that run generation. Handlers MUST NOT close it or retain it beyond Cleanup.
Production composition supplies the lookup; direct controller construction without composition supplies an empty
context. These are selection capabilities, not trusted request host context or per-vnode authorization.

The command MUST provide a fresh handler and declarations for each run generation.
Callbacks run under the existing Function containment authority. Handler `Cleanup`
MUST release only generation-owned resources; it MUST NOT close injected process stores.
The command MUST wait for clean process termination before closing those stores.
A shutdown error means physical callbacks or cleanup may remain; callers MUST retain their
resources or exit the process rather than assume the error established a join barrier.
Restart withdraws old routes and waits for the provider's physical ownership before
constructing its replacement. Noncooperative work retains the existing quarantine and
process-restart-required behavior.

Providers share the existing catalog, dispatcher, publication, access flags, raw requests
and managed metadata. They have no framework `__job` parameter. Duplicate provider IDs
are invalid; providers and collectors MAY share an ID if their public names differ.
Provider primary names and aliases are reserved even while initially unavailable;
collisions with other providers, declared collector Functions or private routes fail
before publication. Later instance declarations are checked against the same reservations.

Set `RunningJobModule` to a collector module name when the provider serves a process-wide
view of running jobs. For example, both HA providers specify `"group"`. The first job to
reach publication after startup makes the providers eligible. Detaching the last job
withdraws their routes. If the last runtime exits before detach, new requests return
404 and a late availability result cannot republish the routes. An absent or disabled
module keeps them hidden. Handlers and name reservations survive these transitions.
The dependency alone does not make `function_only` valid for the module.

`Available` uses the existing process tick even without scheduled jobs. It can delay
the first publication of a method. Once published, false results do not withdraw
the method or prevent dispatch. If the last required job leaves, eligibility starts
again with the next running job and the latest availability observation.

An enabled plugin with providers remains running with zero enabled collectors and skips
collector discovery. Plugin `enabled: false` still disables everything. Omitting providers
preserves the existing empty-module shutdown and collector selection behavior.
`Creator.AgentFunctions` remains appropriate for intentionally module-bound APIs: it
requires its collector module to be selected, but does not require a running job.
`SharedFunctions` and `InstanceFunctions` remain job-backed.

## Input and response ownership

Raw input and raw output are independent choices:

| Declaration / response | Handler | Response owner |
|---|---|---|
| Default | `MethodParams` then `Handle` with resolved selectors | Framework wraps `FunctionResponse` |
| `RawRequest: true` | `HandleRaw` with the complete input | Framework wraps `FunctionResponse` |
| Any handler returning `RawResponse` | As declared | Handler or SDK supplies the complete envelope |

The framework MUST pass `RawResponse` through without adding selectors, history,
presentation or table fields. It ignores the other `FunctionResponse` fields in
that case. Use this for an SDK that already implements the Function protocol.

For managed responses, declaration `RequiredParams` are merged with handler
parameters by ID. Handler entries replace matching entries and append new ones.
Shared Functions on per-job collectors get a framework-owned `__job` selector (`JobParamID`);
handlers MUST NOT supply it. The framework keeps its own selector if one is supplied.
Agent Functions, instance Functions and single-instance shared Functions have no
framework job selector.

`HasHistory` advertises time-range support in managed info and data responses;
it defaults to false. `AcceptedParams` advertises additional input names, such as
`after`, `before` and `query`. It requires `RawRequest`: structured handlers receive
only resolved selector values and cannot access these extra inputs. The framework
combines those names with required selector IDs without duplicates. These declarations do not implement filtering,
storage, parsing or validation of extra inputs; the handler owns those semantics.

## Reading raw inputs

`ParseRawParams` reads the named inputs of a `RawMethodRequest`. A name takes its value from the first source that
has it: `key:value` or `key=value` arguments, then the payload `selections` object, then top-level payload fields.
In an argument, the first `:` or `=` separates the key from the value. A non-empty payload must be a JSON object.
The returned `RawParams` provides:

- `Has(name)` reports whether the request supplied the name, including an explicit empty or null value.
- `String(name)`: one string, or a one-element string array (a single selection); `""` when absent.
- `TimeRange(now)`: `after` and `before` as Unix seconds, nil when absent. Values are integer seconds in years 1-9999.
  As in the [query API](../../../web/api/queries/README.md), `before <= 0` is relative to now and a negative `after`
  is relative to `before` (or to now without `before`).
  `after` greater than `before` is an error.
- `QueryMatcher()`: `query` compiled as a [simple pattern](../matcher/README.md), nil when absent or blank.

Errors are client input errors with messages suitable for a 400 response. Handlers keep their own selector
validation and choose the order of checks. Declare the inputs with `AcceptedParams` using `ParamAfter`,
`ParamBefore` and `ParamQuery`.

## Info for structured methods

For a shared Function with a job selector, structured `info` without an explicit `__job` returns declaration metadata
and the available jobs without calling `MethodParams` or `Handle`. This keeps job discovery available even when a
source cannot be queried. Agent, instance and single-instance structured Functions retain declaration-only info
by default.

With an explicit `__job`, the framework resolves that running job and calls `MethodParams` under the same cancellation,
availability and containment rules as data requests. It merges the result with declaration parameters and the
framework-owned job selector, then returns metadata only. It does not call `Handle` or validate secondary selector
values: a client may need this metadata to replace a selection that is unsupported by the new job.

A structured method MAY set `DynamicInfo: true` to use `MethodParams` for bound info as well, under the same
containment and cancellation rules. Job-backed bound methods fall back to declaration-only info when no running,
available job exists; an error from an active handler is returned, not hidden by that fallback. Unselected shared
multi-job info stays static even when this flag is enabled. `DynamicInfo` is not valid with `RawRequest`; raw methods
use `ManagedInfo` instead. Methods exposing cached choices should keep discovery free of collection or rendering;
for example, SNMP topology reads its cached managed-device targets for info without building the graph.

`MethodParams` may perform source I/O or use existing collector caches. A nil result preserves declared parameters;
an error fails the metadata request. This exposes the handler's existing discovery semantics, not an atomic snapshot
or a guarantee that the source is ready to return data. Data requests continue to discover and validate parameters
normally.

A handler whose `MethodParams` queries the source MAY implement `MethodTimeoutHandler`. The controller then runs
`MethodParams`, parameter validation and `Handle` under one context, which ends when the method's timeout has passed
or earlier, when the request ends; a raw-request method runs only `HandleRaw` under it. Discovering the parameters
does not add a second timeout to the request. If the method's timeout passes while `MethodParams` runs, the
controller answers 504 without answering `info`, validating the request or calling `Handle`, and adds the error
`MethodParams` returned, if any, to the message; that error SHOULD name the setting that controls the timeout. A
request whose own deadline passes, or which is cancelled, before its handler returns gets 504 (`Deadline exceeded.`)
or 499 (`Request cancelled.`), whatever the handler returns.

One handler serves several requests at the same time, and a request that ends early does not affect the others. The
handler SHOULD return soon after its context ends. If it is still running 15 seconds after its request was cancelled or
timed out, new requests to the handler get 503 until it returns. A panic closes the handler until its job restarts, or
until the plugin restarts when the handler has no job. In both cases the job stays selectable.

Clients SHOULD request scoped info when the selected job changes and reconcile dependent selections before querying
data. The JSON schema and transport are unchanged. Unselected multi-job bootstrap remains declaration-only;
opted-in bound info may include additional cached choices without a new client request. Older agents may return
only static declarations for scoped or bound info, so clients MUST still handle
data-request errors without presenting results from the previous job as current.

## Info for payload-aware methods

Existing raw-input methods receive `info` in `HandleRaw`.

A raw-input method MAY set `ManagedInfo: true` to use framework-managed bootstrap
and scoped metadata. `ManagedInfo` requires `RawRequest`.

1. For a shared Function with a job selector, `info` without a selected `__job`
   returns declaration metadata and the available jobs. It does not invoke a
   handler, so an unavailable source cannot prevent choosing another job.
2. The client sends `info` again with an explicit `__job`. The framework resolves
   that job and invokes `HandleRaw` with `Info: true`, preserving the original
   arguments and payload. The handler returns domain selectors, such as service
   choices, in `FunctionResponse.RequiredParams`.
3. The framework merges those selectors with the declaration and job selector,
   adds declared history and accepted inputs, and emits metadata only. Columns,
   rows and chart data are omitted from managed info; declared presentation is
   included. Help uses the handler override when supplied, otherwise the declaration
   or generated default. Errors and complete `RawResponse` envelopes retain their normal paths.

For bound methods without a job selector, opted-in `info` invokes their handler
directly. Data requests retain normal routing, including the default job when
`__job` is omitted. Selecting a job does not bypass cancellation, containment or
job availability checks.

For example, a payload-aware method can declare:

```go
funcapi.FunctionConfig{
    ID:             "events",
    Help:           "Query source events",
    RawRequest:     true,
    ManagedInfo:    true,
    HasHistory:     true,
    AcceptedParams: []string{"after", "before", "query"},
}
```

Its `HandleRaw` supplies source-specific metadata when `req.Info` is true and
query results otherwise. It SHOULD return ordinary `FunctionResponse` values
when using the managed contract; it need not construct framework metadata.

Response schemas are owned by
[`FUNCTION_UI_SCHEMA.json`](../../../plugins.d/FUNCTION_UI_SCHEMA.json).
