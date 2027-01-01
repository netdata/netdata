# eBPF development plugin

`ebpf-dev.plugin` collects Linux page-cache activity (`cachestat`), directory-cache
activity (`dcstat`), file opens and closes (`fd`), mount operations (`mount`),
filesystem synchronization calls (`sync`), MD array flush requests (`mdflush`),
block request latency (`disk`), filesystem method latency (`filesystem`),
OOM victim marks (`oomkill`), VFS operations (`vfs`), System V shared-memory calls (`shm`), task lifecycle events (`process`), logical swap requests (`swap`), interrupt handler time (`softirq`, `hardirq`),
TCP and UDP activity (`socket`), and DNS queries (`dns`) through the shared Go Agent.
Each collector runs as a singleton job with its own update interval.
The `socket` job can trace [outbound TCP outcomes](#outbound-tcp-connection-outcomes),
[outbound retransmissions](#outbound-tcp-retransmissions),
[inbound TCP accept queue overflows](#tcp-accept-queue-overflows) and
[per-process activity](#per-process-socket-activity) independently.
[proc.plugin](/src/collectors/proc.plugin/README.md#host-network-protocols) provides the
host TCP and UDP counters independently. The socket job and other jobs that attach
eBPF probes require readable kernel BTF at `/sys/kernel/btf/vmlinux` and report a
startup error if it is unavailable. The shipped `ebpf-go.plugin` and `ebpf.plugin`
have their own kernel requirements.

See [operator investigations](validation-findings.md#operator-investigations) for the evidence behind
proposals we set aside and the conditions for revisiting them.

| Context | Dimensions | Unit |
| --- | --- | --- |
| `mem.oom_victims`, `app.ebpf_oom_victims`, `cgroup.oom_victims`, `systemd.service.oom_victims` | `victims` | `victims/s` |
| `mem.cachestat_ratio` | `ratio` | `%` |
| `mem.cachestat_dirties` | `dirty` | `page/s` |
| `mem.cachestat_hits` | `hit` | `hits/s` |
| `mem.cachestat_misses` | `miss` | `misses/s` |
| `filesystem.dc_hit_ratio` | `ratio` | `%` |
| `filesystem.dc_reference` | `reference`, `slow`, `miss` | `files` |
| `ebpf.dcstat_pid_ring_drops` (when the PID ring is active) | `dropped` | `events/s` |
| `ebpf.scope_capture_failures` (process and SHM with `collect_pids: true`) | `activity`, `app_identity`, per job | `events/s` |
| `filesystem.file_descriptor` | `open`, `close` | `calls/s` |
| `filesystem.file_error` (when `report_errors: true`) | `open`, `close` | `calls/s` |
| `filesystem.read_latency`, `filesystem.write_latency`, `filesystem.open_latency` | Inclusive latency bounds in microseconds, one heatmap per filesystem type | `calls/s` |
| `filesystem.sync_latency` (ext4, XFS, Btrfs, ZFS), `filesystem.getattr_latency` (NFS) | Inclusive latency bounds in microseconds, one heatmap per filesystem type | `calls/s` |
| `disk.io_request_latency` | Inclusive latency bounds in microseconds, one heatmap per disk | `requests/s` |
| `ebpf.tcp_connect_attempts` | `started` | `attempts/s` |
| `ebpf.tcp_connect_outcomes` | `established`, `refused`, `timed_out`, `unreachable`, `local_error`, `closed_pending`, `other_error` | `attempts/s` |
| `ebpf.tcp_connect_observation_loss` | `unknown_outcomes`, `omitted_details` | `attempts/s` |
| `ebpf.tcp_accept_overflows` | `grouped`, `unattributed` | `events/s` |
| `ebpf.tcp_accept_observation_errors` | `errors` | `errors/s` |
| `ebpf.tcp_retransmissions` | `grouped`, `unattributed` | `segments/s` |
| `ebpf.tcp_retransmission_tracking_loss` | `untracked` | `attempts/s` |
| `dns.questions` | `observed` | `questions/s` |
| `dns.replies` | `NOERROR`, `NXDOMAIN`, `SERVFAIL`, `REFUSED`, `other`, `unknown` | `replies/s` |
| `dns.expirations` | `expired` | `expirations/s` |
| `dns.reply_latency` | Inclusive latency bounds in microseconds | `replies/s` |
| `dns.pending_skips` | `skipped` | `questions/s` |
| `dns.socket_drops` | `dropped` | `packets/s` |
| `dns.reassembly_discards` | `discarded` | `discards/s` |
| `md.flush_requests` | `flushes`, one chart per MD array | `flushes/s` |
| `mount_points.call` | `mount`, `umount` | `calls/s` |
| `mount_points.error` | `mount`, `umount` | `calls/s` |
| `system.process_thread` | `process`, `thread` | `calls/s` |
| `system.exit` | `exited`, `released` | `calls/s` |
| `system.task_error` (when `report_errors: true`) | `failed` | `calls/s` |
| `app.ebpf_process_start`, `app.ebpf_thread_start`, `app.ebpf_task_exit`, `app.ebpf_task_released` | `calls`, per app group | `calls/s` |
| `cgroup.process_create`, `cgroup.thread_create`, `cgroup.task_exit`, `cgroup.task_close` | `calls`, per cgroup | `calls/s` |
| `systemd.service.process_create`, `systemd.service.thread_create`, `systemd.service.task_exit`, `systemd.service.task_close` | `calls`, per service | `calls/s` |
| `filesystem.vfs_calls`, `app.ebpf_vfs_calls`, `cgroup.vfs_calls`, `systemd.service.vfs_calls` | `read`, `write`, `open`, `create`, `unlink`, and `fsync` when verified at startup | `calls/s` |
| `filesystem.vfs_errors`, `app.ebpf_vfs_errors`, `cgroup.vfs_errors`, `systemd.service.vfs_errors` (when `report_errors: true`) | same operations as the calls chart | `errors/s` |
| `filesystem.vfs_io_bytes`, `app.ebpf_vfs_io_bytes`, `cgroup.vfs_io_bytes`, `systemd.service.vfs_io_bytes` | `read`, `write` | `bytes/s` |
| `system.shared_memory_calls`, `app.ebpf_shared_memory_calls`, `cgroup.shared_memory_calls`, `systemd.service.shared_memory_calls` | `get`, `at`, `dt`, `ctl` | `calls/s` |
| `mem.swapcalls` | `read`, `write` | `calls/s` |
| `app.ebpf_call_swap_readpage`, `app.ebpf_call_swap_writepage` | `calls`, per app group | `calls/s` |
| `cgroup.swap_read`, `cgroup.swap_write` | `read` and `write` respectively, per cgroup | `calls/s` |
| `systemd.service.swap_read`, `systemd.service.swap_write` | `calls`, per service | `calls/s` |
| `app.ebpf_task_error`, `cgroup.task_error`, `systemd.service.task_error` (when `report_errors: true`) | `calls`, per workload | `calls/s` |
| `system.sync_calls` | `calls`, per `syscall` | `calls/s` |
| `system.softirq_time` | `HI`, `TIMER`, `NET_TX`, `NET_RX`, `BLOCK`, `IRQ_POLL`, `TASKLET`, `SCHED`, `HRTIMER`, `RCU` | `milliseconds/s` |
| `system.hardirq_time` | `time`, one chart per IRQ source | `milliseconds/s` |

The directory-cache hit ratio covers all lookups since the job attached its probes.
The three lookup counts cover activity since the previous successful sample.
The development build compiles native probes for Linux amd64 and arm64.
Host-only dcstat and fd jobs each use a per-CPU array of counters. With
`collect_pids` enabled, each job uses a kernel ring buffer where supported
or a hash map of process counters otherwise.

On amd64 and arm64, host-only cachestat jobs use one per-CPU array. Enabling
`collect_pids` adds a hash map keyed by process ID. The direct dirty-page hooks
count every entry. The `__set_page_dirty` hook checks `page->mapping` at entry
using the running kernel's field layout. On other architectures, cachestat uses
the released CO-RE probe. On RISC-V, some kernels
reject kprobes at function entries used by ftrace. If a kprobe attachment
returns `EINVAL`, cachestat releases the first set of probes and tries the
released object's `fentry` programs on the same four functions. Both attachment methods
use the same host counters and optional per-thread map.

The fd job counts successful and failed calls. Opens are measured at the kernel's
common open helper. An `openat2` request rejected before reaching that helper,
such as one with an undersized `open_how`, contributes to neither open counter.
Closes include native and, when available, 32-bit compatibility syscalls.
The kernel can miss returns when many calls are in flight at once, for example
when many opens block on FIFOs. Both call and error rates can then be too low.
Set `report_errors: true` in the fd job to chart failed opens and closes
separately. The option defaults to false. Both settings use the same probes.

## Filesystem method latency

The `filesystem` job measures time spent inside the driver's read, write and
open methods. It also measures fsync on ext4, XFS, Btrfs and ZFS, and getattr
on NFS. A method that returns an error still contributes one observation. For
asynchronous I/O, timing ends when the method returns to its caller. NFSv3 and
NFSv4 share the `filesystem=nfs` label. An NFSv4 open handled in lookup or
create can bypass the file-open method.

Each heatmap shows completed calls per second. Its dimensions are inclusive
upper bounds in microseconds, from 2 through 8,388,608 in powers of two, followed
by `+Inf`. Two mounts of the same type share a heatmap.

The optional `filesystems` list defaults to `[ext4, xfs, btrfs, nfs, zfs]`.
At each job interval, the collector discovers the selected types in
`/proc/self/mountinfo`. The first visible mount of a type enables its driver
probes. With no selected type mounted, the job waits for discovery. It tests
actual fentry/fexit attachment when the target appears. While attached, the
probes measure calls to those methods host-wide,
including calls from other mount namespaces. After the last visible mount of
that type disappears, the job detaches its probes on the next sample.

On amd64 and arm64 the job uses fentry/fexit and BPF task storage to pair
method calls across threads and CPU migration. A driver built as a module must
expose traceable function BTF. The job logs an unavailable method, retries it
after one minute and continues to report methods it can trace. If only one NFS open callback is available,
the NFS open heatmap includes calls to that callback. Each thread retains up to
eight nested starts per method. If nesting exceeds that limit, the oldest
unmatched start is evicted. Calls in flight when tracing attaches, detaches
or the kernel replaces a tracing trampoline can be missed.

### When commits are slow but the disk looks healthy

Check which device holds the database's write-ahead log (WAL). Compare write latency on that volume and
its backing disk. A fast request after dispatch can still follow a long wait in an upper layer.

- Compare I/O pressure and `io.max` limits across the database and other writers. For systemd services,
  check `systemd.service.io_some_pressure_stall_time` if available. If the chart is missing and the
  cgroups still exist, compare changes in the `some` total in each cgroup's `io.pressure` during the
  slowdown. Low pressure alone does not rule out slow sync calls. A
  [rise in pressure](validation-findings.md#retaining-io-pressure-for-systemd-services)
  can come from another task in the same service, even on a different disk.
- Check where [IOPing](../go.d/collector/ioping/README.md) runs. A write probe on the same filesystem can
  run under a different cgroup limit.
- Check database wait events and WAL timings for the incident. A one-second sample can miss a short wait.
  A completed sync on the filesystem heatmap can belong to another application.
- Check the database's synchronization method. A synchronous write can include the filesystem sync, so
  adding the two durations can double count the same delay. The [VFS](#vfs-operations) job can count sync
  completions by workload. Those counts do not measure their duration.

See the [PostgreSQL commit experiments](validation-findings.md#slow-postgresql-commits-and-file-synchronization).

## Block request latency

The `disk` job measures the time from the first driver dispatch until the whole
request completes. A retried request contributes one observation, including the
time between attempts. Time spent in the block scheduler before the first
dispatch is outside this measurement. Requests to partitions count toward the
whole disk. The job samples each block multiqueue device visible in `/sys/block`.

The heatmap shows completed requests per second. Its dimension names are
inclusive upper bounds in microseconds, from 2 through 8,388,608 in powers of
two, followed by `+Inf`. For example, a request taking exactly 2 µs appears in
the first bucket and one taking 2.001 µs appears in the second.

The labels identify the device name, its major and minor number (`device_number`),
the kernel boot UUID (`boot_id`) and the disk sequence number (`diskseq`).
The same disk keeps its chart when the Agent or job restarts within a boot.
A kernel reboot, disk replacement or media change starts a new histogram.
The job reads the kernel's boot ID from procfs at startup.

On request-based device-mapper multipath, the upper disk can report all bytes
before it ends the original request. The job samples that disk when the block
layer ends the request. The backing disk reports its own completion separately.

The job requires Linux amd64 or arm64, the block request issue and completion
tracepoints, and a kprobe on `blk_mq_end_request`. Kernel BTF must identify
`gendisk.diskseq`, `BLK_MQ_F_STACKING` and `__RQF_FLUSH_SEQ`. These flags
distinguish stacked queues and the intermediate data stage of a cache flush.
The job reports missing features at startup.

Each completed request with a matching first dispatch contributes to one bucket.
The probe tracks up to 65,536 outstanding requests across enrolled devices. A
request already in flight at enrollment, or one whose start was evicted under
load, has no measured latency. The job reports unmatched completions in its
rate-limited log. The histogram map supports up to 4,096 device lifetimes at
once; an enrollment error fails the sample.

## MD array flush requests

The `mdflush` job counts preflush requests delivered to each Linux software RAID
array. The `device` label is the kernel array name, such as `md27`, `md_d27`, or
`md_work`. The `device_number` label records the kernel major and minor, so named
arrays such as `md_work.data` and `md_work_data` have distinct chart instances.
Requests to a partition count toward its parent array. A journaled
RAID5 array reports its requests even when the journal handles the flush itself.

A preflush asks the array to persist earlier writes. An ordinary write or a write
using only force unit access (FUA) does not request a preflush. The rate measures
arrivals, including requests Linux later rejects. If Linux splits a write and
delivers multiple pieces with the preflush flag set, each delivery counts.
Component-disk flushes and disk completion rates are separate measurements.

The job discovers arrays at each sample. A newly discovered or recreated array
starts with a fresh baseline. When no arrays exist the job waits for discovery
and holds no MD probe. With arrays present, the probe checks the flags on I/O
delivered to the MD driver on amd64 and arm64. Its counter map supports up to
4,096 arrays. Exceeding that limit makes collection fail for the job.

## OOM victims

The `oomkill` job counts each time Linux marks a task as an OOM victim.
`mem.oom_victims` includes every mark, including a task that was already
exiting when the kernel chose it to free memory. The existing proc chart
`mem.oom_kill` and its stock alert count kernel OOM kills.

Enable `collect_pids` to see which workloads contained the victims. This mode
requires BPF ring buffers. App charts also need assignments from `apps.plugin`
and a traceable `proc_tgid_stat` to verify them. The job captures the victim's
process identity and unified cgroup at the mark. The allocator that triggered
the OOM and the cgroup enforcing the memory limit can both differ from the
victim. A victim reaped before the next scan can
still contribute to a previously verified app. A victim that apps.plugin
never classified contributes to the host and any identified cgroup or service.
Several marks in one workload all count. Scoped rates can undercount if events
are lost.

Each workload keeps its chart identity if it disappears and returns. On each
activation the first successful sample publishes zero as the baseline. The next
successful sample includes all marks observed since activation, even if every
member has exited. At the default interval this is 10 seconds after the baseline.
The host chart uses the same timing when the job attaches. After the last member
exits, the job repeats its last changed total once so the Agent can store the
full interval. When a workload returns, the Agent can fill the last empty slot with
zero.

Host collection requires the `oom:mark_victim` tracepoint. Workload collection
also requires its victim task argument, which upstream Linux added in 6.9.
The job checks the running kernel's BTF. On kernels with a PID-only tracepoint,
use the default host-only job.

### Find the limit behind a victim mark

Start with the host's `mem.oom_kill` chart and check the victim charts for
affected workloads. One mark does not establish which workload drove pressure.
A child with no local cap can still run out of memory under a shared parent limit.

1. If you have access to the [system journal](../../../collectors/systemd-journal.plugin/README.md),
   look for a kernel `oom-kill:` summary from the incident. On kernels that report
   both paths, `oom_memcg` identifies the constrained cgroup and `task_memcg`
   identifies the primary victim's cgroup. Read them from the same message.
   A `global_oom` record calls for investigating node memory pressure.
2. On cgroup v2, inspect `memory.high`, `memory.max` and changes in
   `memory.events.local` along the victim's ancestor chain when available.
   An increase in `high` can indicate throttling without a kill. The victim's
   `oom_kill` can increase while an ancestor records the local `oom` events.
   Hierarchical `memory.events` totals can include descendants.
3. If the cgroup disappeared or was recreated, its current limits and counters
   cannot establish what happened earlier. Without a matching kernel record,
   keep the cause of an individual kill open. Concurrent events can share a
   chart interval.

[Observed limits and victim counts](validation-findings.md#shared-limits-and-node-wide-ooms)

## VFS operations

The `vfs` job measures Linux VFS methods at completion. Reads include
`vfs_read` and `vfs_readv`. Writes include `vfs_write` and `vfs_writev`.
Opens, creates and unlinks count traceable returns from `vfs_open`,
`vfs_create` and `vfs_unlink` on Linux amd64 or arm64. On kernels that
also expose `vfs_open_consume`, both open methods contribute to `open`.
Calls rejected during pathname lookup and calls compiled into their
caller can bypass these probes.

The `fsync` dimension counts completed whole-file and partial-range sync
requests. At startup the job issues `fsync`, `fdatasync` and a partial
`msync(MS_SYNC)` on a private memory-backed file and checks that each reaches
the range hook exactly once. If the check or sync probe is unavailable, the job
logs the reason and omits `fsync` from its calls and errors for every scope.
The five other operations and read/write throughput continue. Previously
recorded `fsync` history remains available for its retention period.

Each completion adds one call. A negative return also adds one error.
Set `report_errors: true` to publish the error chart. Throughput uses the
actual number of bytes returned by read and write methods. A 4,096-byte
request that returns 3 contributes 3 bytes. EOF and failures contribute zero.
The chart plots writes below zero. Dashboards migrating from the C plugin can
keep the `filesystem.vfs_io_bytes` context. Its native values use transferred
bytes. Replace per-operation call and error contexts with the corresponding
dimensions in the grouped charts above.

Set `collect_pids: true` to publish the same measurements for verified apps,
unified v2 cgroups and services. A blocked read appears when it returns. If the
worker moved to another cgroup while waiting, that cgroup receives the call
and its bytes. Host counters include every observed completion.

With scopes enabled, the prototype accumulates calls, errors and returned
bytes in two kernel maps. One holds up to 4,096 cgroup IDs. The other holds
up to 16,384 process images, identified by PID, original leader birth time and
exec generation. The ring carries identity observations from the classifier's
proc reads. Each observation includes a counter snapshot, so a change of app
can close the previous app's interval. A previously classified process that
exits between polls can contribute its final counters if the reader can verify
the end of its activity. App accounting starts at the opening verified proc
read for each process image. Earlier I/O can still appear in host and cgroup
totals.

The VFS reader queues up to four complete app classifications and applies
them in order. If a fifth arrives before the reader takes the queue, the
oldest pending scan is evicted. A gap can hide an ownership change. The
reader logs how many scans it missed and resumes app accounting at the
opening observation of the first retained complete scan. Earlier I/O can
still appear in the cgroup and host totals.

The collector releases a process image's counter slot after exec replaces
the image or the kernel frees the thread group's last signal reference.
A thread that continues after its leader exits can still contribute I/O.
When the running kernel's BTF supports the cgroup lifetime callback, the
collector waits until Linux frees the deleted cgroup after an RCU grace period.
This lets a concurrent migration finish accounting. Without that callback,
cgroup counts remain available and their counter slots stay occupied until
the collector detaches.

The reader settles the final counters before reusing a slot. An enrolled
app reader waits for a complete classification scan covering the end of the
image. Kernel references, a delayed scan or more simultaneous writers than
slots can delay admission. Established keys keep accumulating while a map is
full. A live process whose first counter insertion failed keeps its lifetime
slot so it can retry on later I/O. If all 16,384 lifetime slots are occupied,
a new process image can be refused even when the counter map has room.

The collector logs failed insertions and skipped lifetime probe invocations.
On preemptible kernels, a skipped release can leave an image slot occupied
until reuse of its signal address supplies another lifetime observation or
the collector detaches. The kernel reports how many callbacks it skipped
without identifying the affected images. [Debian churn measurements](validation-findings.md#reclaiming-final-vfs-counters)

## System V shared-memory calls

The `shm` job counts entries to the native `shmget`, `shmat`, `shmdt` and
`shmctl` handlers on Linux amd64 and arm64. Each call contributes once,
including calls that reach a handler and return an error. For example, an
attempt to attach an invalid segment ID contributes one `at` call. Calls
rejected before handler entry and calls through compatibility ABIs are outside
this measurement.

The host chart has four dimensions in `calls/s`. Set `collect_pids: true` to
publish the same four dimensions per application, cgroup and service. Each call
belongs to the issuing task. If one service creates a segment and another
service attaches it, their `get` and `at` counts go to their respective charts.
Application attribution requires a verified apps.plugin assignment. Cgroup and
service attribution uses the task's unified v2 cgroup at entry. Host totals
include unclassified calls. Scoped rates can undercount when the ring fills
or classification is unavailable. The [scope capture failures chart](#scope-capture-failures)
reports failed SHM activity and app identity captures.

Scoped collection needs BPF ring buffers and the kernel helper
`bpf_get_current_task_btf`. If either is unavailable, use host-only collection.
If only the `proc_tgid_stat` witness is unavailable, the scoped job still
collects host, cgroup and service activity.

## Swap requests

The `swap` job counts calls to the kernel's outer swap read and write handlers.
Each request contributes once, including requests Linux serves from zero pages or
compressed memory. A single call can cover multiple pages. For swap traffic in
KiB/s, use the separate `mem.swapio` chart from the proc collector.

The job requires a traceable outer handler in each direction. It uses kernel BTF
to select the read and write functions and locate their page or folio arguments.
The host-only job attaches two entry probes. Workload collection adds a ring
buffer and uses the same app identity checks as the process collector.

The default job collects host totals. Enable `collect_pids` for workload charts
and run the Agent and apps.plugin from the same development build. Application
charts show swap calls executed by processes with a verified app assignment.
Cgroup and service charts identify the unified v2 memory cgroup charged for the
page at the time of the request. For example, reclaim triggered by another
cgroup counts toward the group whose memory Linux reclaims. A worker that moves
and then faults those pages back in can still read memory charged to its old group.
When the running kernel's BTF cannot identify the memory charge, the job reports
the missing capability and continues collecting host and application activity.

Host totals include requests with no verified workload. Scoped rates can
undercount if the event buffer fills or a task exits before apps.plugin can
identify it. The job reports capture losses. The oomkill, process, shm, swap and vfs jobs share
the classifier sockets and can run independently with different sampling intervals.

## Process lifecycle

The `process` job counts a new task the first time the scheduler wakes it. A
thread-group leader contributes to `process` and an additional thread contributes
to `thread`. The counters include kernel-created workers. Replacing a running
program with exec adds no start.

Every task contributes once to `exited` as it exits and once to `released` when
the kernel reaches its deferred cleanup event after reaping. These events can
fall in different samples. For the current number of zombies, use the
`system.processes_state` chart from apps.plugin.

Set `report_errors: true` to count failures returned by native `clone` and
`clone3` handlers and, on amd64, `fork` and `vfork`. This requires fexit support
for those handlers. Internal syscall restarts and calls rejected before handler
entry, such as a seccomp denial, are excluded. With the default settings the
job attaches only the scheduler probes and reports host totals.

### Process activity by workload

Set `collect_pids: true` in the `process` job to add workload charts. The Go
collector publishes them. Run the Agent and apps.plugin from the same opt-in
development build so they can supply the workload names and labels. Older peers
can still collect their existing metrics; they cannot supply these assignments.
Use a single process collector per node when comparing metrics with the shipped
C process job. Both collectors publish the same scoped contexts.

| Scope | Attribution |
| --- | --- |
| Application (`app.ebpf_*`) | The app group assigned by apps.plugin to the worker. The collector verifies which process apps.plugin read, including when apps.plugin reads a host-mounted `/proc`. A process that lives entirely between two scans can contribute to the host without appearing in any app total. |
| Cgroup (`cgroup.*`) or service (`systemd.service.*`) | The worker's unified cgroup at the kernel event. The Agent supplies the discovered identity and chart labels. Two directories created successively at the same path have separate identities. Hosts with v1 or hybrid cgroups still get host and app metrics. |

The classifier brackets its process-name and command-line reads with two kernel
observations. Both must identify the same process and executable. After exec,
calls wait for a verified assignment for the new image. A child that forks and
then execs can receive its process start under its first verified app group.
New cgroup IDs can accumulate events through the next two discovery snapshots.
Once the Agent discovers a directory, its counts survive any further rounds
needed to resolve the workload name. As with other incremental charts, the
first cumulative sample establishes the rate baseline.

A start belongs to the new worker, including a child created directly in another
cgroup. A failed create belongs to the caller. A release belongs to the workload
at exit, even if a thread's app group later changes or the cgroup disappears
before reaping. Each scoped chart has one `calls` dimension in `calls/s`.
`report_errors` enables the failed-creation chart for each scope.

Scoped mode requires BPF ring buffers and task storage. App charts also require
a traceable `proc_tgid_stat` for matching the classifier's reads. The job reports
an unavailable app hook and continues with the other scopes. The Agent,
apps.plugin and ebpf-dev.plugin share the service account and its run directory
(`NETDATA_RUN_DIR`, normally `/run/netdata`). The directory must belong to root
or the service account. Only the owner and, optionally, the service's primary
group may have write permission. The collector keeps both sockets in its own
mode-0700 `ebpf-process` subdirectory. One development plugin instance owns
that directory and recovers its sockets after an unclean stop. Its scoped jobs
share the sockets. Command lines stay in apps.plugin.

If a burst fills the event ring, scoped rates can undercount. The job reports
kernel losses on the [scope capture failures chart](#scope-capture-failures).
It logs the loss, keeps verified events and discards incomplete
app assignments before accepting another scan. When apps.plugin disconnects, the job can finish
the last scan it witnessed. Events after that scan need a new verified assignment
to contribute to app totals. The job also logs skipped classifier updates. If a
cgroup appears and disappears entirely within skipped updates, its events can be
absent from scoped rates. Host counters continue to advance in the kernel.

The job keeps a verified exit assignment across the loss of other event types.
If a release itself was lost, outstanding exit assignments can become uncertain.
A subsequent release can still count toward its kernel cgroup in that case.
The development reader also limits a classification snapshot to 131,072 rows
and an app scan to 131,072 buffered observations. Each verified PID needs at
least two observations, so a scan can cover at most 65,536 PIDs, fewer when
lifecycle events share that budget. If a scan exceeds either bound, the job
reports it and discards the incomplete scan. A host that persistently exceeds
the app limit can have no app rates even when host collection is healthy.
Use `scope_target` to query a named service across cgroup recreations. Its
`cgroup_id` label distinguishes directory lifetimes within a boot.

### When a service is active but work has stopped

Check the unit journal for the main process's exit status and automatic restarts. A sampled unit state
can miss a restart. If the main process stays up, compare the service's process charts with evidence
of completed work, such as a queue's acknowledgement count or a supervisor log.

- **Starts and exits rise together.** Short-lived helpers can be completing work or retrying the same
  job. The exit count includes threads. Check the supervisor's result for each job.
- **Task creation errors rise.** With `collect_pids` and `report_errors` enabled, check
  `systemd.service.task_error`. To investigate a possible task limit, compare the `max` field in
  `pids.events` before and after the failures and check the service and ancestor `pids.max` limits.
  The [cgroup v2 PID controller](https://docs.kernel.org/6.12/admin-guide/cgroup-v2.html#pid) can
  account for events in a subtree. The chart alone cannot identify the cause.
- **The supervisor reports a missing program.** A child can start, fail to load the executable and
  exit without a task creation error. Check the executable and search path in the service environment.

See the [worker and restart experiments](validation-findings.md#short-lived-workers-and-service-restarts).

### Scope capture failures

With `collect_pids: true`, each of the `process` and `shm` jobs publishes
`ebpf.scope_capture_failures`. It reports two rates.

- `activity` counts failures to capture scoped lifecycle events or SHM calls.
  For `process`, it includes failed identity or cgroup reads, failures to save
  the exit identity for a later release, and failed ring writes, including
  deferred releases. Several failures can occur on one event, and a partial
  event can still reach the ring. For `shm`, this dimension counts failed
  writes of syscall events to the ring.
- `app_identity` counts failures to capture the observations used to verify
  apps.plugin classifications. One such failure can affect attribution for
  multiple events. The counter can stay at zero if the optional witness hook
  is inactive or if children exit between classification scans.

Both dimensions are cumulative kernel counters since probe attachment. The
chart shows their rates in events/s. For the totals, query the Agent's
Prometheus export with `source=as-collected`. Each job reads its counters
independently of ring progress. If CPU throttling delays collection, the next
successful sample includes losses accumulated during the gap.

## Mount and synchronization calls

The `mount` job counts calls to the native `mount` and `umount2` syscalls and
their negative returns. Call counts advance at entry, even while a mount is blocked.
Error counts require kernel support for BPF fexit on both native syscall wrappers.
If either hook is unavailable, the mount job reports a startup error. The charts
use the dimension names `mount` and `umount`.
The newer mount API, including `fsopen` and `move_mount`, uses different syscalls.

Enabling the `sync` job counts calls to all six native synchronization syscalls on
Linux amd64 and arm64: `sync`, `syncfs`, `msync`, `fsync`, `fdatasync` and
`sync_file_range`. Each supported syscall has one `system.sync_calls` chart,
identified by the `syscall` label. Its `calls` dimension measures entries per second.
A missing syscall is logged and has no chart. If none can attach, the job reports a
startup error. The job runs independently of the mount probes.

The developer installation includes the `system_sync_frequency` alert. It warns
when the `syscall=sync` instance records more than six calls in a minute.

## Interrupt handler time

The `softirq` and `hardirq` jobs measure elapsed time from handler entry to exit
on Linux amd64 and arm64. The Agent sums time across CPUs and divides by elapsed
wall time. For example, 40 milliseconds of handler work across two CPUs in a
10-second interval produces 4 milliseconds/s. Overlapping handlers on different
CPUs each contribute their full time. Work that interrupts a measured handler
also contributes to its elapsed time.

`softirq` reports all ten Linux software interrupt vectors, including idle ones.
`hardirq` publishes a chart for each measured source. A device chart's `irq`
label is its Linux IRQ number from `/proc/interrupts`. Its `handlers` label
lists the registered primary handlers when sysfs exposes their names. For
example, if `virtio0` and `virtio1` share IRQ 21, the `time` dimension on
the chart for `irq=21` sums both handlers and the label reads
`virtio0 + virtio1`. Standard Agent chart-label length and character limits
apply. The kernel's original list is in `/sys/kernel/irq/21/actions`.
Deferred work performed later by
an IRQ thread falls outside the measured interval. On amd64, the job also
measures architecture vectors when the kernel exposes both their entry and
exit tracepoints. For these charts the `irq` label is the vector name, such
as `local_timer`.

The hardware job tracks up to 4,096 numbered IRQs in a per-CPU map and logs
missed entries if the map fills. It checks the device inventory at every sample
and checks sysfs before releasing counters for retired IRQs. The chart follows
the IRQ number. A change to the observed device descriptor starts a new timing
baseline and updates the handler names. A device that disappears and returns
with the same number and descriptor entirely between samples can look continuous.

On arm64 systems that use pseudo-NMIs, a performance-monitor interrupt can
interrupt a device probe. If the kernel skips an exit callback and later skips
an entry for the same IRQ on the same CPU, the next duration can include time
between interrupts. See the [physical arm64 validation check](tests/kernelcoverage/README.md#interrupt-handler-timing).

## Outbound TCP connection outcomes

Enable the `socket` module in [the development plugin](#install-and-enable-on-a-development-agent).
In `/etc/netdata/ebpf-dev/socket.conf`, enable the charts and the
`network-connection-failures` Function together with one setting.

```yaml
jobs:
  - name: socket
    collect_tcp_outcomes: true
```

All four modes default to false. Enable at least one of `collect_tcp_outcomes`,
`collect_tcp_retransmissions`, `collect_tcp_accept_overflows` and `collect_pids`.
An existing PID-only job continues to collect just PID activity after an upgrade.
The default sample interval is 10 seconds. A configuration test checks the settings.
The job must start successfully to attach the probes. Outcome collection requires
kernel BTF, IPv4 and IPv6 TCP connect entry and return hooks, socket error and
close hooks, and the TCP state tracepoint. If a required hook is missing,
the entire job fails to start. Restore the previous settings and check the running job
status if an update fails.

### Read the charts

The charts count local TCP transport attempts across **all network namespaces**
on the node. This includes loopback and attempts that fail before sending a SYN.
It excludes accepts, socket restoration and errors before TCP connect entry.
An IPv4-mapped IPv6 connect counts once as IPv6.

1. Compare starts with outcomes over several samples. A connect can finish much
   later than it starts. Dividing a single interval's failures by its starts can
   give a misleading rate. Establishment says nothing about a later reset, TLS
   negotiation or application response.
2. For a rise in `refused`, check the listener or an active reject. For
   `unreachable` or `timed_out`, check the network path and peer. Only a kernel
   timeout counts as `timed_out`. A caller can abandon a pending connection
   earlier. `closed_pending` records closure before establishment without a
   classified error. It does not establish why the socket closed.
   `local_error` covers local address, port, memory and buffer allocation
   errors. `other_error` covers remaining classified errors.
3. Check observation loss and the job's collection status. At most 4,096 attempts
   can be pending at once. `unknown_outcomes` counts attempts the observer could
   not track or classify. They may have succeeded. `omitted_details` counts
   classified unsuccessful completions missing from the table. These still
   contribute to their outcome chart. Neither loss counter indicates a peer error.
   A failed counter read skips a sample. Check the plugin log for read errors.
   The job can report success while another enabled chart mode still works.
   If all chart reads fail, check the `failed` dimension of
   `netdata.plugin_data_collection_status`. The Agent can interpolate the
   rate across the missing sample when counts return.

### Investigate a recent spike

Open **Live** on the same node and select `network-connection-failures`.
Viewing the table requires a signed-in user in the same Space with sensitive
data access. It can expose addresses and workload names from other namespaces
on that node. Use `network-connections` to inspect live sockets and
`network-protocols` for host network namespace statistics.

Filter by outcome, workload and destination. A row groups completions by the
initiating cgroup ID, socket network namespace ID, observed family, destination
IP and port, and outcome. The workload is a cgroup leaf name captured at the
start when it can be verified. Use the ID to distinguish duplicate names or
identify an unresolved workload. Moving or exiting after connect does not
reattribute the row. A proxy or address rewrite may change which destination
TCP observes. The IP alone cannot identify the requested hostname or backend.

**If the sockets have closed**, check the time range of each table before
following a lead. A `closed_pending` row can still identify the initiating
workload and destination after the [overflow table](#tcp-accept-queue-overflows)
has expired. Several listeners can share the endpoint. The client row cannot
tell you which listener overflowed or why the socket closed. See the
[Debian replay](validation-findings.md#tcp-diagnosis-after-sockets-close).

Do not join the three tables on `netns`. Connection failures use the network
namespace inode number. [Retransmissions](#outbound-tcp-retransmissions)
and accept overflows use the network namespace cookie. The listener cookie
identifies an individual listening socket.

The table shows when the job last scanned the kernel maps. While connections
finish, a row's count and completion times can be out of sync for one poll.
A completion during the scan may first appear in the next sample. Refreshing
the table reads the latest sample without triggering another scan.

**Zero pending attempts can appear before the last row update.** The kernel
removes an attempt from the pending count before recording its outcome.
For exact retained counts, use a successful scan that started after all
outcome updates finished. If you just saw the pending count reach zero,
check the next scan and make sure the window still covers the workload.
Add omitted details to the sum of the row counts to reconcile classified
unsuccessful completions. Keep unknown outcomes separate.

In the Function response, `tcp_failure_coverage` reports the retained window
(`from` to `through`) and the scan interval (`scan_start` to `scan_end`) in
Unix microseconds. `scan_end` equals `through`.

- First and last completion are the extremes for each row in the window.
  A row spanning a chart spike does not prove any attempts occurred during
  that spike. The table has no historical time selector.
- The job keeps the current and previous 15-minute periods in memory, aligned
  to elapsed time since boot. After warm-up, the window covers 15 to 30 minutes.
  Disabling, replacing or restarting the job clears the window. A failed read
  or expired sample makes the table temporarily unavailable until a fresh poll.
- Each period admits the first 4,096 distinct groups. A busy workload can fill
  all slots. Existing groups keep counting. A new group can enter on a retry
  in the next period. Missing identity or destination data can also prevent a
  row. Repeated groups merge across periods, with at most 8,192 rows.
- Check the time range, sample age, tracked pending attempts and both loss
  counts even when the table is empty. An empty table means no classified
  unsuccessful completions were retained. Connections can still be pending.
  An untracked start before the window can finish within it. Unknowns are
  recorded when tracking fails and omissions at completion.

## TCP accept queue overflows

When `ip.tcp_accept_queue` reports overflows, open **Live** on the node and
select `network-tcp-accept-overflows` to find the affected listeners. Enable
tracing before the incident. The table can show a burst even if the queue
emptied between polls or the listener has since closed.

Enable the `socket` module in [the development plugin](#install-and-enable-on-a-development-agent).
In `/etc/netdata/ebpf-dev/socket.conf`, turn on the charts and the Function
together. The other socket modes can stay off.

```yaml
jobs:
  - name: socket
    collect_tcp_accept_overflows: true
```

Tracing is off by default. It adds work to incoming TCP connections even when
every connection succeeds and nobody opens the table. In six paired Debian
loopback runs on one CPU, healthy connection throughput changed by a median
of −6.72% (range −7.95% to +2.07%). These runs predate the final integration.
The cost on a physical NIC is unmeasured.
The default interval is 10 seconds. Set `update_every: 1` for faster updates
to **all** enabled socket modes. Regular collection is required, so omit
`function_only: true`.

### Interpret the counts

- **TCP accept queue overflows** counts events Linux records when a listener
  cannot take another connection. A single client can trigger several events
  through retries. Queue occupancy alone cannot tell you how often this happened.
  Add `grouped` and `unattributed` for the observed event rate. Missing listener
  identity or the 1,024-listener limit per sample can prevent attribution.
  Already admitted listeners keep counting. The next sample has fresh capacity.
- **TCP accept queue observation errors** counts failures inside the kernel
  probes, including a failed kernel counter read or mismatched entry and exit
  hooks. The number of missed events is unknown. The table warns about these
  errors until the observer restarts. If the plugin fails to read the totals
  from the BPF map, it skips the accept charts for that poll and the table
  becomes unavailable. Check the socket job status and plugin log for read
  failures.

The eBPF job observes ordinary inbound IPv4 and IPv6 TCP across local network
namespaces, including loopback. It traces new requests and child socket
creation. It does not trace the separate SYN-cookie generation helper used
by custom BPF programs. That path can increment Linux `ListenOverflows` without
appearing in these charts or raising an observation error. If the helper runs
inside a traced call, its increment can be attributed to the enclosing listener.
Use the existing
`ip.tcp_accept_queue` chart and alert for the kernel statistic in the monitored
namespace. Socket drops and SYN queue pressure are separate signals.

### Find the affected listener

Compare the latest interval and the window total. A positive total with a
zero latest count indicates an earlier burst. **Last affected sample end**
is the boundary of the interval containing the event. Filter by bound address,
port, family, workload or namespace. Wildcard binds retain the wildcard address.
A bound device appears as a numeric interface index after `%` in the address.
IPv4 traffic accepted by an IPv6 listener counts once under that listener.

The namespace and listener cookies distinguish sockets on the same port,
including `SO_REUSEPORT` siblings and replacement listeners. Workload and
cgroup information comes from the listening socket. The row shows the workload
name observed in the listener’s most recent affected interval. A missing name
or a cgroup leaf longer than 63 bytes appears as `Unresolved`. The numeric
cgroup ID is available when the probe can read it, including for long container
names. A process can pass the descriptor to another process. The row cannot tell
you which process is accepting connections now.

The table requires a signed-in user in the same Space with sensitive data
access. Details stay in memory for roughly one minute, up to 60 whole samples
and 4,096 distinct listeners. The oldest samples expire first. Churn can
shorten the window and a slow poll can widen it. Stopping the job clears it.
Check the displayed bounds, scan times, age and coverage even on an empty
table. An empty table means no grouped events were retained in that window.
A chart and a table sampled during traffic can differ at the interval boundary.

A failed detail read leaves valid chart counters available. Missing or stale
detail returns 503. A lost interval clears the window and the next sample
reports the gap. If the reader loses track of the active aggregation map,
the table stays unavailable until the reader establishes a clean interval.
Other socket modes and valid chart counters continue.

Missing kernel BTF, IPv4 or IPv6 hooks,
per-CPU counter access, socket cookies or map switching support can prevent
the entire socket job from starting. Disable this option to restore the other
modes on an unsupported kernel. See [the Debian checks](validation-findings.md#tcp-accept-queue-overflows).


## Outbound TCP retransmissions

Use `ebpf.tcp_retransmissions` to spot an increase in retries. Open **Live** on
the same node and select `network-tcp-retransmissions` to see which connecting
workloads and peers are affected, including connections that have already closed.

Enable the `socket` module in [the development plugin](#install-and-enable-on-a-development-agent).
In `/etc/netdata/ebpf-dev/socket.conf`, enable both charts and the Function with
one setting. This example uses one-second samples for live investigation.

```yaml
jobs:
  - name: socket
    collect_tcp_retransmissions: true
    update_every: 1
```

The default interval is 10 seconds. Shorter intervals increase polling for
**all** enabled socket modes, subject to the plugin's minimum interval.
The job must collect regularly, so it cannot use `function_only: true`.
Tracing runs even when nobody views the table. The kernel must support BTF,
TCP connect and lifetime hooks, the state and retransmission tracepoints,
and switching between aggregation maps. Check the running job status after
enabling the option. A missing hook prevents the whole socket job from starting.

### Read the two charts together

- **Outbound TCP retransmissions** counts segments Linux tried to retransmit
  after establishment, including local send errors. Add `grouped` and
  `unattributed` for the measured rate. Unattributed segments had no usable
  group or arrived after the sample filled its 1,024 groups. Already admitted
  groups keep counting. Every sample starts with fresh capacity.
- **Outbound TCP retransmission tracking loss** counts active opens that the
  observer could not track reliably. Up to 32,768 pending or established
  connections can be tracked at once. An untracked attempt may never establish.
  Its missing retransmission volume is unknown. The Function keeps a warning
  until the observer restarts because a missed connection may still be active.

The observer follows local active opens across all network namespaces, including
loopback. Counting starts at the kernel's established transition and can continue
during teardown after the original process exits. A Fast Open data retry after
that transition counts. Handshake retries, accepted sockets, connections opened
before attachment, TCP repair and Multipath TCP subflows are excluded. The host
namespace's `RetransSegs` in `network-protocols` has a different scope.

### Identify recent retries

Compare **latest interval** with **window**. A zero latest count alongside
a positive window total means the retries were observed earlier. The last
affected sample end gives the interval boundary, not the time of a packet.
Counts measure volume. They cannot establish a failure percentage, a failed
application request or which hop caused the retry.

- Each row identifies the connecting task's cgroup v2 ID, socket network
  namespace cookie, address family, observed peer IP and port. Link-local
  IPv6 includes the interface index. A mapped IPv4 address counts once under
  IPv6. Each sample takes the name from the first socket admitted to the
  group. The table keeps the most recent nonempty name from samples still
  in the window. Use IDs to distinguish repeated or unresolved names.
  A shared root cgroup provides no finer breakdown. Moving the task or passing
  the descriptor does not change the origin. A proxy can hide the final peer.
- The Function requires a signed-in user in the same Space with sensitive
  data access. It displays recent observations across namespaces, including
  IP addresses. The job keeps them only in memory and clears them on restart.
  It cannot reconstruct a historical chart selection.
- Check the displayed time range and coverage, even on an empty table.
  The job retains whole samples covering roughly one minute, up to 60 samples
  and 4,096 distinct groups. It drops the oldest samples first. Rapid turnover
  can shorten the window. A delayed poll can extend it. The latest complete
  sample is always included. Empty means no grouped retries were observed
  in the displayed window. Check unattributed segments and untracked opens.
- `tcp_retransmission_coverage` reports the actual window, latest interval,
  scan bounds and age in microseconds. Chart counters and the table have
  separate read times. A retry during the scan may appear one poll apart.
  The table can also contain activity before the first chart rate baseline.
  A long pause can leave gaps in the Agent's historical rates even when
  the next table sample includes every retry. Check the actual window
  before comparing the two. See [the Debian measurements](validation-findings.md#outbound-tcp-retransmissions).
  A recoverable detail read failure still allows the job to publish healthy
  chart counters. Missing or stale detail returns 503. A lost interval clears
  the retained window and the next sample reports the gap. If the reader
  cannot verify which map is active, the socket job skips that chart sample,
  stops and requires a restart.

## Per-process socket activity

Set `collect_pids: true` in the socket job to publish process activity for cgroup and systemd service
charts and the `network-connections` Function. PID collection requires
the `sock_recv_length` and `sock_send_length` tracepoints and attachable BTF functions for
splice and zero-copy receive (`sock_splice_read`, `tcp_getsockopt` and `__sys_getsockopt`).
Kernels that still provide `kernel_sendpage` can bypass TCP completion events for a
multiplexed connection, so PID collection requires the newer socket send path.
If a required hook is unavailable, the job reports the missing capability at startup.
The host TCP/UDP table is available independently through [proc.plugin](/src/collectors/proc.plugin/README.md#host-network-protocols).

Activity is grouped by the process doing the I/O, including loopback and unconnected UDP.
Asynchronous work executed by kernel workers is excluded from process counts. TCP byte counters
use the positive transfer length reported by the socket layer for sends, receives and splice.
For example, if TCP delivers bytes and `recvmsg` subsequently fails to copy the message header
to the caller, those bytes still count. Peeking at the same bytes twice counts both reads.
Socket-layer errors and reads from the socket error queue add no bytes.
For `TCP_ZEROCOPY_RECEIVE`, the job counts bytes TCP mapped or copied only when the socket
option syscall succeeds. If the kernel cannot allocate the per-task state for a zero-copy
receive, that call contributes no bytes. The TCP receive
call chart counts attributable `tcp_cleanup_rbuf` calls and can differ from the number of reads.
In `network-connections`, the eBPF columns show rates for the process associated with a connection.
Multiple connections of the same process can display the same rates.

Each socket row uses the elapsed time between successful PID samples, rounded to the nearest
whole second (at least one). After a failed scan or publication, the next successful sample
includes the intervening activity. If the job cannot verify one process, it establishes a new
baseline for that PID when it returns. Other verified processes keep their rates. The configured
`update_every` controls how often the job samples and when its shared contribution expires.

On Linux, `proc.plugin` reads the host's TCP `RetransSegs` counter from `/proc/1/net/snmp`
for the `network-protocols` Function. The retransmit timer can fire after a process passes the
socket to another process. The development plugin reports zero attributable events in the
cgroup retransmit chart and the per-PID eBPF retransmit column. The separate per-connection
kernel TCP statistics have their own source.

## DNS queries

On Linux amd64 and arm64, enabling the `dns` job charts DNS observed on the node
and supplies the installed network viewer’s `dns-queries` table. Capture covers
plain DNS on TCP and UDP port 53 in the plugin’s network namespace. A local
stub, cache or proxy can appear as an endpoint.

The questions chart counts each supported decoded request, including repeats
of a pending question. The replies chart counts each matched response once.
Its response-code groups include EDNS extended codes under `other` and use
`unknown` when the response code cannot be determined. `NOERROR` describes
the DNS response code and can accompany an empty answer. The latency heatmap
measures time from reading the first admitted request to reading its matched
reply, including error replies. The expiration chart counts admitted questions
that reached the five-second deadline without an observed reply. These questions
have no measured reply latency.

Three charts help explain gaps in these observations:

- **Socket drops** count packets the kernel dropped at the capture socket.
- **Pending skips** count new questions refused while all tracking slots were
  occupied. A repeat of a pending key uses its existing slot.
- **TCP reassembly discards** count refused out-of-order ranges, partial messages
  refused by the buffer budget, and undecoded packet tails when all stream
  directions are active. A retransmission can recover a refused range.

Each rate uses capture-lifetime counters, independent of how often the live table
is read and how many rows it can hold. The live table shows the domain, query
type, transport, IP family, server address, latency and result. An idle job
publishes an empty table and zero chart rates. Once the job owns the live feed,
a busy viewer or an exhausted shared-memory volume can delay the next live
snapshot. The node charts continue to use valid capture measurements.

The job reads packets continuously. Its `update_every` setting controls how
often it publishes the most recent 20 seconds of completed queries. The default is
10 seconds and the supported range is 1–20 seconds. If more than 20 seconds
pass between publications, a query can expire before it appears. At the maximum
interval, an ordinary scheduling delay can open such a gap. Rows disappear when
a new snapshot replaces them. Disabling the job closes capture and withdraws its feed.

Up to 512 queries can await replies. Additional queries are skipped while all
slots are occupied. An unanswered tracked query times out after five seconds.
Each snapshot holds up to 1,000 completed queries. Latency uses the time the job
reads each packet, so receive queue delays can affect it.

The job tracks standard, single-question Internet-class DNS queries. On TCP it
reassembles length-prefixed messages in each direction, including multiple messages
in one segment and messages split across segments. It records a query or reply
when the complete message is available. When the job observes a reconnect, a
repeated DNS ID and question are timed from the new request. An unanswered
request on the previous connection keeps its original five-second deadline.
A TCP reset clears the current connection when its sequence information matches
that connection. If capture gives too little information to identify the reset,
the job retains the pending questions until a reply or their normal timeout.
If capture starts midstream, decoding assumes the first observed payload begins
at a DNS message boundary.

The collector tracks up to 1,024 TCP directions and shares 2 MiB of payload
storage across partial messages and out-of-order data. Each direction can queue
up to 64 ranges within one maximum-sized DNS frame. Segments with overlapping
bytes share a range and the collector stores the shared bytes once.
After five seconds without forward progress, the collector drops the state and
treats the next payload as a new framing boundary. Closed directions give up their
slots first. When all directions are active, the reader can still decode complete
DNS messages that fit in a packet. It remembers the handshake for up to 512 such
connections for five seconds after their last matched reply. A capture gap or
exhausted buffer can cause a query to be missed or
a reply to appear as a timeout. IP fragments and IPv6 extension header chains
remain outside the capture scope.

Run one DNS producer per shared `/dev/shm` mount. On a clean development VM,
leave `dns = no` under `[ebpf programs]` in the shipped `ebpf.d.conf`. If stock
DNS has already run, disable it and use a clean VM or fresh private `/dev/shm`
mount for the native job. Stock shutdown can leave a named semaphore that the
native writer cannot safely claim. A stock producer started later can overwrite
the active snapshot. For a side-by-side comparison, give each Agent its own VM
or private `/dev/shm` mount.

If the Agent kills the plugin, Linux closes its packet socket and releases its
filter. The last shared snapshot can remain visible for twice the job interval
plus five seconds. A new native writer can reclaim a verified dead generation.
If the shared memory is locked at startup, the job tries again automatically.
The default `autodetection_retry` interval is five seconds for retryable startup failures.

### DNS Query History

To look up past DNS names and endpoints, enable recording in the development DNS job configuration:

```yaml
query_history:
  enabled: true
  retention:
    max_size: 256MB
    max_duration: 24h
```

Recording defaults off. The DNS job continues to produce its node charts and live table when recording is off.
Enabling recording writes sensitive DNS names, client addresses and ports, and resolver addresses under
`$NETDATA_LOG_DIR/ebpf-dns/node`. The time and size settings above are the defaults. The minimum size is 8 MiB
for an active journal. Retention removes a whole file when its newest DNS observation reaches the
configured age. A clock correction can advance page cursors without extending that age. Busy nodes
can exhaust the size budget sooner. The process continues enforcing retention after the DNS job stops.

In a Debian test, 40,800 UDP transactions occupied about 22 MiB of allocated journal blocks
(567 bytes per transaction). At that density, 30 minutes at 100 transactions/s needs about
97 MiB. At 1,600/s the same window needs about 1.5 GiB. Allow room for whole-file rotation
and preallocation. Names, traffic mix and event rate affect how much history fits.
[Debian DNS history measurements](validation-findings.md#opt-in-dns-query-history-on-debian-amd64)

In **Logs → DNS Query History**, choose the node and the same absolute window as the DNS chart. Group by
resolver and compare reply latency bands, then filter by query name or client. A client-first investigation
can start with the client address and incident time alone. The default columns show reply latency and
response code. Select **Answer records** and **Truncated** to see those fields for matched replies.
An unanswered row records the five-second deadline and omits the reply fields. A truncated UDP reply
and a TCP retry are separate observed transactions. A local forwarding resolver can appear as either
endpoint on different legs. The Function requires a signed-in member of the node's Space with sensitive-data access.

A full search can report **No matching DNS queries** when the current recorder covered the
entire selected interval, flushed the records, and searched all relevant files. This can also
confirm a quiet interval. An empty page or live-tail poll only means that page has no rows.

The recorder verifies its latest uninterrupted window. A capture gap, recording loss or restart
can make earlier coverage unknown. Retained replies and timeouts are still searchable, including
while recording is off. For example, after a restart you can find an earlier timeout by name.
If the search returns zero matches, the recorder cannot confirm that it observed every transaction
during that earlier interval.

New journal entries keep distinct page cursors when the node's machine ID changes. Older development
builds could leave overlapping journal timestamps across machine IDs. If a search could include those
timestamps, the Function reports that paging is unavailable. A window starting after the overlap can
still be searched. If a query sees new rows while the recorder is too busy to confirm their paging
cursors, the Function returns a retryable 503.

Packet drops, pending-limit skips, TCP reassembly discards, and history queue or storage
failures interrupt verification. A missed question can also hide its reply or its five-second
timeout. Verification resumes after the affected deadlines pass and a fresh checkpoint reaches
storage. A repeated wall-clock interval can be ambiguous across recordings.

A full history queue or a failed journal open allows capture and node charts to continue. A hard
filesystem stall, such as a guest filesystem freeze during a snapshot, can pause the entire
development eBPF plugin while it accesses the journal. In the Debian test the same plugin resumed
after thaw, reported the affected window as partial and counted fresh traffic normally.
[Storage isolation follow-up](https://github.com/netdata/netdata/issues/25302)

## Arena drop charts

The shipped `ebpf-go.plugin` defaults to `buffer` for cachestat, dcstat, fd and socket.
When a job loads an arena object, its `dropped` dimension reports failed
reservations in that job's PID event queue, in `events/s`. The development
plugin uses maps and ring buffers, so these optional contexts are absent.

| Job | Shipped arena-only context |
| --- | --- |
| cachestat | `ebpf.cachestat_arena_drops` |
| dcstat | `ebpf.dcstat_arena_drops` |
| fd | `ebpf.filedescriptor_arena_drops` |
| socket | `ebpf.socket_arena_drops` |

The development plugin keeps continuously drained rings for fd and dcstat on
kernels with ring-buffer support and keeps the native process maps for cachestat
and socket on amd64 and arm64. The [validation findings](validation-findings.md) record the
workloads, delivery and CPU measurements, and the reasons for skipping the
optional arena backends. They also cover writer recovery, DNS framing and
earlier kernel checks.

## Install and enable on a development Agent

Use a 64-bit Linux development host with kprobe support, the libelf development
files and `setcap`. On amd64 and arm64, building the opt-in plugin requires
a BPF-capable `clang` to compile the native probes. From the source checkout,
run

```sh
sudo ./netdata-installer.sh --enable-plugin-ebpf-dev
```

The root installer sets `ebpf-dev.plugin` to mode `0750`, owned by root and the
Netdata service group, with file capabilities `cap_net_raw,cap_sys_admin=ep`.
The plugin runs as the service user. The whole development executable holds both
capabilities, including when DNS is disabled. DNS uses `CAP_NET_RAW` to open a
packet socket. Stock Debian 13 requires `CAP_SYS_ADMIN` to attach these kprobes
at its default `kernel.perf_event_paranoid=3`.
[Debian kernel patch](https://sources.debian.org/patches/linux/6.12.111-1/features/all/security-perf-allow-further-restriction-of-perf_event_open.patch/)

The stock Netdata systemd unit permits both capabilities in its bounding set.
A custom unit or container must also permit both. With a custom
installation prefix, prepend that prefix to the paths below.

The stock `/usr/lib/netdata/conf.d/ebpf-dev.conf` keeps probes disabled. On the test Agent,
enable the desired collectors in `/etc/netdata/ebpf-dev.conf` and restart the Agent.

```yaml
default_run: no
modules:
  cachestat: yes
  dcstat: yes
  disk: yes
  dns: yes
  fd: yes
  filesystem: yes
  hardirq: yes
  mdflush: yes
  mount: yes
  process: yes
  shm: yes
  softirq: yes
  socket: yes  # Enable at least one collection mode in the socket job.
  swap: yes
  sync: yes
  vfs: yes
```

All jobs default to 10 seconds. Use Dynamic Configuration to change a job's
`update_every`, disable it to detach its probes, or enable it to attach a fresh set.
The configuration test checks job settings. Kernel attachment is checked when the job starts.
For comparisons with the shipped eBPF plugin, use separate test Agents or select one
producer per context so queries have a single source.

### Per-process activity

Run the writer with the Agent, apps plugin and network viewer from the same source installation.
The shared-memory readers and writer need the same libc convention for named POSIX semaphores.

The `cachestat`, `dcstat` and `fd` jobs collect host totals by default. Set
`collect_pids: true` to make their PID snapshots available to the apps and cgroups
collectors. The [socket job](#per-process-socket-activity) uses this option
to publish PID snapshots for cgroups and Network Viewer. Each job
publishes at its own `update_every` interval. Disabling PID collection in one job
withdraws its contribution while the other jobs continue publishing.

- **cachestat** counts page-cache events in a kernel map on amd64 and arm64,
  including on kernels that support ring buffers. Each tracked process has
  four cumulative counters, so a burst between samples needs no event queue.
  Once a process has a baseline, its workers contribute even if they exit
  between samples. If the map reaches 32,768 process IDs, existing entries
  keep counting. Activity from a new process is missed until it gets a slot
  and establishes a baseline. On other architectures, the released probe
  tracks up to 32,768 threads and folds verified thread activity into process
  totals at each sample.
- **dcstat** and **fd** continuously drain their own kernel rings when available.
  On kernels without ring buffers, each job samples cumulative counters for up
  to 32,768 processes and reclaims entries for confirmed exits. Both modes
  check process identities before publishing.
- **socket** uses a hash map for up to 32,768 processes. The first observation of each process
  establishes a baseline. A thread contributes to its process even if the thread exits before
  the next sample. When the map fills, new processes can start contributing once a slot opens
  and a baseline is established. Ordinary TCP sends and receives report their byte counts
  when the kernel completes each transfer, including when many threads block at once.

For fd, set `report_errors: true` to show separate error charts for apps, cgroups
and systemd services. Switching it off retires those charts when the readers see
the new mode. Call charts continue collecting. Re-enabling error reporting
resumes the same charts with their retained history.

For dcstat and fd, a failed ring reservation drops one PID event. The dcstat
job counts these failures on each CPU and publishes their sum as the
`dropped` dimension of `ebpf.dcstat_pid_ring_drops`. The chart shows events
per second across all processes. A slow lookup that misses counts as one
event. The counter starts at zero each time the probes attach.

Both jobs also skip new processes once they are tracking 32,768. Their hash-map
fallback keeps counting processes already in the map. Missing PID activity
can lower scoped counts and skew page-cache or directory-cache hit ratios
in either direction. Host activity continues during PID event loss.
To check the dcstat counter independently, compare the kernel’s attempted and
accepted reservations at drained boundaries around a controlled workload.
[Diagnostic procedure](dcstat-ring-loss.md)

The first successful PID sample creates the shared v6 segment. It holds up to
32,768 distinct processes across all four jobs. If a combined snapshot exceeds
that limit, the publisher reports the error and keeps the previous snapshot.
When jobs scan at the same time, a scan can remember up to 32,768 distinct
process IDs for which peers reported a new task identity. If it needs more,
the job skips publishing its metrics and retries at its next interval, even
when the final snapshot would fit. A cachestat scan with only PID replacements
can still remove stale rows. Host collection continues.
After a failed publication, the next successful fd sample can include calls
from more than one interval. A reader must see that sample before the next fd
publication replaces it. Apps add the recovered calls to their totals. Cgroups
and services divide the delta by the configured interval, so their reported
rate can briefly spike.

Run the developer plugin as the only PID publisher in the test VM. The shipped
Go eBPF plugin uses the same shared-memory and semaphore names. Disable its PID
publisher before starting a development run. If it leaves a semaphore behind,
the developer plugin reports the conflict and continues collecting host data.
A fresh VM provides clean shared-memory objects and isolates the reader charts
when comparing implementations.

The `cachestat`, `dcstat` and `fd` host charts continue regardless of `collect_pids`.
Newly observed and replaced tasks start with a fresh counter baseline. The v6
readers look up rows by numeric PID. A job checks each process in procfs before
publishing. If cachestat cannot verify a process, it omits that row and keeps
reporting verified processes. On amd64 and arm64, the next
sample for the same verified process includes activity since its last
successful publication. Apps and cgroups calculate the page-cache hit ratio
from the hits and misses they count in that interval. An established chart
reports 100% when it counts no accesses. If a process exits before a reader
sees its row, that process's hits and misses can be missing from the app or
cgroup counts and the corresponding ratio. Host charts count activity independently.

For page-cache counts, the first monitored cgroup that sees a PID interval
gets all of its hits, misses and dirties. Moving that PID after collection
does not transfer or repeat the interval. The next interval goes to the
cgroup where the reader first sees it. The timestamp and the previous and
current per-PID counters identify the interval, even with a writer that
keeps the timestamp fixed.

If the PID is reused after the identity check, a reader can attribute the
old row to the replacement. Jobs verify identities at their own intervals. When
one observes an exit, another job's last sample can still be visible until its
next scan or expiry. The per-thread cachestat backend can lose activity from workers
that exit between scans. Dcstat and fd attribute worker activity to the process while its
verified identity remains live.

For dcstat, the first monitored cgroup that sees a PID interval gets its
references, slow lookups and misses. The reader remembers the interval's
timestamp per PID across moves. The destination can count the next interval
it sees for that PID.

For fd, cgroups and services spread a PID's calls and errors over its collection
interval. If the PID moves while that rate is still being reported, the
destination gets the remaining polls. If two membership lists include the PID
on the same poll, the first group the reader visits gets that poll's rate.

If the writer is killed before cleanup, readers stop using its last snapshot
when it expires. A restarted writer can replace a complete generation owned
by a confirmed dead process. An interrupted initialization can leave ambiguous
objects that require a clean IPC namespace.

### Verify the installation

To inspect the installed binary at the default prefix, run

```sh
getcap /usr/libexec/netdata/plugins.d/ebpf-dev.plugin
sudo -u netdata /usr/libexec/netdata/plugins.d/ebpf-dev.plugin --version
```

Use the development option again when reinstalling. The source installer resets plugin
permissions during updates. If the binary remains in a reused prefix, set `ebpf-dev = no`
under `[plugins]` in `netdata.conf` to prevent the Agent from starting it.

### Test host and per-process collection

The [kernel workload checks](tests/kernelcoverage/README.md) exercise cachestat,
dcstat, fd, MD array flush requests, interrupt handler time and socket on a BTF-enabled host. Socket probe workloads cover per-process activity,
IPv4 and IPv6, sendfile and splice. The guide also includes kernel TLS and controlled TCP
retransmission checks. A separate check verifies the startup diagnostic on hosts without kernel BTF.

### Test host counters with an offline CPU

The host readers for cachestat, dcstat and fd sum every possible CPU's slot,
including activity recorded before a CPU went offline. To test this on an amd64
or arm64 development VM, use a kernel with at least one offline possible CPU.
Build the test from the configured development build directory and run it with
permission to create BPF maps.

```sh
cmake --build . --target ebpf-percpu-array-test
sudo ./ebpf-percpu-array-test
```

The test writes known values to every CPU slot in a private dcstat counter map
and checks the shared reader's totals. It exits with status 77 when all possible
CPUs are online.

### Test released cachestat host and thread counters

Use a disposable RISC-V or POWER VM with kernel BTF and an ext4 scratch
directory. The host test writes new pages, reads the host counter and checks
that closing the reader restores its descriptor count. Debian's
`6.12.118+deb13-riscv64` kernel exercises the fentry fallback.

For the thread test, start with the highest possible CPU offline. The test
brings it online and pins a worker there for a file write. After moving the
worker and taking that CPU offline again, it checks that the idle worker's row is identical and a
second write increments the page-cache count.

From `src/go`, set `build` to the absolute path of a completed development
build. This example uses a four-CPU guest with CPU 3 offline and ext4 at
`/var/tmp`.

```sh
CGO_ENABLED=1 CGO_CFLAGS="'-I$build/ebpf-co-re' '-I$build/libbpf/usr/include' '-I$build/libbpf/include'" \
CGO_LDFLAGS="'$build/libbpf/usr/lib/libbpf.a' -lelf -lz" \
go test -c -tags netdata_ebpf_libbpf -o "$build/cachestat.test" ./plugin/ebpf/internal/cachestat

sudo env NETDATA_EBPF_TEST_CACHESTAT_ATTACH=1 TMPDIR=/var/tmp \
    "$build/cachestat.test" -test.run '^TestReleasedHostAttachment$' -test.v
sudo env NETDATA_EBPF_TEST_OFFLINE_CPU=3 TMPDIR=/var/tmp \
    "$build/cachestat.test" -test.run '^TestReleasedThreadCountersWithOfflineCPU$' -test.v
```

### Test cleanup after a probe fails to open or attach

On an amd64 or arm64 development VM with a probeable `d_lookup`, run the
following from the configured development build directory.

```sh
cmake --build . --target ebpf-reader-cleanup-test
sudo ./ebpf-reader-cleanup-test
```

The test opens cachestat, dcstat and fd with PID collection off and on. It
simulates an out-of-memory error when opening each BPF object, before any probe
attachment. It also attaches probes to `d_lookup` and simulates a missing target
on the final attachment. After each failure, it checks the process's descriptor
count, then opens and closes the same reader successfully and checks again.
