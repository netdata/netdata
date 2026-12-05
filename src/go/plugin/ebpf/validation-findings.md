# eBPF collector validation findings

Use this record when evaluating changes to `ebpf-dev.plugin`. The December 2026 tests support keeping continuously drained rings for per-PID fd and dcstat on kernels with ring-buffer support, and native process maps for cachestat and socket. A nearly correct hit ratio can hide severe event loss. Check the underlying counts before comparing CPU.

The [kernel coverage matrix and runnable workloads](tests/kernelcoverage/README.md) cover supported kernels and expected attachment failures. Add new measurements here with the tested revision, kernel and architecture, workload, independent reference, result and limits. When a fix lands, keep the failing baseline and identify the revision that changed the result.

## PID transport under bursts

The December 4–5 backend comparisons used 16-vCPU Debian 13 amd64 guests on Linux 6.12.111. The installed Agent ran either the development plugin or the shipped `ebpf-go.plugin`. The shipped loader selected its per-CPU hash on Debian even with arena requested. Both measured arms therefore saw `ID=ubuntu` in a private mount namespace on the same Debian kernel and userspace. Each run verified the actual map types and hook targets. This comparison exercised the shipped arena implementation explicitly.

The shipped arena queues 1,024 records and drains on the PID snapshot, every two seconds in these tests. The native fd/dcstat reader drains its 1 MiB ring continuously. At 24 bytes per reservation, the ring holds 43,690 events. In an earlier three-round test, compacting the record increased capacity from 18,724 to 43,690 in the same ring. Reported loss below is the shortfall in **worker events published to the v6 shared-memory PID rows**. Kernel reservation loss covers all processes in the guest. [Ring record size change](https://github.com/netdata/netdata/pull/25128)

### File descriptors

Revision `fb939409d4`. In each of eight matched pairs per cohort, each worker performed 60,000 successful open/close pairs on `/dev/null`. Opens and closes each count as one call. Workers were pinned to separate CPUs, had verified PID baselines, and started together. Burst starts alternated between phases of the publication interval. CPU figures are medians in process CPU seconds per million completed worker calls over the same 13-second work-and-drain window.

| Workers | Backend | Published / expected calls | Worker loss | Worker CPU s/M | Collector CPU s/M |
|--------:|---------|---------------------------:|------------:|---------------:|------------------:|
| 14 | Native ring | 13,424,086 / 13,440,000 | 0.118% | 7.713 | 0.577 |
| 14 | Shipped arena | 7,141 / 13,440,000 | 99.947% | 3.891 | 0.0046 |
| 15 | Native ring | 14,328,707 / 14,400,000 | 0.495% | 8.541 | 0.477 |
| 15 | Shipped arena | 7,163 / 14,400,000 | 99.950% | 3.978 | 0.0040 |

The ring lost events in two of eight 14-worker bursts and three of eight 15-worker bursts. Its missing worker records accounted for the entire measured ring reservation deficit in each burst. Neither return probe reported misses. The arena consumed less CPU while delivering far fewer records. Keep the native ring and its existing cumulative PID-map fallback on ringless kernels.

Two controls show where the loss occurred:

- **One worker, host-only versus PID collection.** Six matched blocks on two vCPUs each issued 180,000 opens and 180,000 closes in six seconds. Steady traffic issued 600 pairs every 20 ms. Bursty traffic issued 60,000 pairs every two seconds. All 12 PID runs agreed with the worker and cgroup totals. Integrating the app charts differed by at most 0.008 calls per action. Median worker/collector CPU seconds per million calls rose from 2.803/0.046 to 7.045/3.530 for steady traffic and from 2.601/0.039 to 9.240/3.317 for bursts. Collector CPU included a 12.5-second work-and-drain window.
- **Concurrency ramp.** An earlier ramp saw no loss through 13 workers. At 14 workers, one of three bursts lost 60,712 events. The workers completed 840,000 opens and 840,000 closes. The PID rows and cgroup charts counted 809,644 of each, and the app chart integrals were 809,644.04 and 809,643.96. At 15 workers one of five bursts lost 26,143 events. Both affected runs sampled the ring with only 16 bytes free. Two longer 15-worker runs and three 24-worker runs on the same 16 vCPUs were lossless. Worker count or mean rate alone did not predict overflow.

### Directory-cache lookups

Revision `2f44b18a70`. First, four pinned workers each issued 256 paced operations per test case. A warmed relative `fstatat` produced one reference. An `unlinkat` of a fresh absent name produced one slow lookup and one miss. A `mkdirat` on an existing directory produced one slow hit. With three warmed stats per absent unlink, both the per-CPU kernel counters and the published PID rows reported **192 references, 64 slow lookups and 64 misses per worker**. A slow miss consumes one queue record. The resulting dcstat hit ratio was 66⅔%, calculated as `100 × (references − misses) / references`.

Eight matched pairs per cohort repeated that mix without pacing, 120,000 calls per worker. Half started 120 ms after publication, half at 1,970 ms. CPU uses a seven-second work-and-drain window. Ratio errors use summed counters before integer chart rounding and are expressed in percentage points. A PID burst with zero published references has no measurable ratio.

| Workers | Backend | Published / expected events | Pooled ratio error | Worst PID ratio error | PID bursts without a ratio | Worker CPU s/M | Collector CPU s/M |
|--------:|---------|----------------------------:|-------------------:|---------------------:|---------------------------:|---------------:|------------------:|
| 4 | Native ring | 3,840,000 / 3,840,000 | 0 | 0 | 0 / 32 | 4.786 | 1.145 |
| 4 | Shipped arena | 8,168 / 3,840,000 | +0.065 | 0.667 | 0 / 32 | 2.684 | 0.0100 |
| 14 | Native ring | 13,439,997 / 13,440,000 | +0.000017 | 0.00111 | 0 / 112 | 7.992 | 0.475 |
| 14 | Shipped arena | 8,116 / 13,440,000 | +0.524 | 4.762 | 7 / 112 | 3.261 | 0.0026 |
| 15 | Native ring | 14,400,000 / 14,400,000 | 0 | 0 | 0 / 120 | 8.842 | 0.373 |
| 15 | Shipped arena | 8,168 / 14,400,000 | +0.412 | 3.333 | 3 / 120 | 3.337 | 0.0025 |

The ring missed one reference and two slow misses in a single 14-worker burst, exactly matching the kernel reservation deficit. The arena published only 24,452 of 31.68 million worker events. Its drop counter reconciled with attempted minus accepted reservations in every trial. Sampling a small part of the interleaved mix was enough to keep its pooled ratio within 0.524 points of the target.

### Page-cache accesses from short-lived threads

Revision `2f44b18a70`, Debian 13.8 amd64, Linux 6.12.111. One persistent process opened independent file descriptions on a warmed ext4 file. Each new reader thread used a separate CPU and verified one byte per `pread` from its own pages. Establish the parent's baseline and verify a positive marker before measuring. A separate PID-filtered probe on `folio_mark_accessed` counted leader and reader events independently.

At **each** thread count below, the readers generated 120,000 access events and the leader generated zero. All 30 reader threads across the five PID trials exited between two actual scans. The parent map and the next published row counted all 600,000 accesses exactly once, with zero hits in the following idle interval. In the separate CPU runs the independent probe was detached. Each of ten matched pairs per thread count ran 600,000 reads per mode, rotating concurrency and alternating which mode ran first. All 50 PID runs counted every read in the parent map (30 million total).

| Threads | Host-only worker CPU, ns/read | Per-PID worker CPU, ns/read | Median paired increase |
|--------:|-----------------------------:|---------------------------:|-----------------------:|
| 1 | 1,142 | 1,303 | +128 ns (+11.3%) |
| 2 | 1,162 | 1,280 | +140 ns (+12.9%) |
| 4 | 1,169 | 1,368 | +202 ns (+17.2%) |
| 8 | 1,330 | 1,522 | +216 ns (+16.1%) |
| 15 | 1,443 | 1,545 | +151 ns (+11.9%) |

Worker CPU includes thread creation through join. At 15 threads, all 15 readers’ work intervals overlapped in every trial, but individual paired differences ranged from −245 to +590 ns/read on nested KVM. These results establish attribution and guest CPU cost. Physical-core contention at that concurrency remains unmeasured.

An earlier single-process cachestat test attached the released ring and the native process map to the same access hook. For 500,000 warmed reads, draining the released ring once per second delivered 18,724 of 500,198 observed events. A 100 ms drain delivered 150,301 of 500,208. Continuous drainage with a minimal C callback delivered 500,199 of 500,199. Use actual kernel hook counts when calibrating a new workload. [Earlier cachestat transport test](https://github.com/netdata/netdata/pull/25127)

**Transport decision.** Keep native process maps for cachestat and socket. They aggregate in the kernel and do not need a queue entry for every operation. We skipped further arena comparisons for those two jobs after the fd and dcstat results. Their arena loss rates remain unmeasured. Revisit transport if a representative deployment shows map exhaustion, contention or excessive CPU. Continuous loss reporting for the native dcstat ring is a separate question.

## Recovery, framing and configuration

| Check | Workload and independent reference | Finding |
|-------|------------------------------------|---------|
| FD writer restart, Debian amd64, `2e21f4c596` | Kill the writer, keep its shared memory and semaphore in place, keep the worker, app and cgroup alive, then issue 42 opens after restart. Run once with an idle old row and once with a still-fresh seven-open row. | The replacement published 42 in both runs. Cgroups counted 42. Apps integrated to 41.999996 and 42, respectively. Neither replayed the old row. |
| Competing PID writers, Linux arm64, `2e21f4c596` | Race two processes immediately after writer exit and again after verifying the lock is free. Read the winning writer's fresh snapshots and check exclusion of the loser. | Both immediate attempts got `EWOULDBLOCK` in 199/200 trials. Once the lock was free there was exactly one immediate winner in 200/200. Two managed fd jobs recovered on the next two-second collection after both initially failed. The regression test now covers both cases. [PID writer tests](https://github.com/netdata/netdata/pull/25228) |
| DNS writer startup, Linux arm64, `2e21f4c596` | Keep the old DNS shared memory and semaphore, hold the writer lock through a startup attempt, then query the same running viewer while generating uniquely identifiable DNS traffic. | Two stock runs gave no fresh row within 65 seconds of release. With a five-second startup retry and ten-second publication, a fresh row appeared at 10.96 s. The default in the fix produced fresh rows at 10.93 and 10.95 s without manual restart. [DNS retry fix](https://github.com/netdata/netdata/pull/25231) |
| DNS over TCP, Debian amd64, `424f6e4836` | Compare client-validated replies, packet capture and `dns-queries` on persistent connections. The six large 3,437-byte frames each arrived in three segments (1,448 + 1,448 + 541 bytes), followed by a small reply on the same stream. | The baseline reported all six large replies as timeouts. All 20 small replies were OK, including all six follow-ups. No rows were missing. With bounded reassembly at `545a3af2cc`, all 26 returned OK. [DNS reassembly fix](https://github.com/netdata/netdata/pull/25234) |
| Sync probe cost, Debian amd64, `2b20c9f62a` | Twelve balanced blocks per mode: disabled, sync-only, and all six probes. Alternate fsync and fdatasync on clean tmpfs (800,000 calls) and a dedicated virtual ext4 disk (192 flushed 4 KiB writes). Verify kernel counts on the worker CPU. | All six versus sync-only raised median paired tmpfs worker CPU by 247 ns/call and reduced throughput by 18.1%. Ext4 results varied widely, with no reliable direction. The sync change traces each supported syscall, labels chart instances by syscall and provides a native alert. [Sync change](https://github.com/netdata/netdata/pull/25225) |

The earlier grouped sync chart also exposed a shared chart-lifecycle issue. After a live replacement removed one dimension, the Agent still listed it alongside a surviving dimension that received 115 fresh samples. The removed dimension had 115 nulls. Explicit retirement in a control removed it from live metadata and allowed re-enabling the same ID. The per-syscall sync design retires that particular scenario. Other sparse-dimension collectors still need a framework-level check. [Mount and sync tests](https://github.com/netdata/netdata/pull/25180)

## Earlier kernel checks that changed the implementation

These tests used disposable guests during the port. The linked coverage guide gives the commands and names the kernels tested, including older kernels where startup reports an unsupported hook.

- **FD and dcstat probe selection.** The shipped fd base object missed all four failed open calls in an amd64 Linux 7.3.4 control. On arm64 Linux 7.0.14 it reported four opens and zero errors when two calls returned `ENOENT`. The shipped buffer object counted the errors in the amd64 control. For dcstat, 1,024 guaranteed negative `d_lookup` returns on Debian yielded zero host misses with PID monitoring disabled in the released base object and 1,024 with the buffer object. These controls distinguish a probe returning the wrong value from a PID record lost in transit. [FD workload](https://github.com/netdata/netdata/pull/25109) · [dcstat workload](https://github.com/netdata/netdata/pull/25104)
- **Socket completion and retransmits.** On a two-vCPU Debian 6.12 guest, two blocked TCP reads yielded 256/256 bytes in the original dev PID path. With 32 blocked reads it reported only 1,280/4,096 bytes. The socket completion tracepoint observed all 32. The corrected collector passed exact 32-way read and splice checks on amd64 and arm64. Kernel TLS, zero-copy reads and error results have dedicated controls. In a separate induced-loss test with a descriptor held by another process, `TCP_INFO` and the host counter each recorded a retransmit. Retransmits remain host-only because a shared descriptor does not identify a unique process owner. [Socket workload](tests/kernelcoverage/README.md#check-per-process-socket-accounting) · [Concurrent receive fix](https://github.com/netdata/netdata/pull/25176)
- **DNS queue pressure.** The shipped parser reported a timeout after 712 µs in a 513-query burst with a five-second timeout. The native bounded tracker test reported 512 genuine expirations in its 513-query case. The segmented-response workload above tests a different source of false timeouts. [DNS collector tests](https://github.com/netdata/netdata/pull/25178)
- **Process lifecycle.** In Debian 6.12 amd64 and arm64 guests, two exiting tasks with delayed group-leader cleanup triggered one `release_task` entry and two `sched_process_free` events. A separate io_uring worker generated a `sched_wakeup_new` event and no `sched_process_fork` event. These observations informed the native task-creation and release hooks. [Process workload](tests/kernelcoverage/README.md#process-lifecycle)
- **Swap, System V shared memory and VFS.** With reclaim driven by another cgroup, all 3,072 refaulted swap reads kept their original memory charge after worker migration on amd64 and arm64. System V calls from a process that migrated into a new cgroup followed the issuer. Three bursts integrated within 1% of the expected per-issuer counts in installed charts. For VFS, the Debian 6.12 worker verified returned byte counts, short I/O, EOF, failures and cgroup migration during a blocked read. Debian 7.4-rc4 inlined the VFS wrappers and only partial `msync` reached the range hook. The native job checks coverage before publishing the fsync dimension. [Swap workload](tests/kernelcoverage/README.md#swap-requests-and-workload-ownership) · [SHM workload](tests/kernelcoverage/README.md#system-v-shared-memory-calls) · [VFS workload](tests/kernelcoverage/README.md#completed-vfs-operations)
- **Disk and filesystem latency.** In a 64 KiB direct read through request-based multipath, the disk collector closed the sample when all bytes were accounted for, before the final completion event. The corrected measurement was 75.236927 ms against 75.237 ms traced at final completion. With 81,920 synthetic SCSI reads, wall-time medians were 11.64 and 11.82 µs with probes off and 13.19 µs with probes on. For filesystem latency, the native task-storage pairing captured 40/40 of each ext4 method and 32/32 sleeping calls per target with CPU migration in Debian 6.12 on both architectures. A tested Ubuntu 6.17 ZFS module lacked BTF and produced no histogram. [Disk workload](tests/kernelcoverage/README.md#disk-request-latency) · [Filesystem workload](tests/kernelcoverage/README.md#filesystem-method-latency)
- **MD flush and interrupt cost.** With kernel BPF accounting enabled, two KVM trials measured 299–398 ns of MD probe execution per ordinary read. The driver map has a 4,096-array limit. On amd64 shared IRQ 21, the dev timing was 33.769 ms and independent ftrace measured 33.773 ms across 796 primary actions. On emulated arm64 NET_RX the corresponding totals were 73.274 and 59.611 ms across 1,024 entries. High-IOPS physical arrays and physical arm64 interrupts under concurrent PMU and device activity remain open checks. [MD workload](tests/kernelcoverage/README.md#check-md-array-flush-requests) · [IRQ workload](tests/kernelcoverage/README.md#interrupt-handler-timing)
- **OOM publication gaps.** The installed collector retained all eight victim marks across the tested short RAM and long DBENGINE gaps. Its startup sequence publishes two successful zero samples before the first accumulated total. The separate Agent incremental-counter reset case also reproduces without eBPF. [OOM collector fix](https://github.com/netdata/netdata/pull/25211) · [Agent reset issue](https://github.com/netdata/netdata/issues/25215)
