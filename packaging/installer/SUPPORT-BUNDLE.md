# netdata-support-bundle — the Netdata support bundle

`netdata-support-bundle` collects a **diagnostic bundle** (tarball on POSIX
systems, zip on Windows) that users attach to support tickets, so support gets
everything it needs on first contact instead of asking for it over multiple
round trips.

- POSIX systems (Linux, Docker, static installs, macOS/BSD best-effort):
  [`netdata-support-bundle`](netdata-support-bundle)
- Windows: [`netdata-support-bundle.ps1`](netdata-support-bundle.ps1)

The POSIX file is intentionally **extension-less** (`netdata-support-bundle`, not
`.sh`): the installed command and its repository path stay implementation-neutral,
so a future reimplementation (e.g. in Rust) can replace it at the same path and
command name without changing any build/packaging reference. It is a `/bin/sh`
script today (see the shebang). The Windows counterpart keeps `.ps1` because
PowerShell requires the extension to execute a script; on Windows a future
replacement is shipped through the MSI packaging instead.

```sh
# installed with the agent (in PATH, like netdatacli):
sudo netdata-support-bundle

# static installs:
sudo /opt/netdata/usr/sbin/netdata-support-bundle

# For an older agent, download from an immutable release tag that contains the
# tool. Never pipe a URL into a root shell and never use the mutable master ref.
tag='<TRUSTED_NETDATA_RELEASE_TAG>'
t=$(mktemp "${TMPDIR:-/tmp}/netdata-support-bundle.XXXXXX")
trap 'rm -f "$t"' EXIT HUP INT TERM
curl -fsSL -o "$t" "https://raw.githubusercontent.com/netdata/netdata/$tag/packaging/installer/netdata-support-bundle" \
  || wget -qO "$t" "https://raw.githubusercontent.com/netdata/netdata/$tag/packaging/installer/netdata-support-bundle"
```

Inspect the downloaded script. Only after that separate review, run:

```sh
sudo sh "$t"
```

```powershell
# Windows (elevated PowerShell):
powershell -ExecutionPolicy Bypass -File "C:\Program Files\Netdata\usr\libexec\netdata\netdata-support-bundle.ps1"
```

Both scripts share the directory layout and `MANIFEST.json` schema
(`netdata-support-bundle/v2`), including the streaming-key and raw SNMP exceptions.
Platform-specific implementation details are identified below. When changing a
shared contract, update both implementations unless the work is explicitly scoped
to one platform; document any resulting difference. The Unix maintainability
refactor described below does not change the PowerShell implementation.

SNMP troubleshooting uses an explicit raw-evidence option:

```sh
sudo netdata-support-bundle --include-snmp-diagnostics
```

The Windows equivalent is `-IncludeSnmpDiagnostics`. Both add existing built-in
SNMP evidence to the same archive. This evidence is **unsanitized**; share the
bundle through a restricted support ticket. Default bundles omit these files.

## Design contract (do not regress these)

| guarantee | implementation |
|---|---|
| Minimize system impact | self-demotion to idle CPU/IO priority (`nice -n 19` + `ionice -c 3` / `PriorityClass = Idle`); per-command timeout (10 s default, via `timeout` or a portable watchdog — the watchdog kills the direct child only, a documented limitation); global deadline checked before collectors (filesystem operations, sanitization and final packaging can exceed the admission deadline); size caps (5 MiB per log, 1 MiB per file, 2 MiB per command/API output); read-only — writes only its private staging dir and the final artifacts, never restarts or reconfigures anything; artifacts are published with `O_EXCL` so pre-existing files or symlinks in shared tmp dirs are never followed |
| Works when the agent is dead | no hard dependency on a running agent; the most valuable crash artifacts (status file, logs, buildinfo via the binary) are collected from disk; a `07-runtime/AGENT-WAS-DOWN.txt` marker is written instead of API captures |
| Standard captures redact secrets | non-optional single-pass sanitizer; see "Sanitization" below. The streaming API key in `stream.conf` is kept verbatim (see "The streaming API key exception"). Explicitly included SNMP evidence bypasses sanitization entirely (see "Raw SNMP evidence") |
| Source bytes preserved | collected files keep their byte-order mark, their per-line terminators (CRLF/CR/LF, including on lines the sanitizer rewrote) and a missing final newline, so an encoding fault in the user's file is still visible in the bundle |
| Standard captures pseudonymize PII by default | IPs (v4+v6), MACs, emails, this host's names, the invoking user, child/mirrored node hostnames and stream destinations are replaced with **stable** pseudonyms (`ip-1`, `private-host-1`) so cross-file correlation still works; the private map is saved **next to** the bundle, never inside it; `--no-obfuscate` / `-NoObfuscate` opts out |
| Text caps preserve sanitizer boundaries | all caps cut at LINE boundaries, so a secret can never straddle the cut and dodge the line-based sanitizer; a capped tail with no line break at all is withheld entirely; sanitizer failures withhold the file content (fail closed) |
| Legible to humans AND AI agents | triage-ordered numbered directories; sanitized file copies have no injected provenance headers; provenance headers only on command captures; `MANIFEST.json` indexes every file with safe origin + sanitization state; `summary.txt` opens with a triage read-order |

## Platform support

| platform | status | notes |
|---|---|---|
| Linux (glibc, systemd) | tested | full collection incl. journal namespace |
| Linux (musl/BusyBox, e.g. Alpine) | tested | BusyBox `timeout` has no `-k` (auto-detected); file logs instead of journal |
| Docker (official image) | tested | agent logs live in `docker logs` on the host — bundle includes a marker with the exact command to run and attach; `/proc/1/environ` needs `CAP_SYS_PTRACE` (fallback to exec env) |
| Static builds (`/opt/netdata`) | tested paths | all paths resolved under the prefix |
| FreeBSD | best effort | `/usr/local/etc/netdata` + `/var/db/netdata` paths, `sockstat` fallback, `ps -H` threads; no `/proc` items |
| macOS (Homebrew) | best effort | `/usr/local` and `/opt/homebrew` prefixes, `sysctl`/`vm_stat` fallbacks, `ps -M` threads |
| Windows | tested in CI | Windows PowerShell 5.1 runs the adversarial suite and builds/opens a complete fixture zip; PowerShell 7 runs the same sanitizer suite. Daemon logs come from the ETW channels (`Netdata/*`), not `NetdataWEL`, on any build with `HAVE_ETW` — which is every `OS_WINDOWS` build |

Portability rules the POSIX script obeys (keep them when editing):

- POSIX `sh` only — no bashisms (users run it with `sh`, `dash`, BusyBox `ash`).
- **No `{n,m}` regex intervals inside the awk sanitizer** — older BSD awks
  treat them as literal braces, which would silently disable redaction.
  Character classes are written out explicitly instead.
- Feature-detect, never assume: usable `ionice`, `journalctl`, `coredumpctl`,
  `curl`/`wget`, `ss`/`sockstat`/`netstat`,
  `free`/`sysctl`, `/proc` availability are all probed before use.
- Every external command is optional: a missing tool degrades that one file,
  never the run.

## Why this exists (evidence)

Analysis of the full Freshdesk ticket history (443 tickets, 2026-07) and 287
maintainer comments across 79 GitHub bug threads showed:

- 24% of support tickets required at least one "please provide X" round trip
  (average 1.7 per ticket; some needed 3+), each adding a day or more of
  latency and eroding customer confidence.
- The asks are highly repetitive. Everything ranked below the top-20 asks fits
  in one automated collection pass.

Every item collected maps to a recurring support ask. That mapping is the
"why" column in the tables below. When adding a new item, add its why.

## What is collected, and why

### `summary.txt`, `MANIFEST.json`, `README.md` (bundle root)

| item | why |
|---|---|
| `summary.txt` | one-page human overview; opens with agent state and a "read order for triage" per issue class, so support (or an AI agent) starts at the right file |
| `MANIFEST.json` | machine-readable index: every file with its origin (command / source path / API endpoint), size, and sanitization state; lets AI tooling navigate the bundle without guessing |
| `README.md` | self-documentation for whoever receives the bundle |

### `01-system/` — platform context

| item | why |
|---|---|
| kernel/OS/architecture, distro | first question in the bug template; kernel regressions have been root causes (two GitHub issues traced to kernel changes) |
| memory, disks, CPU count, uptime | capacity questions asked in most performance tickets |
| virtualization / container detection, cgroup version | OpenVZ/LXC/CageFS visibility problems are a recurring collector-failure class |
| **clock/time sync** | clock drift on children silently breaks streaming and cloud auth — maintainers explicitly ask ("check if the clock on child nodes is drifting") |
| `/proc/self/mountinfo` (POSIX) | namespace visibility issues ("cannot open /proc/diskstats") are diagnosed from the mount table |
| kernel OOM/segfault messages | evidence of the kernel killing netdata — distinguishes crashes from kills |
| SELinux/AppArmor state | MAC denials cause silent collector failures |

### `02-install/` — how netdata got here

| item | why |
|---|---|
| `.environment` file | install method, flags, release channel, custom CFLAGS (`-ffast-math` alone broke dbengine once); contains no secrets |
| `.install-type` marker | `kickstart-build` / `kickstart-static` / `oci` / `binpkg-*` — determines which update/troubleshoot paths apply |
| package manager info | version skew between repo package and expectation is a recurring theme |
| container context (env, cgroup, pid 1) | missing `init: true`, missing `pid: host`, and wrong images are recurring Docker-ticket root causes; `NETDATA_*` env values pass through the sanitizer |

### `03-process/` — the running agent

| item | why |
|---|---|
| netdata process tree with CPU/memory | "netdata is eating my CPU/RAM" tickets need this first |
| **per-thread CPU** (POSIX) | maintainers ask users to find the hot thread in htop; this captures it non-interactively |
| `/proc/PID/status`, `limits`, fd count | leak and limit diagnosis |
| agent process environment (sanitized) | proxy/claiming issues: the env the service sees differs from the user's shell — asked explicitly in GitHub threads |
| zombie process check | plugin-reaping failures in containers (`init: true` guidance) |

### `04-config/` — configuration

| item | why |
|---|---|
| **effective running config** (`GET /netdata.conf`) | the #1 GitHub maintainer ask; shows the merged config the agent actually uses and annotates unrecognized options — resolves "my config is ignored" outright; authoritative over on-disk files |
| on-disk `netdata.conf`, `stream.conf`, cloud/claim conf, `go.d.conf`, go.d/health.d/python.d/charts.d/statsd.d user files, `exporting.conf` | the files users were asked to paste, ticket after ticket (child stream.conf + parent `[web]`/`[stream]` sections is a canned Freshdesk ask); **all pass the sanitizer**, and their bundle paths mirror their paths relative to the config directory |

### `05-logs/` — history

| item | why |
|---|---|
| systemd journal, **including `--namespace=netdata`** | the agent logs to its own journal namespace on systemd installs — plain `journalctl -u netdata` misses almost everything; support asks for "a complete log from start until the problem" |
| `/var/log/netdata/*.log` tails (size-capped) | non-systemd installs, static builds, macOS/BSD |
| Windows Event Log: the five **ETW channels** (`Netdata/Daemon`, `Netdata/Collectors`, `Netdata/Health`, `Netdata/Aclk`, `Netdata/Access`) plus `NetdataWEL` and Netdata records from `Application`, in one merged file, with channel state | every `OS_WINDOWS` build defines `HAVE_ETW` (`CMakeLists.txt`) and `netdata-conf-logs.c` then picks `etw`, so the daemon logs into the manifest-declared `Netdata/*` channels (`wevt_netdata_mc_generate.c`). Querying only `NetdataWEL` returned **no daemon logs at all** on a default install. Ordered for triage, with `Netdata/Access` last and on the smallest budget since it is by far the highest volume; channel state is included because a disabled or full channel is otherwise indistinguishable from "the agent logged nothing" |
| updater service journal | update failures; the updater keeps no persistent log file |
| **coredump metadata** (`coredumpctl list`, never the dumps) | tells support a dump exists and matches the crash time — the dump itself is fetched later only if needed |
| docker marker file | in containers the log "files" are symlinks to stdout — history only exists in `docker logs` on the host; the bundle says raw logs must not be attached and gives a private capture/review/redaction workflow using the requested time window |

### `06-state/` — persistent state

| item | why |
|---|---|
| **`status-netdata.json`** (the lib or cache directory, newest non-empty copy wins; the agent's last-resort copy in shared `/tmp` is not collected) | the single most valuable crash artifact: last exit reason, fatal line/file/function, signal, **stack trace** — same data that feeds agent-events crash telemetry; support gets crash forensics with zero extra round trips |
| `status-netdata-progress.json` (same locations) | the shutdown step the agent was in when its shutdown was cut short (e.g. killed by `docker stop`); written during shutdown, removed at the next start |
| state dir aggregate inventory | unexpected file counts/sizes without exposing filenames that may themselves be live tokens, hostnames, or job identifiers; **contents of secret files are never read** (see exclusions) |
| claim state (`claimed_id` only) | claim id is the identifier support needs to find the node in Cloud; a non-persisted `cloud.d` across restarts is a known Freshdesk root cause |
| db disk usage per tier + sqlite sizes | retention questions ("why do I only have N days") are answered by tier sizes vs configured limits |
| dyncfg files (sanitized) | jobs created via UI live here, not in `/etc/netdata` — invisible in classic config collection |
| python.d job statuses, health silencers | which python.d jobs exist/fail; why alerts are silent. **go.d job state is NOT here** — go.d moved it into dyncfg, so it is captured live in `07-runtime/dyncfg-tree.json` and is unavailable when the agent is down, or when neither `netdatacli` nor the API can serve it |

### `07-runtime/` — live agent state (API and command pipe)

| item | why |
|---|---|
| `/api/v3/info` | best single call: structured buildinfo, features, cloud status, per-tier retention — and it works even under bearer protection |
| `/api/v1/info`, `/api/v2/node_instances` | children, streaming state, `db_size`, metric counts — the exact endpoint maintainers ask for in retention/memory tickets |
| `/api/v3/stream_info`, `/api/v1/aclk` | streaming and cloud-connection diagnostics |
| active alerts + alert instances | alert tickets are the single biggest Freshdesk theme |
| `/api/v1/functions`, `/api/v1/ml_info` | which plugins expose what; ML state |
| **`netdatacli dyncfg-tree`**, falling back to **`/api/v3/config?action=tree`** (dyncfg tree) | the authoritative collector job state: every go.d and scripts.d job with its status, plus service discovery, vnodes, secret stores and alert prototypes. The dyncfg statuses are `accepted`, `running`, `failed`, `disabled`, `orphan`, `incomplete`, `standby` and `none` (`src/libnetdata/inicfg/dyncfg.h`) — a `disabled`, `orphan` or `standby` job is a state, not a collection fault (`standby`: enabled, but another Agent collects it). go.d stopped writing job state to disk when its job manager moved to a single-owner command kernel, so the live tree is the only place a bundle can capture it. **The bundle asks `netdatacli dyncfg-tree` first**: the command pipe is reachable only by root, the `netdata` user and members of the `netdata` group, the agent answers it as a signed-in member of its own Space without sensitive-data access, so the user details of configurations changed through the UI or API are hidden. On Windows, `netdatacli.exe` requires an elevated (Administrator) shell. It is tried even when the web API is unreachable, so the tree can sit next to `AGENT-WAS-DOWN.txt`, and its manifest row has kind `cmd` and origin `netdatacli dyncfg-tree` (`netdatacli.exe dyncfg-tree` on Windows). On POSIX the bundle finds `netdatacli` on PATH, next to the `netdata` binary, or at `/opt/netdata/bin/netdatacli` (static installs, not on PATH). When `netdatacli` is not found, the agent predates the command, or the bundle cannot reach the pipe, it falls back to the API. **`/api/v3/info` answers with no access check but `/api/v3/config` sits behind the dyncfg ACL**: agents that require a signed-in Space member to list the tree, and older agents under bearer protection, yield a reachable API and an unavailable tree; the bundle cannot authenticate, because bearer token filenames are themselves live tokens and are never collected. Bundles from older scripts, and fallback captures from older agents, can therefore hold the marker described next. When the API fallback was attempted and failed, the file holds a JSON marker on both platforms — the same treatment `perflib.json` gets — stating that it is NOT evidence that no jobs exist. The POSIX marker also embeds the observed capture error; the PowerShell helper deletes the response on failure, so there is nothing left to embed and its marker carries the explanation only. A fallback the global deadline skipped before it was attempted differs per platform: on POSIX it leaves no file and no manifest row at all, so read its absence through the deadline rather than as a refusal; on Windows the marker below is still written, with its manifest row, because `Save-Api` returns early without a file and the marker block only checks that the file is missing. The marker does not assert a cause: a refusal, a timeout, a transport error, an HTTP failure and an exceeded deadline all look alike at that point. Large installs can exceed the 2 MiB API cap; the capture then holds the standard withheld-body marker rather than a truncated tree |
| `netdata -W buildinfo` + `buildinfojson` | required by the bug template; the paths section proves which config dirs the binary uses; works with the daemon **down** |
| `netdata -W cmakecache` | authoritative record of how the agent was built (compiler flags, enabled/disabled plugins, configured paths) — a superset of buildinfo; pinpoints build-time causes (a disabled plugin, a custom flag) that buildinfo alone can miss |
| `netdata -W perflibdump -perflibfile` (Windows) | performance-library counter/instance metadata — the most common Windows support class is perflib-related (e.g. PerflibSMB); collected as a file so a large dump is not truncated, and sanitized like any other file. Reads `HKEY_PERFORMANCE_DATA`, so it needs an elevated session and can be slower than other commands: the collector pre-checks elevation, uses a 30s timeout floor, and never drops it silently — when it cannot run, `perflib.json` holds a JSON marker stating why (not elevated, timed out, or an access error) so support sees the reason instead of a missing file |
| `netdatacli aclk-state json` | canned Freshdesk ask for cloud issues |
| netdata self CPU/memory/clients CSVs (10 min, bounded) | replaces the "please send a screenshot of the Netdata memory charts" round trip |

On Unix, all local API reads (including probes and hostname preseeding) use one
transport targeting `127.0.0.1:19999`. It clears proxy environment variables and
explicitly disables curl/wget proxy use. Cloud connectivity probes retain the
normal proxy configuration so they represent the installation's network path.

### `08-network/` — connectivity

| item | why |
|---|---|
| `netdata-sockets.txt` (all visible, platform-supported sockets owned by the Netdata process tree) | dashboard reachability, port conflicts, stuck connections, and plugin networking tickets; TCP states are retained, while UDP and Unix-domain records use their native state representation; unavailable socket classes are reported rather than inferred |
| DNS config, proxy env/config (sanitized) | claiming-behind-proxy is a recurring theme; DNS misconfiguration breaks cloud connectivity |
| Netdata Cloud reachability (TCP plus certificate-validating HTTPS/TLS probe; no bundle data sent) | separates network problems from agent problems in one step |

### `09-permissions/` — why the agent cannot read/execute something

Mode bits alone explain almost nothing here: plugins rely on **file
capabilities** and setuid bits, distributions apply **SELinux/AppArmor**
confinement, and packagers use **ACLs**. None of that shows in an `ls -la`.

| item | why |
|---|---|
| **agent user and groups** (`09-permissions/netdata-user.txt`) | journal and device access commonly rests on one of three mechanisms — a file capability on the plugin, membership of the journal group by the agent user, or an ACL on the journal directory — on top of ordinary mode bits and any MAC policy, both of which the other rows cover. The capability sweep covers the first; this covers the second. Without it a host relying on group membership is indistinguishable from a broken one |
| **journal directories** (`/var/log/journal`, `/run/log/journal`, in `netdata-paths.txt`) | the third mechanism. On a default systemd host these are `root:systemd-journal` with an ACL, and an ACL is invisible to `ls` — so this is the permission evidence for journal access, complemented by the opt-in plugin debug capture below, which shows what the plugin actually reported. A recurring `systemd-journal.plugin` support class |
| **`plugins.d`**: mode, ownership, setuid/setgid bits and per-file **capabilities** (`getcap`) | a dropped capability or lost setuid bit is a top cause of "this collector shows no data" — a stock install has seven capability-bearing plugins (`apps.plugin`, `debugfs.plugin`, `go.d.plugin`, `network-viewer.plugin`, `perf.plugin`, `slabinfo.plugin`, `systemd-journal.plugin`) and several setuid ones |
| all netdata paths (config dir, `netdata.conf`, `stream.conf`, `ssl/`, log/lib/cache dirs, `plugins.d`, the binary): mode, owner, **extended attributes**, **security context**, **ACLs**, non-default ext2/3/4 file flags | an immutable (`i`) flag on a state directory silently blocks the agent's own writes, and an SELinux mislabel fails collectors with nothing in the agent log |
| Windows: ACLs with inheritance state, protected-ACL detection, integrity labels, alternate data streams | a `Zone.Identifier` stream marks a file downloaded-and-blocked; a protected (inheritance-disabled) ACL is a common post-restore breakage |

`plugins.d` locations come from the binary prefix, the known install prefixes
and `<config>/custom-plugins.d`. A `[directories] plugins` override in
`netdata.conf` is deliberately not read, so no config-derived value is ever
handed to a collector.

Tools are feature-detected and a missing one is reported rather than skipped.
`getfattr` ships in the `attr` package, **not** installed by default on
Debian/Ubuntu, so without it the collector falls back to `getcap` and `lsattr` —
the attributes that actually break netdata. macOS uses `xattr -l`, FreeBSD
`lsextattr`.

## What is NEVER collected

These are excluded by design. **Do not add them.**

- `cloud.d/private.pem` (ACLK private key), `cloud.d/token` (claim token)
- `bearer_tokens/` (the **filenames** are live API tokens), `netdata.api.key`,
  `mcp_dev_preview_api_key`, `netdata_random_session_id`
- `/etc/netdata/ssl/` and any `*.pem` / `*.key`
- dbengine data files (metric data, GBs), `ml.db`, `registry.db` (person GUIDs
  and dashboard URLs)
- metric values other than netdata's own bounded self-monitoring charts, except
  values already captured in explicitly requested raw SNMP diagnostic files
- anything outside netdata's own scope (no full system journals, no other
  services' logs, no packet captures)

## Requested plugin debug (opt-in)

`--include-plugin-debug` is the **only** option that executes a collector, which is why it is opt-in
and off by default: the design contract above promises the tool is read-only.

It runs `systemd-journal.plugin debug` as the agent's own user (via `runuser`, falling back to `su`)
and captures **stderr only** into `09-permissions/plugin-debug-systemd-journal.txt`.

Stdout is discarded deliberately: debug mode issues a `last:200 ... __logs_sources:all` query and
writes those journal records to stdout, so collecting it would pull other services' logs into the
bundle — which "What is NEVER collected" forbids. The permission failure this option exists for is
reported on stderr, which is also what the maintainer recipe it replaces tells customers to read.

Running as the invoking root user would prove nothing about the agent's access, so the artifact
records which user it actually ran as, and says plainly when impersonation was not possible. The
agent user is resolved to a name first, because `ps` prints a bare uid for a containerised agent and
neither `runuser` nor `su` can impersonate a uid with no local account. The run carries its own
`timeout` around the plugin rather than relying on the wrapper being reaped, because debug mode gives
itself a 600s stop and the portable watchdog only kills direct children. Where `timeout` does not
exist (notably macOS) the capture says so and only the best-effort watchdog applies, so the bound is
not guaranteed there. Output is sanitized and
manifest-tracked like every other capture.

It exists because this plugin's failures are overwhelmingly permission failures, and its stderr names
the reason directly — the permission artifacts above show what the agent *has*, this shows what the
plugin *did*. Support previously had to hand customers a manual debug and `strace` recipe and receive
loose files by email; this keeps the evidence inside the sanitized, capped bundle.

Only this plugin is included. Extending the set is deliberate, not automatic: every addition executes
more code on a customer's machine.

## Raw SNMP evidence

`--include-snmp-diagnostics` / `-IncludeSnmpDiagnostics` copies the Agent's
`<state-dir>/snmp/diagnostics/` into `06-state/snmp-diagnostics/`. No additional
SNMP requests, decompression, format conversion, or installed decoder are needed.

| Item | Why |
|---|---|
| `lifecycle.zst` | Current job preparation/collection outcomes, including devices unavailable to topology. |
| `topology/checkpoint-*.zst` | Retained self-contained topology evidence and lifecycle cuts for historical reconstruction. |
| `normal/runs.json` and indexed `normal/<run-id>/device-*.zst` | Current and previous-run per-device metric, BGP, licensing, failure, and source evidence. |
| `06-state/snmp-diagnostics-status.txt` | Records whether inclusion was requested, missing/unreadable files, copy failures, and complete-file count. |

Only recognized file names and the runs named by the copied `runs.json` are
selected. Temporary files, unrelated names, symlinked directories/files, and
Windows reparse points are withheld. An invalid run index is included as raw
evidence, but no normal device directories are selected from it.

These files contain original device-returned values and identifiers. The
publisher excludes connection credentials, but arbitrary device data can still
contain secrets or personal information. **Neither secret redaction nor PII
obfuscation applies to this directory**, even when ordinary captures are
sanitized. Preserve it for private support use; do not upload the bundle to a
public issue. `--no-obfuscate` is independent of this option.

The manifest marks raw entries `sanitized: false` and `pii_obfuscated: false`.
When any raw files are included, aggregate `secrets_redacted` and
`pii_obfuscated` are also false. Standard entries retain their own sanitization
state. The `snmp_diagnostics` object records `requested`, `status`, and `files`;
status is `not_requested`, `unavailable`, `partial`, or `complete`. Complete
means all selected files copied successfully and lifecycle evidence was present;
it is not a simultaneous directory snapshot or proof that every device produced
evidence. If other files were copied but `lifecycle.zst` is missing, the result
is `partial`. An empty store remains `unavailable`.

Binary files are streamed whole through temporary staging names, then published
only after a successful copy. Text tail limits do not apply and no new binary
byte ceiling is imposed: staging and final archive space scale with the retained
compressed evidence. The existing command timeout also applies to each binary
copy (PowerShell checks between buffer operations); final packaging and blocking
filesystem calls can exceed the collection deadline. Failed or timed-out copies
are withheld rather than shipped truncated. Windows final ZIP creation uses
streaming create mode, so packaging does not retain the complete evidence
payload in memory.

The Agent replaces individual files atomically and rotates them independently.
A file can disappear between selection and opening; this produces a partial
result. Files copied together can have different timestamps. The support script
does not stop the Agent, retry until the directory stabilizes, or join historical
records to the latest lifecycle cut. See
[Collect SNMP troubleshooting data](../../docs/npm/device-metrics/collect-snmp-troubleshooting-data.md)
for capture timing, terminal-mode behavior, and operator instructions.

## The streaming API key exception

Within standard sanitized captures, the **streaming API key** is kept
verbatim, in `04-config/stream.conf` only — both the `api key` / `proxy api key`
values and the parent-side `[<API_KEY>]` / `[<MACHINE_GUID>]` section headers.
Streaming problems are diagnosed by comparing what the child sends with what the
parent accepts, and redacting it also collapsed every key section to an
identical placeholder, making per-key settings unattributable.

- **File-scoped and key-exact.** Only when the source file is named
  `stream.conf` (keyed on the source path, never the bundle path), and only for
  a key normalizing exactly to `api key` or `proxy api key`. Any other secret in
  that file, and any `api key` elsewhere, is still redacted.
- **Not applied to logs.** The parent also logs `api_key:'<key>'`
  (`src/streaming/stream-receiver-connection.c`) and children send it as a
  `key=` query parameter (`src/streaming/stream-connector.c`). Those stay
  redacted — un-redacting them would loosen rules shared with genuinely secret
  parameters such as `claim_token`.
- **Disclosed to the recipient.** Stated in the bundle's `README.md` and
  `summary.txt`, and flagged as `"streaming_api_key_redacted": false` in
  `MANIFEST.json`.

To opt out, remove or mask `04-config/stream.conf` before sending the bundle.

## Encoding fidelity

Redaction must not silently rewrite the bytes of a collected file, because the
encoding *is* sometimes the bug (a BOM in `stream.conf`, a config saved with
CRLF, a truncated file with no final newline).

Preserved through sanitization on both platforms: the byte-order mark; each
line's own terminator — CRLF, bare CR or LF — **including on lines the sanitizer
rewrote**, which previously lost the CR; and the absence of a final newline.
UTF-16/32 bodies are still withheld whole, since they carry NUL bytes. On
Windows a source that is not valid UTF-8 round-trips through ISO-8859-1, so a
Latin-1 config is not corrupted into U+FFFD.

Two encodings need special handling by the POSIX sanitizer, and both are
covered by `--selftest` vectors:

- a **BOM** used to shift every `^`-anchored rule, so a BOM-prefixed
  `[<API_KEY>]` header did not match the section rule and shipped verbatim. The
  BOM is stripped for the redaction pass and restored afterwards.
- a **CR-only** file is a single record to awk, so only its first key was ever
  examined and later secrets shipped unredacted. It is translated to LF for the
  pass and translated back.

## Redaction philosophy

This tool follows the same proportionate posture as established support-bundle
tools (sosreport, supportconfig, `kubectl cluster-info dump`, Elastic's
diagnostics): **redact the well-defined, high-value cases robustly, and treat
redaction as best-effort defense-in-depth — not a guarantee.**

Two facts do the heavy lifting and are why we do not chase completeness:

1. the tool runs on the **user's own host**, under their own account; and
2. the output is plain-text, organized, and the user is told to **review the
   bundle before sending it** (`summary.txt` and this document say so).

Concretely, we redact credential-bearing config keys, URL/DSN credentials,
JWT/Bearer/Basic tokens, PEM key blocks, `[<UUID>]` API-key sections outside
`stream.conf` (see "The streaming API key exception"), and
PII (IPs, MACs, emails, hostnames, usernames); and we never collect files that
are *pure* secrets at all (the never-collect list). We deliberately do **not**
try to parse arbitrary nested structure to prove no secret can ever slip
through — a line-based tool cannot balance nested JSON brackets or detect
indentation-based YAML block-scalar boundaries reliably, and every attempt adds
fragile regex for encodings that do not occur in the data this bundle collects.
A brittle sanitizer that tries to do everything is worse than a stable one that
does the common cases well; the durable place for structure-aware,
schema-driven redaction is inside the agent, not a portable shell/PowerShell
script. When extending the tool, prefer this restraint.

## Sanitization

Two passes, one sweep, applied to **every** collected file:

1. **Secrets — always on, not configurable:**
   - values of any key whose punctuation-normalized name contains a
     secret word or phrase:
     `api key, apikey, token, password, passwd, pwd, secret, community, bearer,
     webhook, license key, auth, credential, cookie, passphrase, proxy user,
     proxy pass, username, dsn, private key, access key, session, recipient,
     account sid, priv key` — in ini (`k = v`), yaml (`k: v`), env (`K=V`) and
     JSON (`"k": "v"`) forms, covering escaped JSON strings and numeric/scalar
     JSON values. (Aliases are matched as substrings, so only unambiguous
     secret tokens are on the list — e.g. `pat` is deliberately NOT, because it
     matches `path`.) Keys must look like real config keys (≤64 chars,
     no sentence punctuation) so prose containing "token" is not mangled.
     Exemptions are decided by the KEY, never the value: keys ending in
     `file path dir directory protection support mode level port timeout
     cookies secure log size options` describe secrets rather than being
     secrets, so `bearer token protection = no` and `api key file = /path`
     stay readable while `TOKEN=false` and `PASSWORD=/x` are redacted;
     plus the file-scoped, key-exact streaming API key exemption described in
     "The streaming API key exception";
   - argv/env-style secrets mid-line (`-token=X`, `--password "X"`,
     `CLAIM_TOKEN=X`, `api key = X` inside captured process command lines),
     including single- and double-quoted values;
   - URL-embedded credentials (`scheme://user:pass@`) and Go DSN credentials
     (`user:pass@tcp(...)`);
   - JWTs; `Bearer <value>` where the value contains a digit (real tokens do;
     this avoids mangling config prose like `bearer token protection = no`),
     `Basic <value>`, and `Authorization:` header values;
   - secrets in URL query parameters (`?token=`, `&api_key=`, ... — request
     lines in access logs);
   - private-key PEM blocks — the WHOLE multi-line block is withheld from the
     BEGIN marker through the END marker (fail closed if END never arrives);
   - `[<UUID>]` section headers, which are API keys or machine GUIDs — **except
     in `stream.conf`**, where they are kept (see "The streaming API key
     exception");
   - Unix state inventory reports aggregate file counts and sizes without
     filenames. In particular, `bearer_tokens/` filenames are live tokens and
     must not appear in inventory output.
2. **PII — on by default, `--no-obfuscate` / `-NoObfuscate` to disable:**
   - non-loopback IPv4 addresses → `ip-N` and IPv6 → `ip6-N` (stable per
     bundle; compressed, lettered, and numeric-only uncompressed forms;
     validated so timestamps, `file.c:123` refs and `::1` are left alone);
   - MAC addresses → `[MAC]`; email addresses → `[EMAIL]`;
   - this host's hostname/FQDN → `redacted-host`; the invoking user's name →
     `redacted-user`;
   - on Unix, hostnames under private suffixes (`.internal`, `.local`, `.lan`,
     `.corp`, `.intranet`, `.localdomain`) → `private-host-N`; other names are
     recognized when preseeded from the API or discovered in stream destinations.
     Arbitrary public-domain names are not generically classified as private;
   - child/mirrored node hostnames (pre-seeded from the local API before
     collection, so they pseudonymize consistently in every file) and
     `stream.conf` `destination` hosts regardless of TLD → `private-host-N`;
   - resolv.conf `search`/`domain` values → `[SEARCH-DOMAINS-WITHHELD]`
     (corporate search domains are rarely under private TLDs);
   - Windows only: the machine's own Active Directory domain (NetBIOS and DNS
     form) → `redacted-domain`. The `09-permissions` ACL captures print
     `DOMAIN\user` throughout, and an AD domain name identifies the customer.
     Replacement is by exact known value — the same approach used for the
     hostname and the invoking user — because a generic `DOMAIN\user` pattern
     cannot be distinguished from a Windows path segment such as
     `C:\Users\Public`. Built-in authorities (`BUILTIN`, `NT AUTHORITY`,
     `NT SERVICE`) are untouched. POSIX has no counterpart: `getfacl` there
     yields local account names only.

The private map is written next to the bundle (`*.pseudonym-map.tsv`) so the
**user** can decode references if support asks "what is private-host-2?" — it
is never included in the bundle itself. Unix numbered pseudonyms are capped at 4096 per category (IPv4, IPv6,
private hostnames and users). Further identities use a non-correlating placeholder.
Every discovered hostname is retained in the private map and matching index,
including names assigned `redacted-host-overflow`, so overflow names remain
recognizable in later captures. Windows uses a shared 4096-entry map.

Unix hostname discovery has a request timeout but no response-size cutoff: losing
a returned name would prevent its later obfuscation. Discovery storage, private
hostname-map size and index memory therefore scale with the returned names;
ordinary API artifacts retain their 2 MiB cap. The index is rebuilt per sanitized
file and costs memory proportional to total distinct hostname-prefix bytes.
`--no-obfuscate` skips discovery and index construction while retaining secret
redaction. Failed discovery does not provide reliable child-hostname knowledge;
generic private-suffix and destination rules still apply.

Redaction here is defense in depth, not a substitute for exclusion: files that
are pure secrets (see exclusion list) are never read at all. Files containing
NUL bytes (binary or BOM-less UTF-16 input) are withheld rather than run
through byte-unsafe line redaction. A source file whose leaf is itself a
symlink is withheld (a swapped link must not redirect collection to another
target); symlinked parent directories resolve normally. Do not extend
collection to a
directory writable by any other identity. Each run uses a newly created,
unpredictable staging directory and never reuses a pre-existing path. POSIX
staging is created under `umask 077` on POSIX and under the per-user `%TEMP%`
tree on Windows, with an unpredictable random name. Final artifacts (tarball,
zip, pseudonym map) are published with a no-overwrite move so a pre-existing
file or symlink at the target is never followed or clobbered.

**The agent itself provides no redaction anywhere** — `GET /netdata.conf` and
`netdatacli dumpconfig` print secrets verbatim. Everything must be sanitized
by these scripts.

## How to extend it (checklist for future contributors)

1. Map the new item to a real support ask (link the ticket/issue class) and
   add it to the right section table above **with its why**.
2. Use the existing helpers — `collect_cmd` / `collect_file` / `collect_api`
   (`Save-Cmd` / `Save-File` / `Save-Api` / `Save-CmdRaw` on Windows). On Unix,
   command/API execution is time-limited; regular-file reads and sanitization
   follow the admission-deadline limitation above. Helpers apply format-specific
   caps, sanitization and manifest registration. Raw SNMP evidence has its own
   explicitly unsanitized copy path. Register generated markers in the manifest.
3. Respect the cost budget: bound command execution and capture sizes; query
   metric data only with a tight window. Include sanitizer and discovery work in
   performance checks, since the admission deadline does not interrupt them.
4. If the item can contain credentials or PII of a NEW shape, extend the sanitizer
   in **both** scripts and add the pattern to the Sanitization section above.
   A COPIED file must go through `collect_file` / `Save-File` so its bytes are
   preserved; do not add a collector that reads a user file and writes it out
   itself.
5. Mirror the change in the other script (`.sh` ↔ `.ps1`) or record explicitly
   in your PR why it is platform-specific.
6. Test the redaction: add a vector to the built-in regression suite and run
   `netdata-support-bundle --selftest` (`netdata-support-bundle.ps1 -SelfTest` on Windows) — it must
   pass on GNU awk, mawk, BusyBox awk, and PowerShell. Unix CI explicitly selects
   each AWK binary and disables priority re-execution during interpreter tests,
   so invoking BusyBox sh does not silently test the system sh or system awk.
   For new collection sources also
   plant a sentinel secret in the source, run a collection, and `grep -r` the
   extracted bundle. Zero hits or it does not ship.
7. Never add anything from the "What is NEVER collected" list, and never make
   the tool write, restart, reconfigure, or otherwise mutate the system.

## Maintaining the Unix implementation

Keep one standalone distributable script. `main()` owns initialization, discovery,
the nine collection phases, summaries, manifest emission and publication. Helpers
use function-specific scratch prefixes because POSIX sh has no standard local
variables. Shared uppercase run state (plus `api_ok` and `have_timeout`) and the
`CAPTURE_RC` / `CAPTURE_BYTES` helper results are intentional outputs.

`capture_output` preserves producer exit status separately from the POSIX pipeline
status. `collect_body` shares raw-command/API finalization: a failed capture or
size overflow becomes a JSON error marker, while successful empty output is
omitted. Text commands retain their exit/duration trailer. These markers do not
add a manifest schema or guarantee that a successful producer emitted valid JSON.
The separate zstd archive pipeline checks both tar and compressor success.

The AWK record action calls ordered secret-redaction stages followed by optional
PII obfuscation. Preserve this order and the stream.conf context when editing.
Mapped hostnames use a prefix index instead of scanning the entire map for every
record. Matching preserves the existing ASCII word boundaries and chooses the
longest complete match when names overlap. All hostname/user insertion, including
preseeding, follows the shared numbering/overflow policy above. Retaining overflow
hostname identities is necessary for cross-file obfuscation.

Unix fixture tests source the script with `ND_SUPPORT_BUNDLE_SOURCE_ONLY=1`, then
call initialization and the real collectors with private synthetic paths. This
mode defines functions without running discovery, collection or staging setup.
Do not replace these fixtures with workstation collection or stub past the helper
whose behavior is being asserted. Keep the built-in `--selftest` available in the
standalone artifact and exercise full synthetic bundles in Linux CI.

Run the fixture suites on macOS or a disposable Linux environment with:

```sh
ND_SUPPORT_BUNDLE_DEMOTED=1 sh packaging/installer/netdata-support-bundle --selftest
python3 -m unittest discover -s packaging/installer/tests -p 'test_*.py' -v
```

For interpreter validation, select the shell with `SUPPORT_BUNDLE_TEST_SHELL` and
put the desired AWK executable at `awk` in a private PATH directory. The workflow
contains the supported combinations. Windows fixture extraction and PowerShell
behavior are maintained separately.

## Bundle format contract

- Schema id: `netdata-support-bundle/v2` (in `MANIFEST.json`). Bump the suffix on
  breaking layout changes; downstream ticket tooling may parse it. The
  `09-permissions/` section and the top-level `streaming_api_key_redacted` flag
  were added in tool version 1.1.0 and are purely additive. Version 2 replaces
  the listener-only network path with the process-tree socket inventory.
- Command captures are `.txt` files starting with a
  `# netdata-support-bundle v<version> | command: ... | captured: <utc>` header; on POSIX
  they also end with an `# exit: N | duration: Ns` trailer. PowerShell command
  captures carry the provenance header only (background jobs do not surface a
  meaningful process exit code).
- Copied files and API responses are sanitized without provenance headers
  (and remain parseable when they fit their cap); their
  provenance lives in `MANIFEST.json`, not in the files.
