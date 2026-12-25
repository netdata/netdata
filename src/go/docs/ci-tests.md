# CI Test Timings And Caches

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

CI does not run the tests with the `integration` build tag, because they need a server. The `Go toolchain tests (src/go)`
job type-checks them: it runs `go vet -tags=integration` for every package of the module that has a file with this tag.
The step does not cover other build tags. To check a package locally, run from `src/go`:

```bash
go vet -tags=integration ./plugin/go.d/collector/mssql/...
```
