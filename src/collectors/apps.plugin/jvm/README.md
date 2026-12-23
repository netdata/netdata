# HotSpot PerfData measurements for apps.plugin

[perfdata.c](perfdata.c) decodes **one private, immutable copy** of a HotSpot PerfData
buffer. This component has no file access, privileges, PID discovery, IPC, logging or
chart output. The installed plugin runs this decoder in a separate process. On supported
Linux x86-64 hosts, `apps.plugin` discovers eligible JVMs automatically, including after
an upgrade with no explicit setting. No JVM restart, Java agent or management port is needed.

To keep ordinary process monitoring and disable JVM collection, set this in `netdata.conf`
before upgrading or restart the Agent after changing it.

```ini
[plugin:apps]
    jvm = no
```

An explicit setting survives upgrades. On Linux AArch64 the preview is experimental and
requires `jvm = yes`. This setting cannot enable a disabled apps plugin or an unsupported host.
Review the application names exposed to chart readers before enabling collection. JAR, class
and module names can include business identifiers and may be retained and streamed with chart labels.

## Source layout

- [Discovery](discovery.c) stages [inventory](inventory.h) during the Linux process scan.
  [Identity](identity.c) determines workload ownership. [Launch parsing](launch.c) supplies display names.
- The [supervisor](supervisor.c) schedules reads. Each [broker](broker.c) checks the [source](source.c)
  and sends a descriptor to a [reader](reader.c) using the private [protocol](protocol.c).
- The [snapshot cache](snapshot.c) matches replies to reservations and expires observations.
  The [publisher](publisher.c) owns chart histories and shares a copy of the latest report with
  the [Live Function](function.c). An admitted history can outlive a cache slot.
- [JVM tests](../tests/jvm/) cover these components together and separately. The Linux stat
  integration tests remain in [test_apps_stat.c](../tests/test_apps_stat.c).

## Caller contract

The caller is an isolated reader. A process controls the file and can forge
every counter. Validate process identity, the file association and file size around
acquisition. Make a bounded copy, read the complete 32-byte prologue again from that
same open file and pass both to `jvm_perfdata_decode`. A read error, changed owner,
unlinked file, short copy or failed verification must prevent publication. Never
substitute a zero-filled header. Discard the private copy after use.

A changed prologue rejects the entire observation. This catches changes to the
declared size, modification stamp and entry count. Directory edits that leave the
prologue unchanged can escape detection. Equal prologues cannot prove atomicity
of concurrently updated counters. A new copy alone cannot prove freshness.
A stale descriptor may contain structurally valid bytes from a previous JVM.

- A successful return means the envelope was decoded. Check **each signal's state**.
  Only `JVM_SIGNAL_PRESENT` carries a measurement. Missing input, invalid values and
  unsupported mappings are distinct from a measured zero. An invalid version or
  policy field marks dependent signals invalid. Otherwise an absent field marks
  them missing and a valid but unfamiliar value marks them unsupported.
- Readings are absolute values. Counters do not include an interval or a rate.
  Keep owner generation, observation time, elapsed age and sample sequence outside
  the decoder. Never compare ticks or cumulative counts across owners.
- The optional `sun.os.hrt.ticks` counter provides progress evidence. Equal ticks
  can occur at short intervals. A frozen source can still decode successfully.
  Java 25 in the matrix lacked this timer. Missing ticks imply unknown progress,
  with independently valid signals preserved. No uptime is calculated.
- The decoder must never pass raw bytes, file names, JVM properties, arbitrary keys or diagnostic
  strings to a publisher. Standalone names come from the existing apps.plugin process scan.

## Mapping

The independent signals use the same semantics across the tested HotSpot v2 files,
including ZGC and Shenandoah. The heap and GC mappings require both a recognized
`java.property.java.vm.specification.version` and `sun.gc.policy.name`. Recognized
specification strings are `1.8`, `11`, `17`, `21` and `25`. Shape compatibility
with an untested build does not certify its behavior.

| Signal | Input | Meaning |
|---|---|---|
| Live threads | `java.threads.live` | Positive platform thread gauge, up to 2³¹−1. Excludes virtual threads. |
| Classes loaded | `java.cls.loadedClasses` plus `java.cls.sharedLoadedClasses` | Lifetime loaded class count. Both counters must exist. Shared zero is valid. |
| Estimated heap used | Four `sun.gc.generation.G.space.S.used` values | Sum in bytes. Shows changes in occupied spaces. Not exact live object size. |
| Young collections | `sun.gc.collector.0.invocations` | Cumulative events with a verified young collector name. |
| Full collections | `sun.gc.collector.1.invocations` | Cumulative events with a verified full collector name. |
| Concurrent G1 phases | `sun.gc.collector.2.invocations` | Separate cumulative phase count on qualified G1 versions. No duration or cycle count claim. |

For heap, generation 0 must declare three spaces and generation 1 one space.
Require indices 0/0, 0/1, 0/2 and 1/0 with names `eden`, `s0`, `s1` and `old`
respectively, except G1 calls the last one `space`. Reject an unexpected additional
space usage key for this estimate. A missing space does not invalidate GC counters.

For each GC slot require the corresponding constant `sun.gc.collector.N.name`.
A missing, invalid or unrecognized slot does not erase the other slots.

| Policy | Versions | Young | Full | Concurrent phases |
|---|---|---|---|---|
| `Copy:MSC` | 8, 11 | Copy | MSC | unavailable |
| `Copy:MSC` | 17, 21, 25 | Serial young collection pauses | Serial full collection pauses | unavailable |
| `ParScav:MSC` | 8, 11 | PSScavenge | PSParallelCompact | unavailable |
| `ParScav:MSC` | 17, 21, 25 | Parallel young collection pauses | Parallel full collection pauses | unavailable |
| `GarbageFirst` | 8, 11 | G1 incremental collections | G1 stop-the-world full collections | 11 only, G1 stop-the-world phases |
| `GarbageFirst` | 17, 21, 25 | G1 young collection pauses | G1 full collection pauses | G1 concurrent cycle pauses |

On 11 and 17 the third G1 counter advanced with concurrent explicit collection
without an equivalent MXBean. On 21 and 25 it matched the separate G1 Concurrent GC
bean in these trials. Never add it to the other two as a universal total.
The ZGC and Shenandoah controls qualify only the independent thread and class signals.

## Bounds

The decoder accepts little-endian v2.0 files with an accessible prologue, no reported
overflow, a 32-byte entry offset and exact traversal of the declared used region.
The input limit is 64 KiB with at most 1,024 entries. It supports the observed
8-byte-aligned records with scalar longs or terminated byte vectors. Recognized values
also require the expected units and variability. Reject duplicate selected keys,
negative readings and signed 64-bit overflow. Unselected names are never returned.

There are no allocations or loops driven by unbounded input. The index has 22 borrowed
entry pointers. Work is bounded by the size of the image and a fixed key list per entry.
Additional formats need explicit structural tests and live reference evidence.

## Private decoder and latest observations

The Linux [protocol](protocol.h) and [cache](snapshot.h) are internal components.
There is no public socket or PID or path lookup operation.

### Acquisition sequence

1. Create a cache with a unique, nonzero producer epoch scoped to this boot. Record each scan with
   an increasing revision and its boot time. Copy the host PID, birth ticks and effective UID.
   Release the apps PID and output locks before using this path. The cache uses its own mutex,
   holds no process pointers and performs no I/O under that mutex.
2. Start a new reader generation with fresh private socket pairs. Reserve with `jvm_cache_begin`
   **before lookup**. It allows one live ticket per owner. The supervisor must separately bound the
   worker count and outstanding descriptors, including workers that have timed out.
3. The broker selects and verifies the non-root target, namespace and file. Send the ticket and
   one descriptor with `jvm_send_job`. The sender keeps its descriptor. Both sides require a read-only
   regular file owned by the target with one link and a size from 32 bytes to 64 KiB. These checks
   alone cannot associate a file with a process. Only a successful `jvm_receive_job` hands the reader
   a descriptor to close. Use one job at a time per socket.
4. Sample `jvm_time_now` immediately before reading, follow the decoder contract above, close the
   received descriptor and return only the numeric result. A failed parse carries the status and
   an empty projection. A read or verification failure must fail the job.
5. Receive with the **original ticket for that socket**. Verify the source and owner again before
   calling `jvm_cache_finish` with the current time. An accepted reading is immediately visible.
   A false return can mean either a rejected ticket or a failed acquisition. Read the cache for
   current status. Use `jvm_cache_fail` with the original ticket on cancellation or broker error.
6. Send and receive are nonblocking. On `JVM_IO_AGAIN` keep the original deadline. On malformed
   traffic or peer loss, fail the outstanding work and retire the channel. Record incompatible or
   lost readers with `jvm_cache_reader`. Reconnect only with a higher generation. Shut down the cache
   before joining its users and destroy it after the last user exits.

Private Linux sequence packets use native 64-bit words. Version 1 has an 88-byte request and a
240-byte reply. A change to either layout or its meanings requires a version bump. Unexpected
rights, truncated frames and out-of-range fields fail closed. These checks bound a compromised
decoder's input to the cache. Neither endpoint can establish that a plausible number is truthful.

### Reading a view

- Supply a reusable `JVM_VIEW` per reader. Inspect only the first `count` rows. The cache has at most
  64 slots, one ticket and the latest accepted result per slot. There is no result queue. Scans
  compare at most 64 owners against 64 slots. Views copy in linear time. Neither returns internal
  pointers. The cache size is an internal limit, separate from the worker and chart budgets.
- A complete scan supplies candidates in admission order. The scanner can rotate that selection
  under load. Count deliberately unselected candidates in `deferred`. The view's `capacity_loss`
  includes these and candidates that did not fit. Only a fresh `membership_complete` view can prove
  departure by absence from the view. A clipped window needs independent evidence from the PID scan.
- Mark incomplete discovery as partial and record any known omissions in `omitted`. Omission forces
  partial authority. Known capacity losses still belong in `deferred` during a partial scan.
  Partial and failed scans retain owners. A conflicting sighting during a partial scan cannot take
  over a PID. A complete scan can replace the owner of a reused PID. The new owner starts with
  no sample or timer baseline. A complete empty inventory clears the cache.
- Losing confirmation or the reader invalidates the sample. The same applies when the primary
  service or container key changes, appears or disappears, even in a partial scan. Display label
  changes alone preserve pending reads. Invalidation preserves the last attempt status if no read
  is pending. Otherwise it cancels the pending read, records `JVM_CANCELLED` and clears any prior
  decode error. Reconfirmation requires a fresh read for publication.
- A nonzero `sequence` identifies the last successful read. Check `eligible` and each signal state,
  deduplicate per owner and producer, and recheck delayed output with `jvm_cache_current`.
  Completion order can differ from request order. An error keeps historical read details available
  for diagnostics without making them publishable. Never send zeros for missing values.
- Use `observed.wall_us` for chart placement. Both inventory and ticket expire after 1.5 collection
  intervals on Linux `CLOCK_BOOTTIME`, including suspend. Age runs from before lookup. Reject
  observations outside the dispatch-to-receipt window, regressing observations and wall versus
  boot elapsed differences above 10 ms per segment. Leave gaps on clock steps.
- Timer progress is independent of acquisition age. The first reading or an absent timer gives
  unknown progress. Equal ticks are ambiguous until unchanged for 1.5 intervals, then suppress
  publication as stalled. The publisher keeps the timer baseline with each admitted history through
  cache rotation. A replacement process starts with its own baseline. Regressions fail. Advancing
  ticks restore eligibility. Java 25 can supply fresh measurements without a progress claim.

## Linux activation and acquisition

The Agent exports the effective boolean as `NETDATA_APPS_JVM` before starting its plugin
spawn server. An older plugin without JVM support ignores this environment setting.
A new plugin launched without the setting stays off. Upgrade the Agent and apps package
together. Passing an unknown command option would terminate older versions during a downgrade.

At startup the plugin checks the setting, host prefix, build architecture and syscall
definitions. It probes `close_range` and seccomp action availability once. If a check fails,
there is no publisher, Function registration, JVM lookup or worker startup. Restart the
Agent to repeat these checks after a platform change. A missing or incompatible reader
is recoverable and follows the worker retry policy below.

With the preview enabled, the existing process scan waits for the first non-root Java
candidate before starting the supervisor and publisher. The local Function handler is
ready at startup. The publisher advertises it to the Agent with the first host charts,
even if the JVM has no readable PerfData. Root-only hosts stay quiet.

After the last candidate leaves, a fresh complete scan starts a 30-second grace period.
A returning candidate cancels it. Only a fresh complete empty scan at or after the deadline
can end it. Individual workload charts still follow their own ownership rules. On confirmed
absence the supervisor stops both worker pairs without counting a failure. The publisher
marks active host charts obsolete and sends `FUNCTION_DEL` in the same bounded write.
A failed write leaves the transition pending for the next scan. The threads retain the history
budget and failure totals for the next JVM. The Agent keeps prior samples under normal retention.

The explicit `apps-jvm-acquisition-test` target adds an aggregate [observer](../tests/jvm/observe.c)
on stderr. Set `NETDATA_APPS_JVM=yes` for this test and use only disposable workloads and an
isolated `NETDATA_RUN_DIR`. This test binary allows an uninstalled sibling. Never install it.

### Discovery and admission

The [scan hooks](discovery.c) inspect the original kernel command name during the ordinary Linux
PID pass. Only updated non-root processes named `java` are candidates. Stopped processes remain
candidates. Zombies and dead processes no longer count, even before the parent reaps them.
A display name derived from an application directory is irrelevant. Count root exclusions separately.
A failed PID read makes discovery partial unless the kernel confirms the PID has exited.
Incomplete directory enumeration always makes discovery partial. A process using another launcher
name can be missed. A process named java can lack a readable source.

The scan retains a bounded window in host PID order after the last complete pass's cursor.
The cursor advances on capacity loss. A partial pass cannot evict an existing owner.
Track current owners separately while enumerating so a late scan failure can still confirm them.
Stage the parent generation, same-cgroup and Docker init hints under the PID lock. These hints
cannot establish a stable service identity on their own. Handoff follows release of the PID and
output locks. A stalled output stream can delay the next inventory. It cannot extend the age of
the last scan or prevent an outstanding job from timing out.

### Source association

The [broker](source.c) takes no caller path. It pins the target proc directory and checks birth
ticks, command name, all four UIDs and the first and last entries of NSpid. It looks for a unique
writable shared mapping of an inner-PID file in an hsperfdata directory. The mapping supplies a
single directory basename, device, inode and length. It never supplies a path to open.

Follow the kernel task-root link and pin tmp, the directory and the file one component at a
time without following symlinks. Require an owner-matched directory without group or other
write access. Require one link, private mode, a regular file, a matching owner, device, inode
and length. Reopen the checked pin for reading. Repeat the checks against the pinned task after
decoding and compare the file identity before accepting the result.

If the device or inode in `/proc/PID/maps` differs from the pinned file, Live reports
`Ambiguous source`. Btrfs subvolumes and overlayfs on older kernels can expose different
device IDs. An inode number alone cannot identify the mapped file across filesystems.

This avoids listing tmp even when it contains thousands of unrelated entries. The maps budget is
2 MiB per pass with a 16 KiB record buffer. Exhaustion, absent mappings, denied access and
ambiguous sources have separate outcomes. Truncated, renamed or inaccessible mappings may prevent
collection. A mapped file is stronger association evidence than a filename. It cannot attest to
the runtime, the contents, an atomic read or changes that happen entirely between checks.

### Isolation and recovery

The [supervisor](supervisor.c) runs in apps.plugin. Its two independent pairs each contain a
[forked broker](broker.c) with the existing access profile and an [exec'd decoder](reader.c)
from the same executable directory. Only the supervisor can issue a job to a broker. The broker
has a separate private socket to its decoder. The decoder receives no broker control endpoint.
The control path has one outstanding job per pair and one replaceable inventory. No worker opens
a listener. Publication and cached queries do not initiate work.

The decoder starts with the real non-root user and group, no capabilities, an empty environment,
no-new-privileges and one socket. A root-effective launcher clears supplementary groups. A launcher
with only proc access capabilities cannot clear those groups. Before receiving a descriptor the
reader installs a syscall filter that permits descriptor reads, descriptor-only metadata checks,
private message exchange, timing and termination. It cannot open paths, connect, execute a program
or create a child. With the channel at fd 3, a hard open-file limit of one lets the kernel allocate
only fd 0 for an incoming file. A decoder retaining that file cannot receive another. The executable itself must come from a trusted installation. A privileged reader is never
required. Do not assign the reader capabilities or setuid bits.

The production launcher checks the installed reader after dropping privileges. It walks the
absolute path through root-owned directories without symlinks or group or other write access.
The ordinary executable must also be root-owned, without set-ID bits or file capabilities.
Execute the verified descriptor directly. Recheck on each launch so repairing the package
allows the next attempt to recover.

The preview requires local procfs, nonzero real UID and GID, ordinary child reaping,
Linux `close_range`, `execveat` and seccomp filters. Only Linux x86-64 has completed
default-on trials. A configured host prefix disables acquisition even with `jvm = yes`.
Containerized Agent deployments need separate qualification.

An idle reader can resume its wait after a stop and continue. A file unlinked or truncated
during transfer or a short read fails that observation. The same reader can handle the next job.

Allow one second to start and 350 ms per job. On error or timeout, retire the pair, reap both
direct children before reuse and retry with 100 ms to 5 s backoff. Losing every pair invalidates
the reader generation. A fresh handshake can recover without restarting apps.plugin. Parent
death terminates children. A task in uninterruptible filesystem sleep can delay actual exit.
It keeps both its worker slot and the owner's reservation until reaped, even across cache eviction.
Shutdown limits the final reap wait to approximately 100 ms.

The reader chart samples the state once per discovery interval. Live can show a change
before the next chart sample. The host chart `jvm.reader_failures` shows cumulative counts since
apps.plugin started, including failures followed by recovery between samples.
The supervisor records one cause when it retires a pair, before stopping either child.
A deadline takes precedence even if a response is queued. Other launch and handshake
failures count as startup failures. After the handshake, a reaped worker or an unexpectedly
closed channel indicates loss of the broker or decoder. This does not identify a crash
or its cause. A malformed or mismatched reply and a local communication failure have
separate outcomes. An orderly shutdown and reaping a pair after retirement add no failures.

An unreadable source, a valid response reporting malformed PerfData or a sample rejected
by the cache can leave a measurement gap without replacing the pair. Check the Read field
in the live table for the last attempt on a confirmed JVM. An idle worker exit has no
associated JVM read. The reader can remain Online while the other pair recovers.

## Standalone application names

For a standalone JVM, [the launcher parser](launch.c) uses the existing Linux command-line read
before apps.plugin replaces NUL separators with spaces. It accepts a JAR stem such as `orders-api`,
a simple class such as `OrdersServer`, or a module such as `shop.orders`. The output is limited
to 63 ASCII letters, digits, dots, underscores or hyphens and starts with a letter or digit.
Parsing stops at the launch target. Unknown options, argument files before the target, incomplete
reads and generic names such as `Main` or `app.jar` fall back to the existing display.
Module launches and options with a separate operand introduced after Java 8 require a compatible
version from the existing PerfData sample. Otherwise the older launcher might skip an option and
run its apparent operand as the main class.

After parsing a new hint, the collector rechecks the PID, start ticks and command name in procfs.
Only a confirmed non-root Java candidate can keep the hint. A change of process owner invalidates it.
Service and Docker roles retain their existing provider labels even if enrichment has not arrived.
A missing cgroup read cannot establish a standalone role. No extra scan, JAR, manifest, argument
file, property or environment lookup is needed. The decoder does not read the Java command.

The optional `jvm_name` label is visible to chart readers and can be retained or streamed.
An application-chosen name may contain a private identifier. The hint can be ambiguous, including
when environment options change how the launcher interprets its arguments. It never selects
a history. Replicas and new standalone processes still have independent `jvm_id` values.

## History and publication

[Identity](identity.c) uses a direct systemd service in the host system slice or a full Docker
ID with namespace PID 1 evidence, including a same-scope docker-init parent. Other processes
require three consecutive sightings and use boot ID, PID, birth ticks and effective UID.
An identity never depends on display labels. Late labels update an admitted history in place.
A failed read leaves a gap. A competing claim blocks transfer even when that claimant is
unreadable. An existing owner continues under its verified key. When a complete scan
confirms a different primary service or container for that process, release the old key
and require a new observation before publishing under the new key. Incomplete evidence
cannot transfer ownership. Process histories stay with the process. A competing or clipped
candidate without an assigned history can start a separate process history after three
sightings. When a complete scan exceeds the read window, the publisher checks the scan revision,
birth ticks and UID recorded for each chart owner in the PID table. A live owner outside the window
keeps its slot. A confirmed departure can release a slot even while more than 64 JVMs are running.
Partial and expired scans cannot retire histories by absence.

The [publisher](publisher.c) wakes independently on inventory and reader events. It owns
at most 64 active histories and admits up to 128 distinct keys per rolling hour within this plugin run.
Readmitting a retired key refreshes its place in the window. Samples for an active key do not.
The newest eligible observation supplies the timestamp for every timed END in its block.
Each active history retains the last emitted timestamp across cache rotation. A new reading
must be strictly later. Repeated wakes for the same reading leave its Live status unchanged.
Acquire the existing stdout lock opportunistically, check the scan and ticket again, and send
one complete block only when the Linux pipe is writable. Each block fits in PIPE_BUF.
Allow one 10 ms retry for lock contention per publisher turn. Count samples and summaries lost
to sustained contention or pipe pressure. Never resend a dropped sample. Summary counts include observed
candidates only. Discovery loss and capacity omissions are separate from unreadable sources.

The chart start time uses Linux birth ticks expressed in seconds since boot. Storing the full
Unix epoch as a gauge loses enough precision to hide nearby restarts. The [JVM table](function.c)
also exposes calendar time in milliseconds. GC counters use the Agent's incremental algorithm.
A gap or restart can still give an inaccurate rate, including a spurious increase on a higher
replacement. The table shows Baseline when any counter in the current update was published
for the first time for this process. A skipped counter retains its own prior state.
No collector-side reset or time adjustment is applied.

The Function uses the same access mask as `processes`. It copies a bounded report and formats
it outside the output lock. Only the serialized response needs that lock. Requests never access
process files or trigger work. See the [integration source](../metadata.yaml) for operator guidance.

The default view sorts by estimated heap use. Heap and live platform threads come from the last
eligible PerfData sample. The confirmed scan takes RSS and start time from the same Linux
`/proc/PID/stat` record. This estimate can differ from the `VmRSS` reading in the Processes
view, which comes from `/proc/PID/status`. RSS can remain available when the JVM has no
readable PerfData. Both sources expire independently at query time.
Missing measurements are JSON null. Bars compare the displayed readings with the maximum in
each column across the response, independent of configured memory limits.

Resolve cells with `columns[key].index`. The numeric fields are `HeapUsed`, `RSS` (both in bytes)
and `LiveThreads`. The original `Heap` and `Threads` keys still describe availability. Open a row
to inspect those details, the candidate ID, admission, read outcome, progress and rate baseline.
A candidate ID can exist before a history is admitted. Workload prefers service, container, image
and then standalone name. The final fallback uses the host PID for display only.

On supported dashboards, open a row and choose **View charts**. The drawer uses the source
node and the exact `jvm_id` from the row. Workload is the display title. The hidden
`ChartContexts` cell lists only contexts already published for the confirmed owner.
A temporary PerfData read failure leaves previously published history accessible.
An unconfirmed row or an unpublished candidate has no chart action. A stable service or
container history can span restarts. Look for changes in the process start time chart.
On older dashboards, filter the runtime charts by the row's ID using the `jvm_id` label.

## Verification

Run the following on an isolated Linux amd64 development host from the repository root.
Use an existing CMake build with Linux targets enabled. The native tests need no JVM.
The Linux topology workflow runs the five assertion binaries unprivileged. The acquisition
observer is a separate diagnostic tool. The workflow also stages the plugin-apps component
and runs [installed.py](../tests/jvm/installed.py) with a JDK. It matches a HotSpot process's
start time to a nonzero heap sample under the same chart key. The plugin and reader run
without file capabilities or setuid bits, from a root-owned directory.

Check the default through an installed Agent as well. Start a non-root HotSpot workload
and leave `jvm` unset. Confirm a heap sample and the JVM entry in Live. Restart the Agent
with `jvm = no` and verify that only ordinary process monitoring remains. Repeat with
`-s` pointing to a nonexistent directory, first with `jvm` unset and then with `jvm = yes`.
The Agent logs the invalid prefix and falls back to local paths for process monitoring.
Both prefix runs must keep JVM charts, the Function and workers absent.

```bash
cmake --build build --target apps-jvm-perfdata-test apps-jvm-snapshot-test
build/apps-jvm-perfdata-test
build/apps-jvm-snapshot-test
# With apps.plugin enabled in CMake, as a non-root user
cmake --build build --target apps-jvm-source-test apps-jvm-discovery-test apps-jvm-acquisition-test
build/apps-jvm-discovery-test
build/apps-jvm-source-test
cmake --build build --target apps-jvm-publication-test
timeout 15 build/apps-jvm-publication-test
apps=src/collectors/apps.plugin
out=$(mktemp -d)
sources=("$apps/jvm/perfdata.c" "$apps/tests/jvm/perfdata.c")
clang-19 -O1 -g -std=c11 -fsanitize=address,undefined -fno-sanitize-recover=all \
    "${sources[@]}" -o "$out/check"
"$out/check"
clang-19 -O1 -g -std=c11 -DJVM_PERFDATA_FUZZ -fsanitize=fuzzer,address,undefined \
    -fno-sanitize-recover=all "${sources[@]}" -o "$out/fuzz"
"$out/fuzz" -runs=200000 -max_len=65536 -seed=54647
```

For live validation, preload the image digests listed in [matrix.py](../tests/jvm/matrix.py).
Run `python3 -B src/collectors/apps.plugin/tests/jvm/matrix.py` with Docker,
Python 3.10+ and GCC with static libc. The runner compiles the reference with the
pinned builder and starts network-isolated, ephemeral containers without pulling images.
It prints numeric summaries only. Never feed an actual application's file to these tests.

Each pair runs two JVMs in sequence. Both allocate 32 MiB plus 256 MiB of temporary
arrays. One retains the 32 MiB through a requested collection and the other drops it.
Compare the middle median to the higher of the baseline and release medians. Check the
estimate and the MXBean independently. Require a rise above 20 MiB when retained and
an absolute change below 10 MiB when discarded on all 20 supported pairs. The six other
pairs must have no heap estimate or GC readings. Java references bracket every measured
copy. A heap reading can move during the bracket. Use the lower middle reading
and higher baseline and release readings for the lower bound on the rise, and
the opposite endpoints for the upper bound. Both bounds must pass.
Also verify the five-thread increase and release, class counts, named GC events,
idle intervals, stop/resume and distinct files across replacement.

The live test pauses only its own child. The controlled JVM requests collections and
exposes reference readings for comparison. No such intervention belongs in collection.
