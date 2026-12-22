# Go Area Instructions

This file routes Go-specific work under `src/go/`. The repo-root `AGENTS.md` applies in full; where the two
conflict, this more specific file wins. A more specific
`AGENTS.md` in a subdirectory (today `src/go/plugin/ibm.d/AGENTS.md`) overrides this file for that subtree only where
the two conflict; everything here that it does not contradict still applies there. Paths are repo-relative unless
they are Go commands or Go package paths, which are relative to this tree's module root `src/go/` (its `go.mod`); run
them from there.

## Task Routing

Use this table for implementation and for review of the affected contracts. Apply the root
`AGENTS.md#skill-selection` action and evidence boundaries; reading a design or delivery workflow during review does
not require creating its implementation artifacts.

For collector review, start with the collector entry and relevant framework/version contracts. For go.d, expand Go
design when config, metric meaning, identity, Functions, ownership, persistent state or coordination is affected. A
performance lens still needs that design guidance when ownership or lifecycle creates the costs; an isolated parser
change preserving those contracts does not require the full design workflow. Follow the table's domain-specific
references when their surfaces are affected, including the IBM.d exception.

| Work area | Start here | Notes |
|---|---|---|
| New go.d collector, or a public-contract change (option, mode, metric meaning, ownership, Functions, vnodes) | `.agents/skills/collectors-go-design/SKILL.md`, then `src/go/plugin/go.d/docs/how-to-write-a-collector.md` | Design note in the SOW gate first; new go.d collectors use framework V2. |
| `config_schema.json` (the DynCfg form) | `.agents/skills/collectors-go-design/config-schema.md`, then `src/plugins.d/DYNCFG.md` ("JSON Schema for Configuration UI") | Every visible property has a title and description; tabs equal `metadata.yaml` groups; secrets use `ui:widget: password`; the repo-wide `TestConfigSchema*` rules must pass. |
| Migrating go.d V1 collector to V2 | `src/go/plugin/go.d/docs/migrate-v1-to-v2.md` | Follow its context/name compatibility contract and chart/dimension ID policy. |
| go.d V2 implementation details | `.agents/skills/collectors-go-framework-v2/SKILL.md`, `src/go/pkg/metrix/README.md`, `src/go/plugin/framework/charttpl/README.md`, `src/go/plugin/framework/chartengine/README.md` | Skill for maintainer style, READMEs for framework API contracts. Editing `metrix` or framework packages is framework-gated work. |
| New go.d discoverer or changed discovery capability, ownership or lifecycle | `.agents/skills/collectors-go-design/SKILL.md#the-collector-design-note` and its architecture gate | Implementation under `src/go/plugin/go.d/discovery/sdext/discoverer/`; shared engine under `src/go/plugin/agent/discovery/`. |
| go.d helper packages | `src/go/plugin/go.d/docs/helper-packages.md` | Check existing HTTP, config-option, matcher, logger, socket, command, SQL, ping, log-file, event-journal, and cloud-auth helpers before adding custom plumbing. |
| Collector design across plugins | `.agents/skills/collectors-authoring/SKILL.md` | NIDL, cardinality, obsoletion, missing data, logging, config discipline. |
| `metadata.yaml` content (what the integration page says) | `.agents/skills/collectors-metadata-yaml/SKILL.md` | One contract per field; metric and option rows mirror the code; the alert table is derived from `health.d` through the declared metric contexts. Empty auto-detection and performance fields render claims that MUST be true; actionable limits need explicit text. |
| Integration pipeline, generated docs | `.agents/skills/integrations-lifecycle/SKILL.md`, `.agents/skills/integrations-lifecycle/consistency.md` | Source and generated artifacts MUST stay synchronized. |
| IBM.d work | `src/go/plugin/ibm.d/AGENTS.md` | Generator-driven workflow; go.d V2 layout rules MUST NOT be applied there. |
| Function handlers | `src/go/plugin/framework/functions/README.md`, `src/go/tools/functions-validation/README.md` | Collector Functions SHOULD be isolated behind narrow dependencies. |
| Topology payloads | `.agents/skills/topology-authoring/SKILL.md`, `src/plugins.d/FUNCTION_TOPOLOGY_DEVELOPER_GUIDE.md`, `src/go/pkg/topology/v1` | New producers MUST use the production `netdata.topology.v1` schema. |
| Host scopes / vnodes | `.agents/skills/collectors-go-framework-v2/go-v2-host-scope.md`, `src/go/plugin/go.d/collector/azure_monitor/` | One job emitting metrics for resources that SHOULD appear as separate Netdata nodes MUST use host scopes. |
| Matchers/selectors | `src/go/pkg/matcher/README.md` | Prefer existing matcher APIs over custom selector grammars. |
| Core framework changes | `src/go/plugin/framework/docs/changing-framework-code.md` and "Core Framework Change Gate" below | The applicable approval tier MUST be satisfied before implementation. |

## New go.d Collector Rules

- New go.d collectors MUST implement `collectorapi.CollectorV2` from
  `src/go/plugin/framework/collectorapi/collector.go` and register via `CreateV2`: metrics through
  `metrix.CollectorStore`, charts through exactly one static YAML or native-set provider. See
  `src/go/plugin/framework/chartengine/README.md#named-active-template-sets`.
- Guidance for new collectors MUST NOT teach or copy the V1 `Collect() map[string]int64` pattern.
- Public config options SHOULD exist only for real operator decisions. Implementation tuning (page sizes, scan
  windows, retry limits, cadence) SHOULD be internal constants unless user control is clearly justified.
- New collectors MUST NOT inherit unsupported config knobs from adjacent collectors or generic templates.
- Collector-local glue that substitutes for a missing shared capability is framework-scope work: see "Core
  Framework Change Gate".
- Functions: put Function code in a dedicated `<name>func/` package behind a narrow `Deps` interface declared in
  that package. The Function package MUST NOT import the collector package or hold `*Collector`.
- Topology: producers MUST use `netdata.topology.v1` with the Go producer model in `src/go/pkg/topology/v1` and
  MUST validate payloads against `src/plugins.d/FUNCTION_TOPOLOGY_SCHEMA.json`. New producers MUST NOT use legacy
  topology payloads.
- One job emitting metrics for multiple remote resources that SHOULD appear as separate Netdata nodes MUST use V2
  host scopes/vnodes.

## go.d V1-to-V2 Migration Rules

- Migrations MUST start with `src/go/plugin/go.d/docs/migrate-v1-to-v2.md`.
- Migrations MUST preserve contexts, dimension names, config keys, defaults, health lookups, metadata,
  stock config, and service discovery behavior unless the user explicitly approves a breaking change.
- Chart and dimension IDs MAY adopt V2 naming without a separate approval; follow the migration guide's
  "Chart And Dimension IDs" contract, reference audit and explicit-ID-continuity exception.
- Compatibility migration SHOULD be separate from enrichment (new labels, host scopes, topology, Functions, config
  expansion).
- A completed migration MUST NOT keep a runtime V1-to-V2 bridge. Temporary V1 logic MAY serve parity checks during
  development but MUST be removed from the final collector.

## Core Framework Change Gate

Shared Go framework code (`metrix`, `chartengine`, `charttpl`, the job runtime, `collectorapi`) is
high-blast-radius: it runs in EVERY collector, most of it on the per-cycle hot path. Before changing it, read
`src/go/plugin/framework/docs/changing-framework-code.md`, the canonical owner of the framework-change scope list,
required design note, validation expectations, and artifact checks. Implementation MUST NOT begin until that guide's
applicable approval tier is satisfied.

- Clean extension over glue: when the problem is general, prefer a clean framework extension over collector-local
  globals, singletons, adapters, caches, or private-package coupling. Such glue that substitutes for a missing
  shared framework or helper capability MUST go through this gate before implementation.
- Behavior preservation: when a framework change also touches shipped collectors, preserve their observable
  behavior (chart IDs, contexts, dimensions, config keys, defaults) and validate representative consumers, not only
  the framework package (see "Validation For Go Changes").
- metrix contract: `metrix` keeps one descriptor per metric NAME, resolved atomically at commit and bounded: a name
  idle past `expireAfterSuccessCycles + descriptorGraceCycles` is evicted and re-registers cleanly afterward. A
  consumer that caches per-name state across cycles MUST couple its lifetime to the optional
  `metrix.DescriptorRetention` accessor. See `src/go/pkg/metrix/README.md` ("Descriptor Lifecycle and Retention").

## Evidence Before Complexity

Readability and maintainability are the default for Go control-plane and framework code. Complexity needs evidence;
a plausible future problem is not a requirement.

- Code MUST NOT introduce population, byte, concurrency, queue, retry, or backpressure limits, nor add accounting,
  scheduling, pooling, caching, custom data structures, or lifecycle machinery, unless the design follows from a
  concrete correctness, liveness, protocol, compatibility, or security contract, a documented scale requirement, or
  a measured production workload.
- The justification MUST identify the input or producer, the failure being prevented, the expected scale, and why
  simpler slices, maps, channels, or direct ownership are insufficient. A round number, a hypothetical abuse case,
  or a benchmark in isolation is not evidence of a product requirement.
- Protocol- and security-derived bounds MUST stay tied to their source with a concise rationale and boundary tests.
  Do not generalize one per-item bound into an aggregate process policy without separate evidence.
- When a limit has no valid requirement, remove the policy and its coupled machinery. Raising it to an effectively
  unreachable value is not the clean end state.
- Do not add allocation- or latency-oriented complexity until the path is shown hot by production frequency, a
  profile, or a representative benchmark. Once hot, follow "Hot-Path And Benchmark Discipline".
- Collector and discoverer mechanisms covered above use
  `.agents/skills/collectors-go-design/SKILL.md#architecture-gate`, including mechanisms owned by only one job.

## Hot-Path And Benchmark Discipline

metrix commit/collect, per-sample/per-write, and per-cycle code are hot paths: they run for every collector on
every cycle.

- Before/after REQUIRED: a hot-path change MUST include before/after `go test -bench` numbers, not just "tests pass".
  Build the "before" test binaries at the base commit (`go test -c`), run them alternately with the new ones
  (`-count 6`), and compare with `benchstat`. Do not use `git stash` for the baseline: the stash is shared across
  worktrees and sessions.
  - Without a second checkout, build the baseline with `go test -c -overlay <json>`: extract the base versions of the
    changed files (`git archive <base> <paths> | tar -x -C <dir>`), map each changed path to its base copy, and map
    each file added since the base to `""` (treated as deleted).
- Allocation count is the gate: assert allocs stay within the intended envelope (for example a sparse commit stays
  ~O(touched), never O(retained)). `ns/op` is a dev-machine trend indicator, NOT a CI gate; label it as such inline
  and never record a personal name in the file.
- State the complexity envelope explicitly (for example "commit is O(live-series + touched + distinct-names)") and
  prove the change introduced no O(samples), O(retained), or O(n^2) regression.
- Keep bench comments in sync with the code they measure, in the same change, with self-contained wording (no
  round or session references).
- Attribute allocations with `-memprofile` and `-memprofilerate=1` (`pprof -sample_index=alloc_objects`). macOS CPU
  profiles over-attribute runtime syscalls; read them with `-focus` on the benchmark body. Profile a single-goroutine
  benchmark there with the test binary run with `-test.cpu 1` and a raised `GOGC` (for example `GOGC=1600`): idle Ps
  stay out of the samples and GC workers take a smaller share of them.
- Verify reused or stack storage with `-gcflags=-m` and an allocation benchmark. Escape analysis is field-insensitive:
  a buffer reachable through a struct whose other fields escape moves to the heap.
- An interface call the compiler cannot devirtualize makes its arguments escape: a callback passed to it escapes with
  every variable it captures, and a pointer handed to it (an option applying itself to `*config`) moves its target to
  the heap. Confirm with `-gcflags=-m` first; then keep per-pass state in an object already on the heap, or resolve
  option values by type switch.

## Go Formatting

`gofmt` and `goimports` are the baseline. The repository additionally RECOMMENDS (not CI-enforced) this pipeline,
which keeps wrapping tight and keyed struct literals readable:

1. `golines -m 120 -t 4 -w <paths>`: join over-wrapped signatures/calls and split lines past ~120 columns. SKIP this
   step if `golines` is not installed (`go install github.com/segmentio/golines@latest`).
2. `go run ./tools/expandstructs <paths>`: one keyed struct-literal field per line (formats in-process with
   `go/format`).
3. `goimports -w <paths>`: order imports.

Conventions this encodes:

- A signature, call, return, or composite literal stays on ONE line when it fits within ~120 columns; wrap only when
  it does not.
- Keyed struct literals of a named type go ONE field per line.

`gofmt`/`goimports` cannot express these two rules, so they are not CI-enforced; re-run the pipeline if code drifts.
See `src/go/tools/expandstructs/README.md`.

## Validation For Go Changes

- Always: formatted per "Go Formatting" (at minimum `gofmt` clean) and `go vet ./<pkg>/` clean.
- Unit: `go test -count=1 ./<pkg>/...` for every package touched.
- Concurrency: add `-race` for concurrency-sensitive packages (`metrix`, the job runtime, `plugin/agent/jobmgr`).
- Shared framework code: ALSO build and test representative consumers (a couple of real collectors) plus
  `-race ./plugin/agent/jobmgr/`, so the change is proven against real users, not only its own package.
- Prefer `testify/require` for prerequisites and `testify/assert` for comparisons. Use `t.Fatal`/`t.Fatalf`
  directly for genuine test control flow or when no clearer assertion exists. Test shape: root `AGENTS.md`, "Go
  Test Style".
- testify `NotEqual` between a named string type and a plain string always passes (the types differ); convert one
  side or use `NotEqualValues`.

### CI Test Timings And Caches

The Go Tests workflow retains `go-test-timings-*` artifacts for seven days after successful or failed test execution.
Each contains the raw `go-test.jsonl` stream (including toolchain diagnostics) and `go-test-timings.md`; the timing
summary also appears in the job summary. Native artifact suffixes are matrix job indices; the report names the module.
To summarize a downloaded log locally, run from the repository root:

```bash
python3 .github/scripts/summarize-go-test-json.py /path/to/go-test.jsonl --label src/go
```

Package durations overlap, and top-level test durations include their subtests. These durations MUST NOT be summed to
estimate wall time. Compare runner resources, build-cache state, build tags and available external fixtures before
attributing local timings to CI. Module download caches are shared for identical module manifests; compiled-output
caches also distinguish toolchain, module and build purpose/target. This does not skip tests: full race coverage and
`-count=1` remain enabled. Inspect the cache actions' hit/miss and save messages separately from the Go test timings
when diagnosing cold compilation.

The Linux tests never compile Windows-only files or run Windows branches. The `Go Windows tests (src/go)` job runs
`go test -count=1` on `windows-latest` (no race detector, timing artifacts or Go caches) for the packages whose
Windows build has files the Linux build lacks (`_windows.go` files, `//go:build windows` or `!unix` files, and their
tests), whose non-test Windows files read `runtime.GOOS` and name `"windows"` (a text match, not a Go parse), or
whose non-test files import a package of a module that picks its Windows code path inside itself (the script's
`WINDOWS_PATH_MODULES` list, for example the netipc module), or that lie under a directory whose behavior is required
on Windows (the script's `WINDOWS_REQUIRED` list, for example the high availability plugin). Code that CMake builds
only on Linux is excluded (the script's `LINUX_ONLY` list). A Windows behavior difference in a package with none of
these is not covered; tests of selected packages MUST pass on Windows. To list the selection, run from the repository
root `python3 .github/scripts/go-windows-test-packages.py src/go`.

On Windows, the Agent starts plugins through the shell of MSYS2 (`/bin/sh -c "exec ..."`), which converts POSIX paths in
the environment, so a plugin receives native paths in `NETDATA_LOG_DIR`, `NETDATA_LIB_DIR` and `NETDATA_USER_CONFIG_DIR`
(seen on Server 2016 and 2022; an Agent built without MSYS2 has no such shell). A test that starts a plugin directly
with POSIX values therefore does not behave like an Agent with MSYS2.

The Windows runner is one Windows version (Server 2025 in December 2026), and file behavior differs between versions:
it deletes a file that a program has mapped, which Server 2016 and 2022 refuse. A passing job does not prove deletion
or rename of files in use; check those on the older versions.

Apart from that job, the tests run on Linux only. For each cross-build target whose OS is not Linux, the
`Go build tests` job also compiles all of the module's test packages (`go list -export -test ./...`: type-check and
compile, no linking or running), so a test file that builds only there (`_darwin_test.go`, `//go:build freebsd`,
`!linux`) fails CI when it stops compiling. The matrix generator `.github/scripts/get-go-version.py` sets
`compile_tests` for these entries. The step does not catch runtime failures on those targets. It runs after the build
cache is saved, so test outputs are not cached. To check a target locally, run from `src/go`:

```bash
GOOS=darwin GOARCH=arm64 CGO_ENABLED=0 go list -export -test ./... > /dev/null
```

## Go Review And Reachability

- Start review at the declared interface and the shipped production adapter. Inspect implementation internals
  behind that boundary only when the contract leaves relevant behavior unspecified or concrete evidence points
  across it. Do not make a caller responsible for arbitrary private behavior of every implementation.
- Before deleting Go code as unused, check every reference form: selector reads and writes, struct literals,
  constructor arguments, method values, interface satisfaction, reflection, build-tagged and platform files,
  generated code, and test-only injection. A call-site-only search is not proof of unreachability.
- A move-only refactor (files split or renamed, declarations moved between files) is proven by comparing a hash of
  every top-level declaration's exact source text, doc comment included, before and after, and by running one scenario
  test against the base and the moved package with `go test -c -overlay` (each changed file mapped to its base copy,
  each added file to `""`). `git diff --color-moved` alone does not show a doc comment moved away from its declaration.

## Batching

- Changes SHOULD stay atomic. If a collector or framework task grows, split it into coherent batches before review
  becomes difficult.
- Treat every batch boundary as an additional Re-evaluation checkpoint (root `AGENTS.md`, "Clean End State Over Less
  Churn"): you MUST re-evaluate clean end state and scope there. If a separate framework fix, collector cleanup, or docs
  rewrite has become necessary, split it into its own step or submit it independently before continuing.
- Changes MUST NOT mix framework changes, collector migrations, and integration-doc regeneration unless one coherent
  behavior change requires them.
