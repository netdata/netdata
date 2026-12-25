# Go Helper Packages For go.d Collectors

Use existing helper packages before adding collector-local plumbing. A helper is not better because it is shared; it is
better when it gives users the same configuration shape, the same safety behavior, or the same testable parsing path as
other collectors.

This guide covers helper surfaces used by go.d collectors across:

- `src/go/pkg/*` for shared Go packages used beyond go.d;
- `src/go/plugin/go.d/pkg/*` for go.d-specific helpers;
- `src/go/logger` for the logger embedded through `collectorapi.Base`.

It is not an exhaustive API reference. Before adding a local helper, search these roots for an existing package that
already owns the behavior.

## Helper Roots

| Need | Start with |
|---|---|
| V2 metrics, metric stores, host scopes | `src/go/pkg/metrix` |
| Duration, tri-state and enum config option types | `src/go/pkg/confopt` |
| HTTP request/client config | `src/go/pkg/web` |
| TLS config outside HTTP | `src/go/pkg/tlscfg` |
| Configured credential-file reads | `src/go/pkg/credentialfile` |
| Prometheus exposition parsing | `src/go/pkg/prometheus` |
| Metric name/label replacement and filtering | [`src/go/pkg/relabel`](/src/go/pkg/relabel/README.md) |
| User selector/matcher grammar | `src/go/pkg/matcher` |
| Collector logging and log limiting | `src/go/logger` |
| Function request/response helpers | `src/go/pkg/funcapi` |
| Topology payloads | `src/go/pkg/topology/v1` |
| Agent API / chart emission payloads | `src/go/pkg/netdataapi` |
| TCP/UDP/Unix line-protocol clients | `src/go/plugin/go.d/pkg/socket` |
| Command execution | `src/go/plugin/go.d/pkg/ndexec` |
| Long-running sampling commands | `src/go/plugin/go.d/pkg/streamexec` |
| Log-file readers/parsers | `src/go/plugin/go.d/pkg/logs` |
| Journal-backed event history with a logs Function | `src/go/plugin/go.d/pkg/eventjournal` |
| IP range parsing | `src/go/plugin/go.d/pkg/iprange` |
| Shared reverse-DNS lookup/cache | `src/go/plugin/go.d/pkg/reversedns` |
| SQL query/scan helpers | `src/go/plugin/go.d/pkg/sqlquery` |
| Database connections from a DSN | `src/go/plugin/go.d/pkg/mysqldsn`, `src/go/plugin/go.d/pkg/pgdsn`, `src/go/plugin/go.d/pkg/mssqldsn`, `src/go/plugin/go.d/pkg/oracledsn` |
| Single-connection SQL pools | `src/go/plugin/go.d/pkg/sqlpool` |
| Cloud auth config/credentials | `src/go/plugin/go.d/pkg/cloudauth` |
| Profile-catalog loading (YAML profiles, stock/user dirs) | `src/go/plugin/go.d/pkg/profilecatalog` |
| Ping probing | `src/go/plugin/go.d/pkg/pinger` |
| SNMP utilities | `src/go/plugin/go.d/pkg/snmputils` |
| SNMP device identity and profile metadata | `src/go/plugin/go.d/collector/snmp/ddsnmp` |
| Kubernetes client helpers | `src/go/plugin/go.d/pkg/k8sclient` |
| Docker host helpers | `src/go/plugin/go.d/pkg/dockerhost` |
| Test helpers for collectors | `src/go/plugin/go.d/pkg/collecttest` |
| Legacy V1 metric helpers | `src/go/pkg/stm`, `src/go/plugin/go.d/pkg/oldmetrix` |

## Config Option Types

Use `src/go/pkg/confopt` for common configuration value types.

When:

- users configure durations that should accept strings such as `5s`, `30m`, or numeric seconds;
- code or configuration needs byte sizes with explicit units such as `128MiB`;
- users need explicit `auto` / `enabled` / `disabled` behavior instead of a plain boolean;
- an option takes one of a fixed set of string values, with a default that an empty or omitted value means;
- a migration needs to preserve legacy pointer-boolean semantics without keeping pointer plumbing in new code.

Why:

- `confopt.Duration` and `confopt.LongDuration` centralize YAML/JSON duration parsing and formatting;
- `confopt.ByteSize` accepts numeric bytes or SI/binary unit strings and marshals a lossless string. Use
  `128 * confopt.MiB` in Go and `.Bytes()` at I/O boundaries. `MB` means 1,000,000 bytes; `MiB` means 1,048,576.
  Signed decimal quantities are supported; fractional bytes, mixed units, exponents and int64 overflow are rejected;
- `confopt.AutoBool` makes tri-state behavior explicit and schema-friendly;
- `confopt.Enum` decodes and encodes an empty value as its default, and `Validate` reports the allowed values;
- collectors avoid ad hoc parsers and inconsistent boolean defaults.

## HTTP Collectors

Use `src/go/pkg/web` for HTTP-based collectors.

When:

- the collector talks to an HTTP or HTTPS endpoint;
- users need the normal Netdata HTTP options: `url`, timeout, redirects, proxy, basic auth, bearer token file, headers,
  body, method, and TLS fields;
- the collector builds repeated requests against the same endpoint.

Why:

- `web.HTTPConfig` embeds `web.RequestConfig` and `web.ClientConfig` so HTTP collectors expose the same option surface;
- `web.NewHTTPClient(ctx, c.ClientConfig)` applies timeout, TLS, proxy, redirect, and HTTP/2
  behavior consistently, with a default 64 MiB response-body ceiling;
- the client authenticates to the proxy: `proxy_username` and `proxy_password` are `ClientConfig` fields. When both are
  set they replace any credentials in `proxy_url` or the proxy environment variables, and never reach the endpoint.
  A `Proxy-Authorization` header from `headers` takes precedence for an `http://` endpoint. `force_http2` requests use
  no proxy;
- `web.NewHTTPRequest(ctx, c.RequestConfig)` and
  `web.NewHTTPRequestWithPath(ctx, c.RequestConfig, path)` apply user agent,
  authentication, headers, body, and safe path joining. Both read `bearer_token_file`, so do not build a request in
  `Init()`: an `Init()` error is not retried, and a token file that appears later would leave the job failed. Check the
  URL there with `web.ParseURL(c.URL)`;
- `web` removes the password of `url` and `proxy_url` from its errors, and creates no request for a `url` in which a
  user name and password cannot be recognized, such as one without `http://`. The job log and the dynamic configuration
  reply show a collector's error as it is, unless the job uses secret references. In a collector's own errors and log
  lines:
  - print `req.URL.Redacted()` for a request and `c.RedactedURL()` for the configured `url`, not `req.URL` or `c.URL`;
  - keep secrets in query parameters, such as `api_key`, out yourself. `Redacted()` and `RedactedURL()` hide only the
    password in `user:password@host`;
  - parse the configured `url` with `web.ParseURL` before changing it. The error of `url.Parse` quotes the URL with its
    password;
  - leave the URL out of the error when `web.NewHTTPRequest` fails. Its cause is enough;
- special characters in the user name or password of `url` and `proxy_url` must be percent-encoded. `web` cannot
  recognize every URL that breaks this rule: `http://user:12/x@host` is a valid URL for the host `user` and port 12.
  Errors show such a `url` in full, and the part read as the host of such a `proxy_url`.

Pattern:

```go
type Config struct {
    web.HTTPConfig `yaml:",inline" json:""`
}
```

Use `src/go/pkg/tlscfg` directly only when the collector is not HTTP-based but still needs TLS, such as Redis or
x509-style checks. HTTP collectors should get TLS behavior through `web.HTTPConfig`.

### HTTP response limits

`web.NewHTTPClient` limits bytes read from each response to `web.DefaultResponseBodyLimit` (64 MiB) by default.
Set `web.ClientConfig.ResponseBodyLimit` in code, for example `128 * confopt.MiB`, to select a different limit.
Zero or negative values use the default; there is no unlimited mode. The field is excluded from YAML/JSON, so this
does not expose an operator option. Exactly-at-limit bodies are accepted. Overflow errors match
`web.ErrResponseTooLarge` with `errors.Is`; `errors.As` can retrieve `*web.ResponseBodyLimitError` and its byte limit.
The bound applies to the body returned by the transport, including automatic gzip decompression, without changing
headers or content. A parser that stops early can succeed; cleanup is bounded but does not validate unread content.
This is not a bound on decoded objects, retained buffer capacity, aggregate jobs or total process memory.

When accepting an arbitrary HTTP client, obtain its policy with `web.HTTPClientResponseBodyLimit(client)` once per
fetch and call `web.LimitResponseBody(body, limit)` before deferring `web.CloseBody`. An explicit decompressor MUST
also wrap its output with `web.LimitResponseReader(reader, limit)`; a bound on the
compressed input alone does not stop expansion. Keep these limits before any full-body allocation. Existing stricter
protocol limits remain valid.

Transport adapters MUST forward `ResponseBodyLimit() int64` to preserve a wrapped client's selected policy.
Unknown clients use the default in acquisition helpers. To tune an arbitrary transport, assemble it with
`web.NewHTTPClientWithTransport`. Known nested transports use the stricter policy; wrapping an already bounded
body cannot raise its existing limit. Configure the policy before making requests.

For custom HTTP/1 dialing, build with `web.NewHTTPTransport`, configure the transport, then call
`web.NewHTTPClientWithTransport`. That assembly applies the response limit, timeout and redirect policy; TLS, proxy
and protocol selection belong to the supplied transport. Do not assert or unwrap the transport of a bounded client.

SDK coverage depends on supported injection points. Cato's supplied client bounds explicit gzip before SDK parsing;
Redfish retains its stricter acquisition policy. Pango requires a concrete `*http.Transport`, so PAN-OS uses the raw
builder and is outside the shared response-size guarantee. Independently constructed cloud, vSphere and Kubernetes
SDK clients are also outside this guarantee; a lifetime byte cap is inappropriate for Kubernetes watch streams.

Response-limit tests SHOULD prepare large bodies, including gzip compression, before starting HTTP requests. Serve
each prepared body with one write: many small HTTP chunks feeding a large JSON value amplify decoder buffer checks
under `-race`, and fixture compression can exhaust a client's deadline. Keep exact-limit, overflow, recovery, and
above-default override coverage. Client test matrices SHOULD use KiB-scale policies; `pkg/web` tests retain the
full-size boundaries. Check default and above-default policy propagation separately. To verify a client's own
enforcement, supply a pass-through transport that advertises a small `ResponseBodyLimit()` without limiting reads.

### Configured credential and TLS files

HTTP helpers handle credential files internally. `web.NewHTTPClient(ctx, cfg)` returns a standard `*http.Client`;
`web.NewHTTPRequest(ctx, cfg)` and `web.NewHTTPRequestWithPath(ctx, cfg, path)` return standard requests. Callers do not
pass or own a reader. Ordinary test/custom transports can be passed directly to clients and `web.DoHTTP`.
Keep `web.DoHTTP(client)` response/parsing helpers per use; their `OnNokCode` callback is mutable.

Each configured file operation uses its own reduced-authority helper on Unix. Requests without a bearer file start no
helper process. `tlscfg.NewTLSConfig(ctx, cfg)` reads each configured CA/cert/key file independently. SDK/RPC HTTP consumers
use the shared construction paths above. Cookie collection calls `Stat` and conditionally `Open`/parse; it closes the
stream before returning. No helper process is retained between operations.

On Unix the operation uses a reduced-authority helper. Windows retains the service account's file authority. Helpers
fail closed and never fall back to elevated local reads. The Unix helper is `nd-run` in `buildinfo.NetdataBinDir`
(`/usr/sbin` unless the build sets it), so a standalone `go build` used for local testing fails every configured file
read until that directory holds `nd-run`; link with
`-X github.com/netdata/netdata/go/plugins/pkg/buildinfo.NetdataBinDir=<dir>` to point at one.

Pass the current Init, collection or Function context before reading a file. Do not retain reader state in a job, HTTP
client, configuration or context, or cache bearer contents.

Bearer tokens are read on every request. CA files, and certificate/key files when both are configured, retain the
`safefile` contract: validate the opened object as regular, accept symlinks to regular files and read at most 1 MiB.
`ReadAll` and streaming `Open` support existing unbounded input policies; they do not implicitly adopt that limit. Cookie
files retain per-collection `Stat`, reload on mtime changes and streaming parsing. Errors must not contain file contents
or parser fragments derived from credential input.

Use `credentialfile.Read`/`ReadAll` for new configurable credential paths. `safefile` is descriptor validation, not a
privilege boundary. Do not add preflight checks followed by `os.ReadFile`. Unit tests may use private stateless
read seams and `testutil.New()` from `pkg/credentialfile/testutil` for synthetic fixtures; public APIs use the real
credential-file boundary.

This boundary covers explicit native credential-file options. SDK default credential chains and database DSN processing
retain their existing behavior.

## Collector-owned State Files

Place new state files under `pluginconfig.StateDir()` joined with a collector-specific subpath. When migrating
existing files, preserve their path semantics. For example, the SMBIOS memory baseline uses the literal directory
name, including any trailing whitespace.

Use `src/go/pkg/safefile` for no-follow bounded reads, randomized exclusive replacement, verified directory creation
and descriptor-based permission changes. Its configured-input `Open`/`Read` APIs retain symlink following; state uses
`ReadNoFollow`. See [the API and durability contract](../../../pkg/safefile/README.md).

`Replace` syncs the temporary file and renames it; the caller MUST sync the directory afterwards. A failure after
rename means publication is visible but durability is uncertain, which recovery code must distinguish from an
unpublished write. Parsing, ownership, lifetime locks and parent-directory durability remain the caller's policy.
State directory ancestry must remain trusted and stable; these helpers are not a privilege boundary.

## Prometheus Endpoints

Use `src/go/pkg/prometheus` when the upstream endpoint exposes Prometheus text format.

When:

- the collector scrapes `/metrics` or another Prometheus exposition endpoint;
- the collector needs to parse metric families or sorted series;
- the collector needs a bounded selector for metric names.

Why:

- it reuses `web.RequestConfig` and `*http.Client`;
- it handles Prometheus text parsing and gzip responses;
- selectors avoid parsing or processing metric families the collector will not use.

Pass the HTTP client to `prometheus.New(client, request)` or
`prometheus.NewWithSelector(client, request, selector)`. Use `ScrapeContext(ctx)`, `ScrapeSeries(ctx)` or
`ScrapeSamples(ctx)` so cancellation reaches the bearer read as well as the HTTP request.

HTTP scraping bounds both the response stream and explicitly decompressed gzip output to the supplied client's
policy, defaulting to 64 MiB for unknown clients. Overflow fails the scrape before parsing. This does not
change the separate local-file input path or imply a bound on parser memory.

Do not hand-roll text exposition parsing in a collector.

## Metric Relabeling

Use `pkg/relabel` for Prometheus-compatible transformations of metric names and labels. Its `Record` excludes
values and types, which remain owned by the caller. Reuse a compiled `Processor` or name-matched `Pipeline`
serially; retain collector-specific validation and typed-family integrity checks at the caller boundary.
See the [shared relabel contract](/src/go/pkg/relabel/README.md) for ownership, drop behavior, and rule syntax.

## Selectors And Matchers

Use `src/go/pkg/matcher` for user-facing include/exclude or selector fields.

When:

- users select entities by name, ID, interface, queue, topic, or similar labels;
- the selector syntax can be glob, regexp, string, or simple patterns;
- negative matches such as `!*test* *` are sufficient.

Why:

- users get one matcher grammar across collectors;
- tests can cover selector behavior without custom parser logic;
- existing logical matchers can combine conditions when needed.

Do not invent a selector language unless the upstream API requires one. Prefer a single simple-pattern field for simple
cases; add separate include/exclude fields only when the user problem needs that shape.

Do not use `src/go/pkg/selectorcore` for user-facing collector selectors. It is the lower-level selector metadata/parser
surface used by template and selector engines, not the normal collector selector helper.

## Limited Logging

Collectors embed `collectorapi.Base`, which embeds `*logger.Logger`. Use the logger's built-in limiting before adding
collector-local rate-limit state.

When:

- an error can repeat every collection cycle;
- a partial failure is useful to report but would spam logs;
- a one-time notice or warning is enough.

Why:

- in go.d jobs, `c.Once(key).Warningf(...)` is cycle-local because the runtime resets `Once` state each `runOnce`; it is
  useful for suppressing duplicate messages inside one cycle only;
- `c.Limit(key, n, window).Warningf(...)` logs at most `n` messages per key per window and is the right default for
  cross-cycle spam control;
- the limiter is shared through the collector logger and already used by modern collectors such as Cato Networks,
  PAN-OS, and vSphere.

Pattern:

```go
c.Limit("mycollector:operation:error", 1, time.Hour).
    Warningf("operation failed: %v", err)
```

Use stable keys. Include the operation and bounded error class when needed, but do not put unbounded IDs, URLs, query
strings, customer names, or raw provider messages in the key.

`Limit` keeps the first `n` messages of each window. When one key carries a summary of several conditions, build it
from every current condition on every cycle, including conditions found only when cached state is refreshed: a summary
that includes such a condition only on refresh cycles is rarely the one that gets logged.

Custom warning gates are justified only when the built-in count-per-window semantics are not the right behavior, for
example when logging only on state transitions. Document that reason in the PR description or design note so reviewers
can see why the built-in limiter was not enough.

## Socket Clients

Use `src/go/plugin/go.d/pkg/socket` for simple TCP, UDP, or Unix-socket line-protocol collectors.

When:

- the collector connects to a local or remote socket and sends text commands;
- the response is processed line by line;
- the collector needs shared timeout, TLS, and max-read-line behavior.

Why:

- socket address parsing is shared across collectors;
- connect, command, read, disconnect, deadline, and line-limit behavior stay consistent;
- tests can use the helper's fake TCP/UDP/Unix servers instead of custom socket harnesses.

Do not hand-roll socket dial/read loops for common line-oriented protocols.

## External Commands

Use `src/go/plugin/go.d/pkg/ndexec` for collectors that execute binaries.

When:

- the collector needs a local command output;
- the command should run through Netdata's helper wrappers;
- the command may need privilege through `ndsudo`;
- tests need to stub helper paths.

Why:

- arguments are passed without a shell;
- timeouts and context cancellation are handled, and end the command's whole process tree (its process group on Unix,
  its Job Object on Windows), not only the command;
- stderr snippets are bounded;
- helpers integrate with Netdata's execution model.

Use:

- `RunUnprivileged` / `RunUnprivilegedWithOptions...` for unprivileged commands;
- `UnprivilegedCommandContext` when callers need to own stdio and output limits, such as secret file reads;
- `RunNDSudo` for commands exposed through `ndsudo`;
- `RunDirect` only when direct execution is intentionally required;
- `FindBinary` for PATH/default-path discovery.

Do not call `exec.Command` directly unless the helper cannot support the case and the reason is documented.

`UnprivilegedCommandContext` returns an unstarted `*exec.Cmd` using the same helper discovery as the Run APIs. The
caller MUST configure stdio, start it with `StartCommand` and wait with the function that returns, and MUST supply a
context deadline when execution needs a timeout. `StartCommand` gives any `exec.CommandContext` command the Run APIs'
cancellation; a command started with `Start` or `Run` is not contained. Construction does not log arguments or output.
Secret consumers MUST bound stdout and discard stderr: the Run APIs buffer stdout and include stderr snippets in errors,
so they are unsuitable for secret output without caller-owned handling.

For a command that must own descendant cleanup, one-shot or persistent, use `StartUnprivilegedProcess` with
`ProcessOptions` file descriptors. Nil stdio uses the null device. The caller owns its pipe ends; the returned
`Process` exclusively owns cancellation, termination and reaping. Call `Wait` to join it or `Close` to terminate
and join; both permit repeated/concurrent calls. Completion joins the leader and termination requests, not each
descendant independently. End of output and `Wait` completion are unordered: the leader's exit usually closes its
pipe end first, while a descendant still holding it can keep the pipe open after `Wait` returns. A caller reporting why
a streaming command stopped takes the cause from `Wait`, not from the end of output. Leader exit also requests
termination of contained descendants. Do not build
this contract by calling a raw command's `Cancel` after `Wait`: a reaped Unix PID/process-group ID can be reused.

`RunNDSudo` keeps its timeout even though ndsudo runs the command as root, which an unprivileged plugin cannot signal:

- at the timeout it terminates the command where permitted and closes its output, so a command that keeps writing
  dies of SIGPIPE, unless it handles SIGPIPE or EPIPE itself;
- it returns the timeout error (`context.DeadlineExceeded`) at most 250 ms later, even if the command still runs;
  that command is reaped when it ends;
- from the timeout until that command exits, a new call with the same command and arguments fails at once with
  `ErrPreviousRunNotExited`, so a command that hangs on every call does not accumulate root processes. Calls already
  running and other command lines are not affected;
- where the plugin may signal root processes, descendants that outlive the command end with it, as with
  `StartNDSudoProcess`.

For a long-running command exposed through `ndsudo`, use `StartNDSudoProcess`. It gives the same ownership, but
ndsudo runs the command as root, and an unprivileged plugin cannot signal it:

- the kernel-denied termination is not reported as an error;
- with a pipe as `Stdout` whose read end only the caller holds, the command ends when it exits or dies of SIGPIPE at
  its next write after the caller closes that read end (ndsudo restores the default SIGPIPE disposition before exec).
  A command that handles SIGPIPE or EPIPE itself, or stops writing, keeps running as root;
- root descendants that outlive the command are neither terminated nor reported;
- until the command ends, `Wait` and `Close` block, so the caller MUST close that read end and bound its own wait;
- a plugin allowed to signal root processes terminates the command and its descendants as `StartUnprivilegedProcess`
  does.

Unix tests reproduce the unprivileged case with a same-user fake through `DenyNDSudoSignalsForTests`, which sets
process-wide state.

The owned API supports Linux, macOS, FreeBSD and Windows 10 or later. Unix exit observation keeps the group leader
unreaped until group termination is permanently disarmed. Descendants MUST remain in that process group; this is
lifecycle containment, not a sandbox against a script deliberately creating another session/group. Windows uses a
Job Object assigned during process creation, with no breakaway permission. Containment/setup failures fail startup
without an uncontained fallback. File stdio avoids copier goroutines waiting on a descendant's inherited stream.
The existing `exec.Cmd` constructors retain their existing behavior; they do not provide this ownership guarantee.

For Linux commands that may create detached groups, use `StartUnprivilegedProcessTree` instead. It uses an
opt-in per-run `nd-run` subreaper which stays alive independently of the command, terminates remaining children
when the command exits or cancellation is requested, and reaps adopted descendants. Before launch the supervisor
sets and verifies inherited `no_new_privs`, so setuid/setgid exec and file capabilities cannot regain privileges
that prevent it from signaling the payload. Failure refuses launch. `StartUnprivilegedProcessTree` takes `TreeOptions` (stdio plus optional `Completion`). `Wait` returns a `TreeResult`:
`Err` includes command, cancellation, setup, supervisor and completion-protocol failures; it is not exclusively the
payload result. `Drained` records verified descendant cleanup independently of `Err`. A failed
command can still be drained. Command stdout/stderr never supplies completion evidence; a private descriptor carries
the helper's terminal frame and the Go owner also joins the helper. The payload cannot inherit control/status descriptors.

A caller MUST retain its resource/admission ownership when `Drained` is false and stop further execution, rather than
retry or release files as though the tree finished. `ErrTreeNotDrained` identifies missing/invalid completion evidence.
Unexpected supervisor loss is a fatal containment failure, not a guarantee that survivors have stopped. Fail-stop does
not prevent a service manager restarting alongside those survivors; this is lifecycle ownership for trusted commands,
not hostile-script isolation or restart-proof containment.

Context cancellation and `Close` request drainage without killing the supervisor. Concurrent/repeated `Wait` and
`Close` return the same result. Cleanup has no artificial success timeout: a live uninterruptible descendant can keep
it unfinished. A host shutdown deadline must handle this as incomplete cleanup/fail-stop. Stdio follows `ProcessOptions`
and remains caller-owned. Existing `Process` and command constructors retain their previous contracts.

The stronger API is Linux-only and requires supported subreaper/wait behavior, readable procfs child enumeration
(`CONFIG_PROC_CHILDREN`), readable self-descriptor enumeration, and a procfs PID namespace compatible with the caller. The helper validates those prerequisites
before starting the payload. Child enumeration discovers signal candidates; only kernel wait exhaustion proves drain.
A verified setup refusal before payload launch returns `ErrTreeSupervisionUnavailable` with `Drained=true`.
Unverifiable setup or an incompatible/older helper returns `ErrTreeNotDrained`; no payload completion is assumed.
Unsupported platforms return `ErrTreeSupervisionUnsupported`, and a missing helper fails at Start. There is no
signal-only fallback. The target uses the existing minimal environment and privilege reduction policy.

For restart-persistent resource ownership, Linux callers can use `CreateTreeCompletion(path)` to create a fresh,
durable private directory and unique invocation ID. Persist the resource-to-`ID()` binding before passing it in
`TreeOptions.Completion`. Close the caller's handle after Start; the supervisor holds its own descriptor. The helper
publishes matching completion only after ECHILD, before writing the status pipe, and prevents invocation reuse.
`ReadTreeCompletion(path, id)` returns true only for matching proof after the helper has finished record I/O. False
means pending/publishing; any error means uncertainty. None permits releasing ownership. A true result permits
resource/record retirement under the caller's own coordination. The helper must live outside the retained resource.
The record is not a command result, lease expiry or hostile-same-account security boundary. Partial creation errors
leave files for the caller to account/clean, with no execution started. Never retry an invocation with the same record.
The C protocol and lost-proof limitations are documented in `src/collectors/utils/README.md`.

For the explicitly supervised privileged allowlist (currently only `tegrastats`), create an immutable
`ndexec.NewAcquisition(collectorNamespace, normalizedJobName)` once per job. An empty name has a distinct anonymous
identity; do not invent a named sentinel or recompute the key from mutable configuration. Both
`Acquisition.StartNDSudo(ctx, opts, command)` and `Acquisition.StartUnprivileged(ctx, opts, path, args...)` acquire the
same process-local owner before spawning. Newly constructed objects with the same key get `ErrAcquisitionBusy`
until the previous run's cleanup is established. Different names, namespaces and renamed jobs remain independent.

The restricted start returns `*Process` only after private exec acknowledgement (five-second startup budget), not
first telemetry. Only `errors.Is(err, ndexec.ErrSupervisedUnavailable)` establishes a safe pre-payload absence and
released owner: missing/non-executable helper, or a joined helper's validated missing-privilege/fixed-binary refusal.
Fallback policy belongs to the collector. All other errors, including a mismatched helper, unsafe path, exec failure,
startup timeout and busy/unverified ownership, MUST NOT trigger fallback. Both routes MUST use the same Acquisition.

Cancellation closes a control pipe so the root supervisor can terminate the owned group; it never attempts to kill
the supervisor. `Wait`/`Close` have no artificial success timeout. A caller may bound its wait, but ownership remains
held while cleanup is pending. `ErrSupervisedNotDrained` retains ownership even after Wait returns; a normal nonzero
payload exit with verified cleanup releases it. Protocol/cleanup state is private to ndexec, not a streaming decoder
responsibility. The unprivileged route retains its existing group-signal/leader-reap guarantee. These leases do not
prevent overlap across plugin restarts after supervisor loss, separate named jobs or renames, and do not claim
arbitrary escaped-descendant termination. See [the restricted helper contract](/src/collectors/utils/README.md#restricted-privileged-tegrastats-supervision).

On Unix, `nd-run` uses a minimal environment by default. Passing `Env` to a Run API changes the helper's input
but does not enable preservation. When a trusted binary and its administrator-controlled configuration require
application variables, such as Kubernetes service discovery settings, use `UnprivilegedCommandContextWithPreservedEnv`
for a caller-configured command or `StartUnprivilegedProcessWithPreservedEnv` for an owned process. Both invoke
`nd-run --preserve-env -- command [args...]` with the usual privilege dropping. A missing or incompatible helper
fails without direct fallback. Both command constructors leave `Cmd.Env` unset to inherit the caller's environment;
callers may set it explicitly before `StartCommand`.

Both modes replace USER, LOGNAME and HOME with the selected account's values, SHELL with `/bin/sh`, and LC_ALL with `C`.
The helper selects the configured Netdata user (fallback `nobody`); an unprivileged caller that cannot switch users
retains its current identity. Capability clearing is performed by the helper when built with capability support.
Windows callers need an explicit platform path when this Unix privilege-drop behavior does not apply.

The Unix file secret provider uses the default constructor; the command secret provider uses the preserving constructor.
Both keep their own bounded output and secret-safe error handling. Windows providers retain direct execution.

## Streaming Commands

Use `src/go/plugin/go.d/pkg/streamexec` for a collector that keeps a sampling command running and publishes its latest
output, such as a vendor tool printing one record per interval.

A `streamexec.Source` owns:

- start through the collector's `StartFunc`, which MUST use an owned `ndexec` constructor (`StartUnprivilegedProcess`
  or `StartNDSudoProcess`, or the corresponding `Acquisition` method) given the context it receives (canceling that context is how the source terminates a
  process);
- line reading with a per-line memory bound (`bufio.MaxScanTokenSize`, terminator included; a longer line is
  discarded) and a fresh `Decoder` per process, so a replacement never inherits partial record state. A decoder's
  record MUST NOT share memory with the line or with buffers the decoder reuses; a line that completes no record does
  not reset the stall timer;
- publication of each record with its read time; `Latest` returns it only while it is younger than `MaxSampleAge`, so a
  stale record becomes a gap;
- replacement of a process that exits or produces no record for `StallTimeout`, after exponential backoff between
  `RestartDelayMin` and `RestartDelayMax`; the backoff resets after a process produced records for a stall period;
- termination that waits at most `StallTimeout` for the exit. The source cancels the process and closes its output,
  so a command it cannot signal (an ndsudo command of an unprivileged plugin) dies of SIGPIPE at its next write,
  unless it handles SIGPIPE or EPIPE itself. One that has not exited by then is left running with a warning;
- no overlap: every start, including the first one of a later `Run` or `Background`, waits for the source's previous
  process to exit;
- a warning for each failed process or restart attempt, limited to one per minute per command name.

`Run(ctx, started)` returns a failure to start the first process and calls `started` once it runs, so a V2 collector
delegates its `CollectorV2Runner.Run` to it. Later failures are recovered inside `Run`, which returns nil after
cancellation once the process has exited, or after the `StallTimeout` wait.

A collector without a managed runner (framework V1) uses `Background(ctx)` instead: it runs the same supervision on its
own goroutine and returns once the first record arrives, with `ctx` bounding only that wait. It fails without a restart,
and without waiting for `ctx` to end, when the first process ends (exits or stalls) before producing a record; the error
is that process's failure.
Call it from `Check`, whose failures follow `autodetection_retry`, and call the returned `stop` from `Cleanup`.

Tests use `streamexec/streamexectest`: the test binary doubles as the fake command (`RunIfFake` in `TestMain`), and each
started fake reports its arguments and prints, spawns or exits as the test instructs. A fake's connection closes only when
its process exits, so tests can check exit ordering. `NewFake` routes both nd-run and ndsudo starts to the fake; combine
it with `ndexec.DenyNDSudoSignalsForTests` to test an ndsudo command the plugin cannot signal. The harness is Unix-only;
Windows behavior is unverified.

A started process may still be initializing before its fake socket connection arrives. Do not shorten `StallTimeout`
to bound shutdown while also requiring a new Go fake to connect before that same timer expires. For pending-cleanup
scenarios, observe the supervisor's post-`Wait` state and withhold terminal evidence until the test releases it.

## Log File Collectors

Use `src/go/plugin/go.d/pkg/logs` for collectors that parse application log files.

When:

- the collector tails files that can rotate;
- the log format is CSV, LTSV, regexp, or JSON;
- parser errors should be distinguishable from I/O errors.

Why:

- `logs.Reader` is log-rotation aware;
- `logs.NewParser` centralizes supported parser types;
- `logs.IsParseError` lets collection logic treat malformed rows differently from source failures.

Do not open and seek log files manually unless the collector's source is not a normal file-tail workflow.

## Event Journals

Use `src/go/plugin/go.d/pkg/eventjournal` for a collector that keeps its own event history as journal files and serves
it through a logs Function, such as received SNMP traps.

- Layout: one stream per owner under `<log dir>/<namespace>/<owner>`, where `<log dir>` is `pluginconfig.LogDir()`. The
  owner is normally a job; it can also be a whole collector whose jobs share one stream. The owner MUST be a validated
  single path segment.
- Writing: call `OpenWriter(ctx, cfg)` only when the collector owns its active runtime. For an event receiver,
  use `CollectorV2Runner.Run` after predecessor cleanup. `OpenWriter` acquires an exclusive filesystem lease for
  the dedicated owner directory. Call `Start` before `Write` and `Close` on shutdown or a failed startup.
  A full queue returns `ErrQueueFull`. Size the queue from the producer's rate and entry size. The first write
  error, such as a full disk, stops a `Writer` for good. `OnFailure` reports discarded or unconfirmed entries.
  Set `IsAuxiliary` to count records outside the producer's normal event pipeline separately. An archive sync
  confirms earlier entries. With `UniqueOwnerRealtime`, each sync of new entries checkpoints the cursor before
  readers can rely on it, even if an interrupted append later damages the active header.
- After an open fails for lack of space or a Windows sharing conflict, a `SharedWriter` retries on the first
  `Write` at least 10 seconds later. Use it even for a single producer when the job has to survive a storage outage.
  Call `Open` at job start to report configuration errors. A job that can run without recording events can
  continue on `IsStorageFailure` errors. Writes during the outage fail.
- Opening a stream verifies active files and sets damaged files aside with a warning. A transient verification
  error leaves the file in place. Machine retention stops the open on a header read error before the SDK selects
  an append target or prunes history. The sequence continues past readable tails in `*.journal~` even after a
  failed reopen.
- Shared stream: when every job of a collector writes one stream, build one `SharedWriter` at module composition
  (`collector.NewRegistry`), pass it to jobs through the module `Creator`, and close it from a process-service
  finalizer at plugin shutdown. Jobs only call `Write`, and treat `ErrClosed` as expected: the finalizer runs
  before jobs stop. Call `OpenExisting` at process start so retention runs even when no job writes. Jobs stamp
  monotonic time from `HostIdentity.CachedFallback`, because the stream's host stays inside the `SharedWriter`.
- Use one `JobStore[T]` per namespace when jobs need independent retention and one producer each.
  Register its `Run` and `Finalize` hooks at module composition. Supply a host identity, an encoder factory,
  positive size and age limits, and any required directory access restrictions. The encoder must write
  `_SOURCE_REALTIME_TIMESTAMP` with the same observation time it passes to `SetTimestamp`.
  - Call `Record(ctx, job, policy)` from the job's run hook and defer `Release(ctx)`. Use the recorder's
    `MonotonicUsec` for the batch. `Write` handles a full queue. `Flush` confirms pending rows.
    After failure call `Open` and check for already persisted rows before resuming.
  - `Release` closes the writer even if cancellation ends the caller's wait. A successor waits for outstanding
    work on the same stream. The process checks idle histories at startup and hourly using their saved limits.
    Each pass skips busy streams and reuses observed time ranges for unchanged archives.
    It removes the job directory only when no retained, set-aside or unknown files remain.
  - Use `Streams` for discovery, including removed jobs. `JobStream.Inventory` confirms file headers for
    paging without starting a writer. A terminal without the service can only serve read-only snapshots.
- Retention: embed `RetentionConfig` and pass a positive default byte count to `Policy`. The default storage
  mode covers all machine IDs for an owner. The SNMP traps adapter selects the legacy machine-local mode to
  preserve existing filename and eviction behavior.
  On Windows, a file that a query still reads is renamed to `deleted-*`, so running queries do not stop recording. It is
  deleted after the query ends, or at the next open or maintenance pass if the writer closed before that.
- To retire an empty stream in the default storage mode, exclude new opens and directory changes, close the
  writer and call `RetireEmptyStream` with the exact names of any collector-owned state files. The helper
  checks the writer lease and leaves the stream in place if journal files or unrecognized entries remain.
  Resume maintenance when the stream still has files waiting for deletion.
- Reading: `NewLogsHandler` answers one raw logs method over the namespace directory, with one source per owner.
  `LogsConfig.CompareColumns` declares column pairs that hold an earlier and a later version of one value, so the
  dashboard can offer a comparison (`compare_with`). `LogsConfig.SQLColumns` declares columns that hold SQL text (the
  `sql` transform), so the dashboard can highlight it. `LogsConfig.FieldNames` gives fields display names for their
  columns, facets and histograms; responses then set `show_ids` to false, and requests keep using the field keys.
  `LogsConfig.RowLinks` declares row links (`row_links`) on data responses that have the columns they read.
- Evaluating: `Scan` reads the entries of one stream that have given field values, through the index of its files. Use
  it for a table or a total over the collector's own history, and `NewLogsHandler` to show the entries themselves.
- A Logs Function with live metadata can call `ReadWithLiveMetadata` around `HandleRawWithFiles`.
  It preserves an idle tail's cursor while allowing metadata to change between appends. For an
  observed-time search, validate the scan against the writer's file view before and after the
  read. A complete journal scan establishes what matched the retained files. Each producer
  supplies its own evidence that recording covered the selected interval.
- Host identity: open each stream with the host from `HostIdentity.Fresh` and stamp that stream's entries with the
  same host's monotonic clock. Use `HostIdentity.CachedFallback` only when no stream host exists, such as when the
  journal is disabled or a `SharedWriter` owns the stream.

The package documentation owns the details.

## IP Ranges

Use `src/go/plugin/go.d/pkg/iprange` when users configure address ranges.

When:

- the collector filters IPs, networks, peers, or hosts by ranges;
- the config accepts CIDR, range, or other supported range syntax.

Why:

- range parsing and membership checks are shared;
- invalid syntax handling is consistent;
- collectors avoid slightly different IP matching semantics.

## SQL Helpers

Use `src/go/plugin/go.d/pkg/sqlquery` for repeated SQL row-scanning patterns.

When:

- the collector or Function scans rows into strings, integers, floats, or discard columns;
- the collector needs table-column discovery with `?` or `$1` placeholders;
- the row-to-value assignment is generic across queries.

Why:

- scan holders and null handling are centralized;
- query duration measurement and row iteration behavior stay testable;
- Function code can avoid custom one-off scanners.

## DSN Helpers

Use these packages under `src/go/plugin/go.d/pkg` when a collector connects with a configured DSN:

| Driver | Helper |
|---|---|
| go-sql-driver/mysql | `mysqldsn.Parse` |
| pgx | `pgdsn.OpenConnector`, or `pgdsn.ParseConfig` and `pgdsn.SafeConnector` to change the configuration first |
| go-mssqldb, with or without cloud authentication | `mssqldsn.OpenConnector` |
| go-ora | `oracledsn.Validate` before the driver opens the DSN |

Why:

- driver errors can show the password, above all when the DSN is malformed: a special character that is not escaped moves
  a part of the password to the host, the network or the database name;
- these helpers refuse such a DSN or hide its error, and keep other errors, for example a refused connection or a missing
  certificate file;
- `pgdsn` also makes the server check of pgx (`target_session_attrs`) safe, see
  [Names In PostgreSQL Queries](#names-in-postgresql-queries);
- `mssqldsn.OpenConnector` also ends a connection attempt with its context. go-mssqldb does not watch the context in the
  pre-login and the TLS handshake, so a server that accepts the connection and never answers would block the collector.

Do not add the DSN to errors or log lines. The driver error names the address and the job log names the job.

## Names In PostgreSQL Queries

This applies to PostgreSQL and to the databases that speak its SQL, such as YugabyteDB and CockroachDB.

A query MUST NOT let the `search_path` decide what a name means. The owner of a database can set its `search_path`, and
other users can add functions and operators to schemas such as `public`. The server runs such a function with the rights of
the monitoring user.

- Write the schema with every function, operator, type and relation: `pg_catalog.to_char(...)`,
  `a OPERATOR(pg_catalog.=) b`, `x::pg_catalog.text`. Avoid syntax that hides an operator, such as `IN (...)`, `LIKE` and
  `IS DISTINCT FROM`. A name in a string needs it too: `'pg_catalog.pg_class'::pg_catalog.regclass`. CockroachDB needs
  the schema only for functions and relations.
- Test it without a server, like `query_names_test.go` in `collector/yugabytedb/yugabytedbfunc`.
- Find an object of an extension by its membership in the extension (`pg_depend`), not by its name. Another user can create
  an object with the same name.
- `SET search_path` after connecting is not enough: a connection pooler can run the next query in another session. The
  `postgres` collector does not write the schemas. Its connector (`conn_search_path.go`) checks that the session keeps the
  path, and otherwise sets the path in a transaction around each statement.

## SQL Pool Helpers

Use `sqlpool.OpenSingle` from `src/go/plugin/go.d/pkg/sqlpool` when a collector keeps one connection to the database.
Pass the connector of a DSN helper, and the timeout that limits the first ping of the job.

Why:

- `database/sql` makes some connection attempts with its own context, which has no deadline. If the server accepts such
  an attempt and does not answer, a pool of one connection stays blocked, and metrics and Functions time out;
- the helper sets the connection limit, the connection lifetime and the time limit of these attempts together.

The limit works only with a driver whose connection attempts end with their context. A connector that prepares the session
MUST pass the context to its statements.

## Cloud Auth Helpers

Use `src/go/plugin/go.d/pkg/cloudauth` when a cloud collector needs supported cloud-provider credentials.

When connections share a `TokenProvider`, pass each caller's context to `Token`. The caller that
starts an Azure refresh owns it. Other callers can cancel their wait independently or reuse the
resulting token.

When:

- the collector supports `cloud_auth` configuration;
- Azure AD credential construction is needed.

Why:

- provider names normalize consistently;
- validation is centralized;
- unsupported providers fail with consistent errors.

## Ping Helpers

Use `src/go/plugin/go.d/pkg/pinger` for ping/latency probing.

When:

- a collector needs ICMP-style probing;
- it needs shared latency/jitter derivation;
- it sends large or do-not-fragment echo requests: set `Config.Echo` and report `Sample.LocalMTUErrors`. Without
  `Echo`, a request the local kernel rejects as too large fails the probe. `DoNotFragment` works only on Linux:
  `pinger.New` rejects it elsewhere.

Why:

- probe config validation and derived metrics are shared;
- collectors avoid reimplementing packet sampling and jitter math.

## Profile Catalog Helpers

Use `src/go/plugin/go.d/pkg/profilecatalog` when a collector ships curated per-target profile files and loads them from
stock plus user directories. By default a profile's identity is its YAML filename without the extension; collectors with
compound encodings can supply their own filename-to-identity parser. Used by the `prometheus`, `azure_monitor`,
`cloudwatch`, and `snmp_traps` collectors.

When:

- the collector reads profiles from `config/go.d/<name>.profiles/` (stock) and the user config dirs;
- it needs stock/user override precedence (user overrides stock by logical identity), stock-fatal errors, and either
  skip-invalid-user or fail-invalid-user behavior;
- it may need the optional process-wide cache, or may own a shorter catalog lifecycle itself.

Why:

- one shared `Load[P]` + `Catalog[P]` + `Cached[T]` replaces per-collector copies of the directory walk, override
  precedence, and singleton caching;
- it is generic over the collector's profile type `P` and oblivious to matching (matching stays in the collector);
- loading depth is the collector's choice: `Options.Decode` receives file bytes, while `Options.LoadFile` lets the caller
  own compression, size limits, or path-based lazy state;
- `Options.ParseFileName` can derive one logical identity from compound suffixes while preserving the default YAML
  behavior for existing callers.

Do NOT put matching logic in this package; it is a catalog + loader, not a matcher. Keep the profile schema, its
decode/validate, the `defaultDirSpecs` directory resolution (location-specific), and specialized queries in the
collector's own profile package. A collector may wrap `profilecatalog.Catalog[P]` when it needs specialized queries.

## Reverse DNS

Use `src/go/plugin/go.d/pkg/reversedns` when multiple collectors or jobs need PTR data from one bounded process-owned
cache.

Choose the API by caller behavior:

- `Lookup` is cache-only and performs no DNS I/O.
- `Schedule` is best-effort and non-blocking; use it from per-item hot paths.
- `Resolve` waits for a cached or coalesced lookup; use it from background warmers and other blocking paths.

The resolver canonicalizes mapped IPv4 addresses, normalizes PTR names deterministically, caches positive and negative
results with separate TTLs, coalesces work by address, and bounds both active lookups and retained entries. Blocking
`Resolve` work receives admission priority over new `Schedule` work. Its segmented retention policy protects repeatedly
used positive entries from one-pass source scans.

Create the resolver at the composition root and inject the same pointer into its consumers. Collectors borrow it: they
MUST NOT close, sweep, or replace it during per-job lifecycle. Keep collector-specific address eligibility, candidate
selection, display precedence, and audit mapping in collector-owned adapters rather than adding those policies to the
generic package.

## SNMP Device Identity

Use `ddsnmp.AcquireDeviceIdentity` in `src/go/plugin/go.d/collector/snmp/ddsnmp` to obtain a device's GUID,
hostname, and labels independently of an SNMP metrics job. The result does not publish a vnode or register a device.

The caller composes the existing acquisition steps:

1. Obtain system information with `snmputils.GetSysInfo` using a connected `snmputils.ScalarClient`. An unusable
   `sysObjectID` value (not a valid numeric OID) does not fail acquisition; it leaves `SysObjectID` empty.
2. Resolve profiles with `ddsnmp.Catalog.Resolve`. Choose the appropriate profile projection and no-profile policy
   for the consumer; those decisions do not belong to identity assembly.
3. Construct `ddsnmpcollector.New` with the selected profiles, system object ID, client, and logger, or reuse the
   caller's existing engine. Pass it to `AcquireDeviceIdentity` together with the system information and options.
   A nil metadata source obtains identity from system information alone.

`ddsnmpcollector` is a library engine. Construction creates its metric and metadata helpers, but does not start a
metrics job or background work. Identity acquisition calls only `CollectDeviceMetadata`, once per invocation. It
returns acquisition errors unchanged and does not return a partial identity on error. The caller owns connection
lifetime, timeout/retry settings, attempt diagnostics, and any subsequent refresh or publication. Engine state is
mutable; the caller must serialize its use.

Identity defaults preserve the SNMP collector's existing behavior:

- GUID is the SHA1 UUID in the DNS namespace derived from the raw configured address, unless overridden. Address
  normalization, DNS resolution, port, credentials, and descriptive metadata do not participate in that calculation.
- Hostname uses the configured override, then system name, then `snmp-device`.
- System labels include the SNMP vnode marker, address, and system information. Policy defaults supplied through
  `BaseLabels` precede system labels. Profile metadata fills empty labels or replaces them on an exact match,
  except `sys_object_id`, which keeps the system value used for profile selection; configured `Labels` override all
  previous values, including with empty values.
- Input maps and system information remain unchanged; the returned labels belong to the caller.

The SNMP metrics collector keeps its availability timeout calculation and device publication locally. It passes its
existing engine so acquisition retains missing-OID and diagnostic state. Initial identity acquisition does not seed
the engine's metric preparation cache: the first metrics collection still reads metadata again. Keep that behavior
when extracting or changing callers unless a separate change explicitly revises the request/cache contract.

## Legacy V1 Helpers

`src/go/pkg/stm` converts structs into `map[string]int64`. `src/go/plugin/go.d/pkg/oldmetrix` provides V1 metric vector
helper types such as counters, summaries, histograms, and boolean conversions used by existing V1 collectors. Both
helpers are V1-shaped. New V2 collectors MUST NOT use them as their metric path.

Acceptable uses:

- maintaining an existing V1 collector;
- temporary parity tests during V1-to-V2 migration, provided the helper is not reachable from the final runtime path.
