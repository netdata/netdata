---
name: packaging-static-installer
description: Build, test, review or troubleshoot Netdata static makeself installers, static builder images, and packaging/makeself changes. Covers x86_64, aarch64, armv6l and armv7l builds, cache issues, artifact inspection and explicitly requested target deployment.
---

# Building a static Netdata binary

The static build produces a self-extracting installer (`netdata-<arch>-latest.gz.run`) for a compatible Linux system
matching the selected architecture, including supported 32-bit ARM targets. It installs under `/opt/netdata` without
requiring a native build toolchain on the target. Native DEB/RPM dependency and account-creation changes use
`.agents/skills/packaging-native-packages/SKILL.md`.

| Task | Read |
|---|---|
| Build an artifact | Pre-flight, orchestration, output and cache sections; cross-architecture/debug sections when applicable |
| Review or explain packaging | Affected source owners and matching sections; assess existing build evidence without executing operational examples |
| Diagnose a build failure | Common failures plus the failing job and its current dependencies |
| Change the static builder image or revision | `./SKILL.md#static-builder-image` |
| Change kickstart/updater callers or shared install lifecycle | `.agents/skills/packaging-installers/SKILL.md`; makeself build and artifact contracts stay here |
| Change static artifact checks or add a shipped executable | `./SKILL.md#artifact-validation-ownership` |
| Inspect or extract an archive | Output artifacts and extraction guidance; extraction writes files and requires root |
| Deploy to a target | Deployment section, matching architecture and the actual installation/update policy requested |

Loading this skill does not authorize image pulls/removal, submodule changes, privileged host registration, builds,
extraction or target installation. An authorized build may involve those build prerequisites: inspect the concrete
requirements and apply existing authorization. Preserve unrelated submodule work and existing artifacts before any
operation that would replace them. Building an artifact alone does not authorize deploying it.

Timing, size and slowdown figures below are historical observations, not build or compatibility guarantees.

## Static Builder Image

For the Dockerfile, image platforms, and publication, use the
[helper-images maintainer instructions](https://github.com/netdata/helper-images/blob/master/AGENTS.md) and its
[`static-builder/` recipes](https://github.com/netdata/helper-images/tree/master/static-builder). Check
`packaging/makeself/build-static.sh` and `.github/scripts/get-static-cache-key.sh` together when the image revision
or package inventory changes.

To validate an unpublished candidate, load it under a distinct local tag for the platform reported by
`packaging/makeself/uname2platform.sh <arch>`. In a disposable Agent checkout, set `DOCKER_IMAGE_NAME` in
`packaging/makeself/build-static.sh` to that tag. Verify the image ID and platform with the container engine
used by the launcher, then build and check the makeself archive. For toolchain or package inventory changes,
start with an empty [local build cache](./SKILL.md#build-cache) so bundled dependencies rebuild.
The CI cache-key script pulls its configured tag. Record the image ID or digest, Agent revision, checkout
override, and cache state for the candidate run.

## TL;DR — x86_64 native

```bash
# 1. Pre-flight for an authorized build (inspect first; honor pinned reproduction inputs)
# Initialize only missing required submodules using Gotcha #1 below.
# For a normal build, refresh the image; retain the selected image for a pinned reproduction.
docker pull netdata/static-builder:v1     # see Gotcha #2

# 2. Build (~22-25 min cold, ~10-15 min on cache hit, on a 24-core host)
./packaging/makeself/build-static.sh x86_64

# 3. Output
ls -la artifacts/
# artifacts/netdata-x86_64-latest.gz.run        historically ~190 MB; matching compatible x86_64 Linux target
# artifacts/netdata-x86_64-vX.Y.Z-N-nightly.gz.run
# artifacts/netdata-latest.gz.run               (x86_64 only — alias of the above)
# artifacts/netdata-vX.Y.Z-N-nightly.gz.run     (x86_64 only — alias)
```

For debug builds: `./packaging/makeself/build-static.sh x86_64 debug`.

## What you actually run

The orchestrator is `packaging/makeself/build-static.sh`, which:

1. Translates the architecture name (`x86_64`, `aarch64`, `armv6l`, `armv7l`) to a docker `--platform` value via `packaging/makeself/uname2platform.sh`.
2. Sets per-arch tuning flags (`packaging/makeself/build-static.sh:27-55`):
   - `x86_64` → `-march=x86-64` baseline (distinct from the `Nehalem-v2` QEMU CPU choice), `GOAMD64=v1`.
   - `aarch64` → `-march=armv8-a`, Cortex-A53, `GOARM64=v8.0`.
   - `armv7l` → `-march=armv7-a`, Cortex-A7, `GOARM=7`.
   - `armv6l` → `-march=armv6zk -mtune=arm1176jzf-s`, ARM1176, `GOARM=6`.
3. Runs `packaging/ensure-container-platform.sh <platform>`. The engine's own architecture passes without a check, except
   32-bit ARM: engines report it as `arm` without the variant, and ARMv6 cannot run ARMv7 code.
   For other targets it runs Docker Hub's `hello-world` for the platform (natively or through a registered emulator).
   If that fails it registers QEMU through a privileged `tonistiigi/binfmt` container, or, with `SKIP_EMULATION` set,
   fails at once. CI sets `SKIP_EMULATION` for lanes whose matrix entry has `qemu: false`.
4. Pulls `netdata/static-builder:v1` if missing locally; removes a mismatched-platform image first.
5. Bind-mounts `$(pwd)` into the container at `/netdata` and runs `/netdata/packaging/makeself/build.sh` inside it.

The container then runs `packaging/makeself/run-all-jobs.sh`, which executes `packaging/makeself/jobs/*.sh` in lexical order:

| # | Job | What it does |
|---|-----|--------------|
| 00 | `prepare-destination` | Lays out `/opt/netdata/{bin,usr,sbin,...}` symlinks |
| 10 | `libucontext.install` | Builds bundled libucontext (musl context-switch fallback) |
| 11 | `openssl.install` | Builds OpenSSL statically; version comes from `bundled-packages.version` |
| 20 | `libnetfilter_acct.install` | Builds libnetfilter_acct statically |
| 20 | `libunwind.install` | Builds libunwind statically |
| 30 | `curl.install` | Builds curl + libcurl statically |
| 40 | `bash.install` | Builds bash statically |
| 50 | `ioping.install` | Builds ioping statically |
| 70 | `netdata-git.install` | Builds Netdata itself (Rust crates + C/CMake + Go plugins) and installs into `/opt/netdata` |
| 71 | `install-type` | Stamps `.install-type` so the post-installer knows it's a static install |
| 72 | `conf-fixup` | Strips machine-specific configuration and sample files |
| 80 | `netdata-static-check` | Checks installed regular executable ELF files for a dynamic interpreter |
| 81 | `netdata-runtime-check` | Boots `/opt/netdata/bin/netdata`; shared checks verify required executables/privileges, wait for `localhost:19999` and check `/api/v1/info` |
| 82 | `cpu-arch-check` | Checks ELF class/machine for Netdata and go.d; does not prove the instruction-set baseline |
| 89 | `buildinfo.install` | Writes `/opt/netdata/share/netdata/buildinfo.txt` |
| 90 | `prepare-archive-source` | Copies post-installer scripts into the install tree |
| 91 | `copy-ca-certificates` | Bundles a CA bundle |
| 97 | `create-package-manifest` | Inventories shipped paths before archive creation |
| 98 | `create-archive` | Runs `makeself.sh --gzip --complevel 9 --needroot` to build the temporarily staged `.gz.run` |
| 99 | `copy-archives` | Renames the archive to `netdata-<arch>-<version>.gz.run` and copies aliases |

Source files: `packaging/makeself/build-static.sh`, `packaging/makeself/build.sh`, `packaging/makeself/run-all-jobs.sh`, `packaging/makeself/functions.sh`, `packaging/makeself/jobs/`.

## Artifact Validation Ownership

- **Linkage:** `packaging/makeself/jobs/80-netdata-static-check.sh` scans the installed tree for regular files with
  any execute bit, selects ELF files by magic bytes and rejects `INTERP` in `readelf -l` output. It fails on inspection
  errors, skips scripts/non-executable data and inspects real files rather than duplicate symlink paths. This check
  MUST cover newly installed executables without another binary allowlist or CMake-cache feature parser.
- **Required files:** `packaging/runtime-check.sh` owns `NETDATA_LIBEXEC_PARTS`, executable-presence failures and
  selected privilege checks. `packaging/makeself/jobs/81-netdata-runtime-check.sh` supplies the install prefix and
  architecture-specific `NETDATA_SKIP_LIBEXEC_PARTS`. New required plugins MUST be checked against these owners;
  presence checks MUST NOT be duplicated in job80.
- When adding or renaming a plugin executable shipped in a static archive, check its intended owner, group and mode.
  For `root:netdata`, the installed filename MUST appear in the plugin ownership list in
  `packaging/makeself/install-or-update.sh`. That loop assigns the target's local group after account creation.
  Apply any required setuid mode or file capabilities after the ownership change.
- `artifact-verification-static` in `.github/workflows/build.yml` checks execute access as the installed `netdata` user.
  For a `root:netdata` plugin with a fixed mode, add a `check_plugin_permissions` call with that mode. The helper checks
  optional plugins when present. Validate ownership on a fresh install whose local group ID differs from the archive's.
  A world-executable plugin can pass the access check with the wrong group.
  See `packaging/makeself/README.md#state-permissions-during-updates`.
- **Feature opt-outs:** a source installer flag does not prove the official static pipeline permits that binary to
  be absent. Trace the actual build flags and runtime skip policy before changing validation. A linkage scan can
  pass with a missing plugin while the following runtime job correctly fails.
- **Validation:** use `packaging/installer/tests/test_ipmi_delivery.py` as the existing regression owner for whole-tree
  scanning and required-IPMI checks. Scanner changes SHOULD exercise real static and dynamic ELF executables in
  Linux, including an extra path outside familiar plugin names, whitespace, non-ELF executables and readelf failures.
  Stubbed tool output checks control flow; it does not establish ELF compatibility or validate a complete artifact.

## Pre-flight (DO NOT SKIP)

For an authorized build, establish these prerequisites before spending build time. The launcher bind-mounts the
checkout writable and replaces generated artifacts; preserve existing results that must survive the build.

### Gotcha #1: submodules must be initialized

The build configures with CMake against vendored sources at:

- `src/aclk/aclk-schemas/`
- `src/collectors/debugfs.plugin/libsensors/vendored/`

If either is empty, CMake aborts after ~2 min with:

```
Cannot find source file: vendored/lib/access.c
No SOURCES given to target: vendored_libsensors
ABORTED  Failed to configure Netdata sources.
```

A plain fresh clone or linked worktree may have uninitialized submodules. Inspect `git submodule status` and local
submodule changes first. Initialize missing required sources for the authorized build; do not reset modified or
divergent submodules merely to make the status clean. For each required path listed above whose status begins
with `-`, set `missing_required_submodule` to that exact path in the same shell invocation as the command below.
Repeat that assignment and command once per selected path; do not assume shell variables persist across separate tool calls:

```bash
git submodule update --init -- "${missing_required_submodule:?set one uninitialized required submodule path}"
```

The path argument confines initialization to the selected missing module. Do not use an unscoped or recursive update:
that can move already initialized modules to recorded commits, including unrelated or deliberately divergent modules.

Verify with `git submodule status`: `-` means uninitialized, `+` differs from the recorded commit, and `U` is
conflicted.
A leading space confirms the recorded commit, not the absence of local edits. Investigate differences before proceeding.

### Gotcha #2: refresh the cached docker image

The launcher pulls the target-platform image only when it is missing; it removes a cached image with a mismatched
platform first. A previously observed stale image failed checksum verification with:

```
sha256sum: unrecognized option: c
SHA256 verification of tar file libnetfilter_acct-1.0.3.tar.bz2 failed (rc=1)
expected: <hash>, got <same-hash>
```

`functions.sh` uses `sha256sum --c --status`; an implementation lacking that option can fail despite matching bytes.
This symptom is evidence to inspect the image/tool, not proof of a specific Alpine version. For a normal build session,
refresh the intended platform's image and record its identity; a deliberately pinned reproduction should retain its
selected image. The quick-start pull above targets native x86_64; use `--platform` from `uname2platform.sh` for other
targets.
A pull can replace the cached tag; current registry contents are not established by this skill.

## Output artifacts

Job `99-copy-archives.sh` writes to `artifacts/` (gitignored, host-side, owned by your user):

```
artifacts/
├── netdata-x86_64-latest.gz.run            # copied alias of the versioned archive
├── netdata-x86_64-v2.10.0-171-nightly.gz.run
├── netdata-latest.gz.run                   # x86_64 only — generic alias
├── netdata-v2.10.0-171-nightly.gz.run      # x86_64 only — generic alias
└── cache/                                  # build cache, see below
```

For non-x86_64 builds, only the two `netdata-<arch>-*` files are produced (`packaging/makeself/jobs/99-copy-archives.sh:25-30`).

Verify a build:

```bash
ls -la artifacts/
sha256sum artifacts/netdata-x86_64-latest.gz.run

# What's inside (read-only inspection, does not run the installer)
sh artifacts/netdata-x86_64-latest.gz.run --info
sh artifacts/netdata-x86_64-latest.gz.run --list | head
```

Each `.gz.run` is a `makeself` archive: a shell prefix that extracts the gzipped tar embedded after it. Run it as root on the target to install.

## Build cache

`artifacts/cache/<arch>/<tuning-flags-hash>/<job-key>/` holds compiled third-party build trees. Jobs use the
versions pinned in `packaging/makeself/bundled-packages.version` for their build directory names.
`packaging/makeself/functions.sh` owns the path and reuse logic in `cache_path()`, `fetch()`, `fetch_git()`,
and `store_cache()`.

Implications:

- First build: ~22-25 min on a 24-core host (most time = third-party compile + Rust crate compile + LTO link of the C plugins).
- Cache hit: ~10-15 min (skips the third-party deps; only the netdata sources rebuild).
- The cache survives `git checkout` and `git clean -fd` (it's under the gitignored `artifacts/`).
- A version bump changes that dependency's build directory. Other dependencies can reuse their cached trees.
- A builder image with different packages or compiler versions can reuse the same entry when the architecture,
  tuning flags, job key, and versioned build directory match. For a cold rebuild, build in an isolated checkout
  with no restored cache, or preserve the exact cache entry outside the active cache path. Keep the rest of
  `artifacts/` to preserve installers and caches for other architectures. Any deletion still needs the existing
  task authorization.

## Cross-architecture builds (aarch64, armv7l, armv6l)

```bash
./packaging/makeself/build-static.sh aarch64
./packaging/makeself/build-static.sh armv7l
./packaging/makeself/build-static.sh armv6l
```

Emulation is decided by what the host can execute, not by the architecture name (step 3 of "What you actually run").
An arm64 host with 32-bit ARM support builds `armv7l`/`armv6l` natively. Some arm64 CPUs cannot run 32-bit ARM code,
including part of the GitHub-hosted `ubuntu-24.04-arm` pool. CI does not emulate there: the lane fails fast and is
re-run on another runner (`packaging-component-releases`, "Runners and native distribution"). Emulated builds:

- Run all C/Rust/Go compilation under QEMU emulation. A compile benchmark (32-bit ARM on arm64) ran about 11× slower
  than native, so a build that takes 25 minutes natively takes hours.
- Are CPU-bound, not network-bound — the source download is one-time.
- Can fail in ways native builds do not (e.g. Rust LTO under QEMU has historically OOMed; libbpf BPF skeleton generation has hit qemu syscall edge cases; 32-bit programs on a 64-bit host can get `Value too large for defined data type` reading directories, seen with cargo's git cache in an `armhf` package build). When you see a failure that isn't on x86_64 native, suspect QEMU first.

## Debug builds

```bash
./packaging/makeself/build-static.sh x86_64 debug
```

Sets `NETDATA_BUILD_WITH_DEBUG=1` (`packaging/makeself/build.sh:9-22`), which selects reduced C optimization
(`-O1 -ggdb`) and internal checks in the Netdata build job. Historically the archive was about twice the size, with
slower runtime useful for valgrind/gdb. The `README.md` in `packaging/makeself/` documents valgrind invocation.

## Common failures

| Symptom | Job | Cause | Fix |
|---------|-----|-------|-----|
| `Cannot find source file: vendored/lib/access.c` | 70 (CMake configure) | Submodules not initialized | Initialize only the missing required path under Gotcha #1 |
| `sha256sum: unrecognized option: c` then `expected: X, got X` | 11 / 20 / 30 / 40 / 50 | Image checksum utility lacks the required option; stale image is one observed cause | For a normal build, refresh the intended platform image under Gotcha #2; retain pinned reproduction inputs |
| `No cached copy of build directory for X found, fetching sources instead.` (every run) | any third-party | `artifacts/cache/` removed or arch dir missing | Normal on first build; persists for the next run |
| `Could not find a usable OCI runtime` | n/a | Neither docker nor podman in `$PATH` | Install one |
| `This <arch> host cannot run linux/arm/vN containers, and SKIP_EMULATION is set` | n/a | Host cannot run the target natively and emulation is off (CI native lanes) | In CI the job is re-run automatically; locally, unset `SKIP_EMULATION` to emulate |
| `Still cannot run linux/arm/vN containers after registering QEMU emulation` | n/a | Host cannot run the target and registration failed or was refused: rootless Podman, no `binfmt_misc`, or an existing handler without the `F` flag (binfmt reports "already registered") | Use a rootful engine, or fix the host's binfmt handler |
| Runtime check times out waiting for localhost:19999 | 81 | Agent did not become reachable within the bounded wait; cause is not yet established | Inspect the job log and `netdata.log`, then diagnose startup |
| `Ooops. <path> is not a statically linked binary!` | 80 (static check) | An installed executable ELF has a `PT_INTERP` header (dynamically linked) | See "Dynamic binary in job 80" below |
| OOM kill mid-Rust compile under QEMU | 70 | QEMU + Rust LTO is memory-hungry | Use a suitably provisioned native builder or investigate actual job parallelism; the launcher exposes no `PROCESSORS` knob |

### Dynamic binary in job 80

- **Likely cause:** CMake targets get `-static` from `CMAKE_EXE_LINKER_FLAGS`. A binary linked by a custom command,
  such as `go build` with `CGO_ENABLED=1`, does not.
- **Find it:** read the `ldd` output the job prints, then the command that linked that binary.
- **cgo fix:** under `STATIC_BUILD`, add `-linkmode=external -extldflags=-static` to `-ldflags` and every
  dependency's static link flags to `CGO_LDFLAGS`. Example: `packaging/cmake/Modules/NetdataPluginEBPF.cmake` uses
  libelf's `pkg-config --static` flags plus `-lbpf` and `-lz`.

The build script exits with `Build failed.` on any job failure (`packaging/makeself/build.sh:44-52`). For an
interactive TTY launch, `DEBUG_BUILD_INFRA=1` is forwarded and opens a `bash` shell on failure; the non-TTY
branch does not forward it. Use an interactive launch when that diagnostic shell is needed.

## Watching a long-running build

Prefer the execution tool's tracked session for a long build. If using a shell background job, give it a fresh task
directory and capture its PID immediately:

```bash
BUILD_RUN="$(mktemp -d "${TMPDIR:-/tmp}/netdata-build.XXXXXX")" || exit $?
LOG="$BUILD_RUN/build.log"
nohup ./packaging/makeself/build-static.sh x86_64 > "$LOG" 2>&1 &
BUILD_PID=$!
printf '%s\n' "$BUILD_PID" > "$BUILD_RUN/build.pid"

# Progress
grep -E '^ --- running' "$LOG"          # job-level milestones
tail -f "$LOG"                          # streaming output
docker stats --no-stream                # CPU/RAM of the running container
```

Before stopping it, verify the recorded PID still belongs to this task; stopping the launcher does not prove its
container stopped. Inspect the task container identity separately and never terminate by a broad process name.

Indicators the build is alive (output buffering can stall the log for minutes during heavy compile):

- `ps -eo pid,pcpu,comm --sort=-pcpu | head` shows `rustc`, `cc1`, `lto1-ltrans` near 50-70% each.
- `docker stats` shows the static-builder container at hundreds of % CPU.
- The container's working set in `docker stats` keeps changing.

## Deploying to a target

Use this only for the requested target installation, with a matching architecture and the requested update policy.

```bash
# Copy
scp artifacts/netdata-x86_64-latest.gz.run target-host:/tmp/

# Install (on the target, as root)
ssh target-host
sudo sh /tmp/netdata-x86_64-latest.gz.run
# installer flags after the bare `--`; common: --dont-start-it, --disable-telemetry,
# --stable-channel, --nightly-channel, --certificates <mode>
```

`packaging/makeself/install-or-update.sh` installs the updater without enabling it; `--auto-update` is ignored,
and `--no-updates` is an unknown option. Check existing updater scheduling separately when testing updates.
For state preservation and its regression suite, see `packaging/makeself/README.md#state-permissions-during-updates`.
For changes to staging or archive headers, trace kickstart, updater and `packaging/makeself/prepare-fleet.py`
consumers. Exercise the real makeself producer/caller boundary with a harmless archive; the existing examples are
`packaging/installer/tests/test_static_install_callers.py` and `packaging/installer/tests/test_prepare_fleet.py`.
Include the chosen executable temporary directory across privilege elevation and relocated state directories.

The installer always installs into `/opt/netdata`. It extracts to temporary staging before the installation owner
changes live files. Executing with `--target` or `--keep` is refused; those options are for `--noexec` inspection only.
For enrolled DEM installations, `packaging/installer/DEM-RUNTIME.md#paired-agent-updates` owns companion verification
and activation. Both routes use the same static payload overlay; a failed Agent installation needs normal repair,
not a DEM executable snapshot. Verify this separately from extraction and retain the runtime ownership checks.

Read-only archive metadata/listing:

```bash
sh artifacts/netdata-x86_64-latest.gz.run --info     # makeself metadata
sh artifacts/netdata-x86_64-latest.gz.run --list     # full file manifest
```

For requested extraction, use a fresh directory. `--noexec` skips the installer but still writes files and does not
bypass the archive's root requirement. `--target` here controls extraction, not a supported alternate install prefix.

```bash
EXTRACT_DIR="$(mktemp -d "${TMPDIR:-/tmp}/netdata-extract.XXXXXX")" || exit $?
sudo sh artifacts/netdata-x86_64-latest.gz.run --target "$EXTRACT_DIR" --noexec --keep
```

For authorized unattended extraction, add `--accept` to accept the embedded license. `--noexec` alone does not
suppress the license prompt: `packaging/makeself/makeself-header.sh::MS_PrintLicense` handles it independently.
Without an answer, an invocation with closed stdin can repeatedly prompt instead of extracting.

Keep the extracted files for inspection; do not reuse an existing destination or remove unrelated files.

## How to extend this skill

Capture timing and authorization follow `AGENTS.md#knowledge-capture`. Authorized recipes for build failures,
architecture-specific quirks, and reusable workflows belong in `how-tos/`, with an entry in `./how-tos/INDEX.md`.
Keep `SKILL.md` focused on the workflow and route detailed recipes through the catalog.

## Source-of-truth pointers

- `packaging/makeself/README.md` — high-level user-facing doc (architectures, valgrind notes).
- `packaging/makeself/build-static.sh` — host-side launcher, arch matrix, docker invocation.
- `packaging/makeself/build.sh` — in-container entry; debug-flag parsing.
- `packaging/makeself/run-all-jobs.sh` — job runner.
- `packaging/makeself/functions.sh` — `cache_path()`, `fetch()`, `fetch_git()`, `store_cache()`, `progress()`, `run()` helpers.
- `packaging/makeself/jobs/*.sh` — the ordered build steps.
- `packaging/makeself/bundled-packages.version` — pinned versions of openssl, curl, bash, libunwind, libnetfilter_acct, ioping.
- `packaging/makeself/uname2platform.sh` — arch → docker `--platform` translation.
- `packaging/ensure-container-platform.sh` — probes the target platform, then registers QEMU or fails fast
  (`SKIP_EMULATION`); shared with the Docker and native package workflows.
- `packaging/makeself/makeself.sh`, `makeself-header.sh` — vendored makeself archive builder.
