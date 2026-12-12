# eBPF collector validation findings

Use this record when evaluating changes to `ebpf-dev.plugin`. The December 2026 tests support keeping continuously drained rings for per-PID fd and dcstat on kernels with ring-buffer support, and native process maps for cachestat and socket on amd64 and arm64. A nearly correct hit ratio can hide severe event loss. Check the underlying counts before comparing CPU.

The [kernel coverage matrix and runnable workloads](tests/kernelcoverage/README.md) cover supported kernels and expected attachment failures. Add new measurements here with the tested revision, kernel and architecture, workload, independent reference, result and limits. When a fix lands, keep the failing baseline and identify the revision that changed the result.

## Operator investigations

Before adding a probe, chart or longer history, check which decision it would change. These December 2026
experiments used controlled workloads. They establish what the signals could distinguish in those tests.
They do not establish how often these incidents happen in production.

| Proposal set aside | Deciding evidence | Revisit when |
| --- | --- | --- |
| Another OOM probe or continuous ancestor collection | [A shared limit and a node-wide OOM](#shared-limits-and-node-wide-ooms) looked the same at the victim. The kernel journal distinguished them. | A missing parent changes which budget an operator adjusts, or a probe can recover a missing constraint reliably. |
| Longer TCP retry and overflow history | [Live identities expired](#tcp-diagnosis-after-sockets-close). [Original polls](#which-tcp-evidence-survives-a-delay) sometimes distinguished competing listeners. Request logs already named the retry candidates in these tests. | A shared endpoint has independently managed listeners and the available logs and queue metrics leave the operator investigating the wrong workload. |
| Merge TCP observations into wider time buckets | [Combining polls](#tcp-history-experiment) saved memory for recurring identities and mixed nearby incidents. | A design preserves the original poll boundaries within a [tested memory budget](#cost-of-retaining-tcp-identities) under churn. |
| Node-wide TCP establishment latency for slow requests | [An unrelated open](#timing-successful-opens) produced the same distribution as a slow foreground handshake. | The aggregate alone changes the next check, or timing can isolate the affected caller, destination and handshake. |
| Per-workload CPU runnable-delay histogram | [Long waits](#cpu-runnable-delay) showed up in a trace. The same count of long waits led to different results after moving a workload. | The distribution changes a placement decision beyond pressure, throttling, affinity and task totals, and the change improves request latency. |
| A table of slow sync calls by workload | [Slow PostgreSQL commits](#slow-postgresql-commits-and-file-synchronization) coincided with slow syncs by another writer. Database waits, volume latency and [service I/O pressure](#retaining-io-pressure-for-systemd-services) helped distinguish the workloads. | A real incident leaves the affected workload unclear after those checks, and timing calls by issuer changes the next action. |
| Treat nonzero exits or failed `execve` calls as job failures | [Short-lived workers](#short-lived-workers-and-service-restarts) produced identical counts with and without progress. The unit journal identified main process restarts. | A recurring failure lacks supervisor evidence and a more specific signal distinguishes failed work from normal retries or searches. |

When setting a direction aside, add the deciding comparison to the relevant section and link it here.
Record what operators could already see, the counterexample, the limits of the test and what would reopen the question.
Keep the measurements when a later test changes the recommendation.

## Host TCP and UDP protocol counters

On Debian 13 amd64 (Linux 6.12), the development `network-protocols` Function
on revision `838ddd97b4` reported zero established endpoints, established
resets, UDP receive errors and datagrams with no listener during positive
workloads. The underlying probes measured socket calls across the machine.
At `21e1cdb675`, the development socket job read the monitored PID 1's
transport counters directly. The replay put the plugin process in a different network namespace from the
workload and sampled the workload namespace independently through procfs and
`ss`. The table shows totals observed over each workload. The Function serves
a gauge for endpoints and per-second rates for events.

| Debian workload | Kernel and Function result |
| --- | --- |
| Hold 60 IPv4 and 60 IPv6 loopback connections | 240 established endpoints |
| Abort 60 connections | 120 established endpoint resets. Another 180 refused opens produced zero established resets. |
| Send to closed UDP ports | 4,500 IPv4 and 4,500 IPv6 no-port events, with zero receive errors |
| Overflow small UDP receive buffers | 8,982 receive errors from 9,000 sends |
| Call an empty UDP socket | 9,000 failed reads, zero delivered datagrams |
| Send and receive corked TCP data | 12 segments in each direction during 12,000 writes and 12,000 reads |
| Send to a closed UDP port only in the plugin's own namespace | 1,300 no-port events there, zero in the monitored namespace |

IPv4-mapped UDP counted once. A half-closed endpoint still counted in
`CLOSE_WAIT`, and the retransmission rate matched the kernel under controlled
loopback loss. At the socket job's 10-second cadence one UDP no-port event produced 0.100/s.
With PID collection enabled, this version returned 503 when the monitored
procfs disappeared. After recovery, it returned the current gauge immediately
and the measured idle rate on the next sample.

### Linux proc.plugin provider

On Debian 13 amd64, Linux 6.12.111, the native Agent at `fe982f9be8` passed
the same 19 workload phases twice. With the Agent and workload in the same
network namespace, the development eBPF socket job published PID rows and
the Agent advertised one `network-protocols` Function. In the split run,
eBPF was disabled. The TCP and UDP rows matched independent PID 1 kernel
counters through both runs.

| Debian check | Observation |
| --- | --- |
| Count open MIB files by device and inode | The Agent held two files when both sources matched PID 1 (one SNMP and one SNMP6), four across separate namespaces and three with only the IPv4 chart file overridden. |
| Agent in a different network namespace | 60 IPv4 and 60 IPv6 connections produced 240 established endpoints in the Function while the Agent namespace had zero. The table excluded 1,300 UDP no-port events generated in the Agent namespace. |
| Chart source differs from the host Function | The normal chart in the Agent namespace showed zero when the host Function showed 120 endpoints. With a custom chart input, the chart showed 77 and the Function still showed 120. Nine existing chart definitions matched the baseline Agent. |
| One event and a procfs outage at a 10-second collection interval | The no-port rate was 0.10006/s. Data returned 503 during the outage and `info` returned 200. On recovery, the first sample showed two endpoints and blank rates. The next showed the measured idle rate of zero. |

The tests called the Function through the Agent's streaming interface with a
same-Space identity. Both data and metadata responses had zero cache expiry.
Anonymous HTTP and streaming calls and a signed-in caller outside the Space
were denied. The native sampler regression also verified that a matching
chart read is reused even when the file changes before the Function sample
is published, and that each IP family uses its own read interval.

## TCP diagnosis after sockets close

On Debian 13 amd64 (Linux 6.12.111), revision `d1272732b755` ran the three
optional TCP modes at one-second intervals. The tests used isolated
loopback traffic, Agent chart queries, plugin Function responses and detailed
Network Viewer snapshots. The listener and sender controls exposed two
ambiguities when investigating an earlier spike.

- **One workload, two destinations.** One cgroup held established connections
  to two different ports. In each of two bursts, sender `TCP_INFO` recorded
  two retries on one connection and none on the other. The affected port
  switched between bursts. The retransmission table distinguished the ports.
  The workload and segment count alone were identical.
- **One address, port and workload, two listeners.** With `SO_REUSEPORT`, the
  listener queues held 3 and 15 connections against backlogs of 2 and 96.
  Only the smaller listener could overflow with 32 offered clients. Its
  cookie accounted for all 42 kernel `ListenOverflows` increments. The
  follow-up 74 seconds after the first post-closure snapshot found both
  the overflow and retransmission tables empty. The failure table still
  showed 14 `closed_pending` opens to that endpoint. They identified the
  initiating workload, while the affected listener cookie was gone.

In a separate run, three repetitions each of four incidents were sampled
during the event and again 601 seconds after each fixture ended. The Agent
still charted six outbound retransmissions, 111 accept queue overflows and
27 refused opens across the original run. One live poll identified the
listener with 28 of the eventual 42 overflows already visible. The two
one-minute tables had lost all six retry and overflow incidents by the
follow-up. The longer failure window still identified each refused destination,
but each row now counted 12 opens
because three more followed the original nine. Each paused reader had
32 KiB queued in the live Viewer and no sender retries. The queue evidence
disappeared when the sockets closed.

Replaying the latest contributions recorded at each poll recovered the
initiating workload and peer or the listener for all six bursts. The
collector has no ten-minute selector for these events. This offline
comparison measured available evidence, without testing operator speed or
the cost of longer retention.

### TCP history experiment

The current retry and overflow Functions show recent observations. A local
Go experiment on `d1272732b755` compared saving each sealed interval with
merging up to ten seconds of intervals. It kept the existing tables intact.
The plugin does not offer either experimental history or a time selector for these events.

Replaying the twelve loopback incidents above preserved each original poll's contributions.
The replay flagged counts in a sample crossing the selected boundary separately. With ten-second
grouping, one selection crossed two adjacent intervals. One held 26 overflows from another listener
and the other held 42 on the target listener. Shifting the grouping start across ten alignments exposed
unrelated activity from either signal in six to nine of the twelve windows. A competing endpoint for
the same signal appeared in at most one window per alignment. These results depend on incident spacing.

### Cost of retaining TCP identities

A separate Go benchmark exercised both current window publishers on one
Debian 13 amd64 VM CPU. In each mode the test added the same synthetic population
per signal per poll. With history enabled it retained up to 900 seconds
and 32,768 entries per signal, dropping whole intervals when full. One
entry here is an identity and its count in a single interval. A recurring
identity therefore consumes multiple entries. The current recent tables
instead limit the number of distinct keys. These spans are snapshots
after 1,800 simulated seconds. They vary as whole intervals expire.

| Active groups per signal every second | Original polls retained | Ten-second groups retained |
| --- | ---: | ---: |
| 32 recurring | 900 s | 900 s |
| 128 recurring | 256 s | 900 s |
| 128 new each poll | 256 s | 250 s |
| 1,024 new each poll | 32 s | 30 s |

With 32 recurring groups per signal, median time per combined update over
six alternating runs was 37.6 µs for today's windows, 47.0 µs with original
polls retained and 40.3 µs with ten-second grouping. The two histories
together added about 4.8 MiB and 0.49 MiB of live Go heap respectively
using shared workload names. Both native readers copy workload names
into Go strings. A separate test allocated fresh strings with identical
contents per observation. Retaining original polls used 5.63 MiB for
12-byte names and 8.27 MiB for 63-byte names. These measurements exclude
kernel capture, response encoding and transport. The timings describe
this VM only.

### Which TCP evidence survives a delay?

On Debian 13 amd64 (Linux 6.12.111), two isolated KVM guests tested
`d1272732b755`. One ran the Agent with all three optional TCP modes
enabled at the default ten-second cadence. Established senders used
loopback. A second guest opened connections over virtio Ethernet to pairs
of listeners sharing an endpoint with `SO_REUSEPORT`. The client and
the monitored server had separate kernels. A pending open on the client
gave the server no outbound failure row.

The main run recorded five retry cases, five overflow cases and four
controls. More than ten minutes later the sockets and recent retry and
overflow rows had gone. One refused open still appeared in the failure
table. The stored charts still accounted for 22 retransmitted segments
and 288 overflow events, including background activity. The references
were sender `TCP_INFO` deltas and the server's `ListenOverflows` counter.
One process created the listeners in synthetic cgroups. Queue depths,
socket cookies and cgroups identified the affected listening sockets.
These observations cannot identify the process accepting connections.
An overflow count does not measure failed requests.

An offline replay compared each identity's last positive sample with
the original poll contributions. Neither historical view is available
in the plugin. We filtered by the caller or listening endpoint from
synthetic service records.

| Situation | What the evidence supported |
| --- | --- |
| Ten main cases | Listing all last hits, even later hits, gave the same candidate sets as the original polls. Restricting last hits to the selected minute recovered the full set in only three cases. |
| Two peers or two listener workloads active again later | In four additional cases checked 136–147 seconds later, both alternatives appeared in the last-hit list. The original polls distinguished the earlier peer or listener workload in all four when the log only identified the caller or endpoint. |
| Slow request and an unrelated retry in the same poll | The caller used two peers. Only the unrelated peer retried. Both views pointed to it when filtered by caller alone. The request's logged destination excluded it. |

The selected minute ended at the next ten-second wall-clock mark after
the service record. In both runs the relevant poll crossed the end of
that minute in every positive case. A thirty-second range centered on
the record fully contained the relevant polls. Assigning the whole
count to a shorter incident would overstate the available precision.

The workloads were timed relative to polling. A request log listing
destinations already supplied the peer candidates in all seven retry
cases. A listener cookie added no new service owner when both sockets
belonged to one workload. These examples test attribution under known
conditions. They do not measure incident frequency or operator decisions.

## TCP accept queue overflows

The December 2026 change `b410a5c330` on #25370 (`1837da98eb`) attributed
ordinary inbound TCP overflows to the listening socket. Sampling queue depth
and socket drops missed 295 of 204,029 events in an earlier concurrent drain.
The new probes measure the change to the receiving CPU's namespace counter
around TCP request and child creation. They account once for nested calls
sharing that counter. A retry can overflow the queue again.

### Attribution and ingress

Both architectures used the same CO-RE object (SHA-256 prefix
`d9cdf8247adfa759`). Each replay bracketed the final sample with stable
`TcpExt.ListenOverflows` readings. The production reader and kernel agreed
after drain with zero unattributed events and zero observation errors.

| Debian receiver | Traffic | Observed / kernel events |
| --- | --- | ---: |
| amd64 6.12.111 | 21 loopback cases with an independent probe at the kernel decision | 41,991 / 41,991 |
| arm64 6.12.117 | Guest-to-guest virtio Ethernet, two boots | 271,013 / 271,013 and 270,868 / 270,868 |
| amd64 7.3.6 | Guest-to-guest virtio Ethernet | 205,442 / 205,442 |

The independent reference on 6.12.111 verified each of 37 socket lifetimes.
Nine concurrent `SO_REUSEPORT` cases accounted for 23,275 events. Two
listeners with the same namespace, endpoint, backlog and cgroup split
1,429 and 1,647. Native IPv6 split 43 and 43. IPv4 mapped into IPv6 split
49 and 37, keeping the bound family. Deferred accepts also reconciled.
The fixture first requested each socket cookie from userspace after traffic.

Each Ethernet run covered 35 instrumented and 18 uninstrumented trials.
The instrumented trials submitted 322,208 opens per run. Interface counters
confirmed ingress with idle loopback. Forcing each sibling verified identity.
For unrestricted concurrent traffic on these kernels, only the combined
count had an independent reference. Separate loopback tests exercised
listeners opened before attachment in all three address cases.

After integration with the outbound retransmission collector, a Debian amd64
7.3.6 replay checked the listener, retransmission and outbound failure workload
labels. All three kept a complete 63-byte cgroup leaf and omitted a 64-byte
leaf. For both leaves, IPv4, IPv6 and mapped-IPv6 listener counts matched
`TcpExt.ListenOverflows` after close. The overhead measurements below predate
this label fix.

### Installed Agent on Debian amd64 6.12.111

With the recovery fix at `201be9dcc0` (plugin SHA-256 prefix
`03436f8c35c1`), the one-second run counted 1,485 events across 18 listener
rows. The parent namespace contributed 1,427 and two private namespaces
contributed 58. All 18 socket cgroup IDs matched, including a transferred
descriptor. The integrated chart total was 1,484.999964. The raw grouped
count and Function row sum both equaled 1,485. There were no unattributed
events or observation errors. The tests included a full but idle queue,
sub-second bursts, retries, rebinds, concurrent drains and deferred accepts.
The default ten-second interval captured all 17 events in a separate burst.
A bound-device check showed the correct IPv4 interface index.

A separate test forced ordinary kernel SYN cookies. Linux sent and received
three cookies. The parent and a private namespace each recorded 29 overflows.
The eBPF total was 58 and the existing proc chart integrated to 28.999995
in the parent. A custom BPF program can invoke a separate SYN-cookie helper
outside the observed receive hooks. Such increments can be absent without
an observation error. Keep the proc chart and alert for the kernel's complete
monitored-namespace statistic.

With more than 1,024 affected listeners in a sample, the collector counted
1,027 grouped events and 76 unattributed. Existing keys kept counting and a
previously omitted listener entered on the next poll. Across the churn run,
5,530 grouped plus 76 unattributed matched the 5,606 kernel events. The Agent
integrated 5,530.000063 grouped and 75.999998 unattributed. Dropping whole
intervals left 3,600 rows and exposed the shorter window. Idle rows
expired. Stopping the job released the maps, links and view.

The job exercised all 16 mode combinations, a 503 before the first
sample and runtime configuration changes. All 15 denied requests returned
403. Authorized calls used the trusted plugin transport. Signed-out requests
used the Agent HTTP API. With only PID collection enabled, 17 real
overflows produced no overflow charts or Function. Hiding
kernel BTF prevented startup and left no attached probes. Restoring BTF and
retrying in the same plugin process attached all six programs.

### Cost of continuous observation

On virtual Ethernet, the mean summed program runtime per submitted open
for healthy, burst and shared-listener traffic was 454, 464 and 551 ns on
the isolated arm64 repeat and 989, 1,027 and 1,152 ns on amd64 7.3.6.
The first arm64 run measured 235, 240 and 271 ns. Relative throughput
changes varied in sign across paired trials. Median and maximum map scan
times were 14.67 and 28.85 ms on the arm64 repeat and 0.19 and 0.48 ms
on amd64. These virtual machines do not establish physical NIC costs.

The 6.12.111 cost runs used the installed Agent and the earlier plugin
(SHA-256 prefix `fc04ab0a8fda`) with the same probe, before the IPv4
interface display and exceptional map recovery fixes. Each comparison kept
PID tracking enabled and alternated the order of six pairs. The loopback
worker, Agent and plugin shared one guest CPU. BPF runtime accounting was off. In the 2.5-second
trials, all 1,125,493 overflows across 1,456,116 instrumented opens
reconciled. The table reports median rates, median per-trial totals with
tracing enabled, and median paired changes in CPU time per offered open.
The guest total includes the worker and plugin.

| Workload | Opens/s off → on | Accepts | Overflows | Guest µs/open (range) | Worker µs/open | Plugin µs/open |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Healthy | 12,402 → 11,698 | 29,245.5 | 0 | +4.69 (−2.76 to +9.20) | +4.37 | +0.02 |
| Bursts | 5,290 → 5,281 | 621 | 12,627 | −6.83 (−12.56 to +6.37) | +1.58 | −0.01 |
| Sustained | 42,481 → 41,256 | 3 | 103,165 | +0.59 (−2.06 to +1.99) | +0.41 | +0.05 |
| Shared port | 32,964 → 32,666 | 12,780 | 69,012 | +0.91 (−2.37 to +3.64) | +0.53 | <0.01 in magnitude |
| Full map | 5,706 → 5,677 | 13,200 | 4,400 | +1.71 (−5.68 to +19.13) | −0.03 | +1.14 |

One light guest briefly overlapped the short comparisons. Healthy throughput
fell 5.68% in the median pair. An isolated repeat with six eight-second pairs
confirmed a cost even with zero overflows. Every open succeeded, 600,188 off
and 572,948 on. Median rates were 12,499 and 11,914 opens/s. The median
**paired** change was −6.72% (−7.95% to +2.07%). Median p95 time for one
connect, accept and close cycle rose from 116 to 125.5 µs. Paired CPU deltas
were +5.60 µs/open for the guest, +5.11 for the worker and +0.106 for the
plugin. These results describe a single-CPU loopback workload.

- At idle the median increase was 4 ms/s of guest CPU including 2 ms/s
  of plugin CPU. Maps added 423,184 bytes of locked memory. Median plugin
  RSS across workloads ranged from 23.3–23.9 MiB off and 24.7–27.1 MiB on.
- Two separate profiled pairs measured added BPF runtime of 808–904 ns/open
  healthy, 482–542 in bursts, 518–679 sustained, 526–534 on shared ports
  and 988–1,547 at capacity. This measures time in BPF programs and explains
  only part of the end-to-end cost.
- The highest per-trial p95 and maximum were both 33.50 ms for a scan
  and 55.21 ms for an authorized Function call. The small samples of 3–4
  scans and 6–8 requests per trial put p95 at the maximum. Separately,
  polling the Agent's HTTP chart list ten times per second took 1.97–2.65 ms
  at p95 and 5.35 ms at most. Agent CPU rose from 10 to 30 ms per 2.5 seconds
  in those trials.

### Recovery during map rotation

In an arm64 test build, injected failures exercised the shared map handling
with live TCP traffic. Failure before a switch kept both 17-event bursts
for the next read. Failures during scanning, partial deletion or reservation
of the unattributed slot each returned only the next 17 events on recovery.
Cumulative counters kept all 136 events. Concurrent rotations reconciled
19,997 overflows after drain. The retransmission reader passed the same
four fault cases and matched `TCP_INFO` for IPv4, IPv6 and mapped connections.

At `b410a5c330` an uncertain accept map switch stopped all socket modes.
A managed job regression reproduced the outage. At `201be9dcc0` the
accept reader waits for a verified switch and discards both ambiguous
intervals. The arm64 test simulated a switch that took effect and one
that did not, then repeated each with another rotation, partial deletion
or reservation failure. All eight cases returned only the next 17 events
and the cumulative count matched all 20,643 events in the run.

An amd64 test build injected the failure into the installed Agent's plugin.
The accept table returned 503 while the charts counted 29 overflows and
both outbound Functions returned 200. The table recovered with a gap warning
and showed the next 21 events once. A slow poll made the table stale, then
the next 17 events brought its window to 38. The same process reported
67 raw events and the Agent integrated 66.999991. At `7df9661409` a failed
detail read hides the previous sample immediately, even while the independent
counter read is pending. Repeating the fault test gave 67 raw events and
66.999999 integrated.

## Outbound TCP retransmissions

Use the [socket job's recent table](README.md#outbound-tcp-retransmissions)
to find connecting workloads and peers while a problem is happening. In
a preliminary comparison, live and close-time observation both accounted for
988 segments on 315 affected IPv4 connections. Waiting for close hid retries
for almost 12 seconds on connections held for 12 seconds. Neither measurement
indicates how many application requests failed.

### What the observer counts

The December 2026 replay used the development plugin at `cea201abf3`,
the installed Agent at `838ddd97b4` and a Debian 13.8 amd64 guest running
`6.12.111+deb13-amd64` with four vCPUs and 2 GiB of RAM. Only synthetic
loopback traffic ran in the guest. The Agent API used a Unix socket.
We compared each sender's change in `TCP_INFO.tcpi_total_retrans` with
the unfiltered Function rows, raw cumulative chart values and integrated
Agent rates after an idle baseline and drain. We checked namespace
`RetransSegs` only where we could account for excluded traffic separately.

| Check | Result |
| --- | --- |
| One-second polls | 57 segments across 15 groups. The stored rates integrated to 57.000001. The table included retries before a long connection closed and after three short connections opened and closed between polls. |
| Default ten-second polls | 10 segments across four groups. The table showed activity on a socket held open for 40 seconds. |
| Origin identity | The connecting cgroup remained stable through a move, descriptor transfer, process exit and FIN retransmission. Two cgroups with the same leaf name stayed distinct. Recreating a namespace with the same workload and peer produced a separate row. |
| Socket identity | Reconnecting the same descriptor to another port and reusing a tuple on a different CPU both started fresh. IPv4, native IPv6, mapped IPv6 and link-local IPv6 with an interface scope matched the sender. |
| Handshake and recovery | Simultaneous open excluded two handshake retries and included four data retries. Fast Open fallback excluded one SYN and included one payload replay. Selective ACK recovery counted one fast retransmission with zero timeouts. |
| Local send errors | Linux advanced the counter while the local queue rejected packets. The retry was visible before recovery. All three attempts matched after drain. |
| Exclusions | Passive sends, pre-attach sockets, handshake-only loss, TCP repair and a negotiated Multipath TCP first subflow contributed no rows or chart increments. |

The two live bursts first appeared 0.53–0.60 seconds after the sender
finished its check at one-second cadence and 9.55–9.58 seconds later
at ten-second cadence. Those waits depend on the position of a burst
within the poll interval.

The [kernel replay](tests/kernelcoverage/README.md#check-outbound-tcp-retransmissions)
matched 12 sender segments on each of amd64 and emulated arm64
(`6.12.117+deb13-cloud-arm64`). The initial return probe on
`__tcp_retransmit_skb` alone missed the arm64 retries even though it attached.
That kernel also had a compiler-generated split symbol. The final probe uses
the retransmission tracepoint and checks both ordinary and Tail Loss Probe
returns. Reading a segment total twice contributes zero the second time.

In separate test builds we suppressed callbacks to simulate nested events.
Omitting the retransmission tracepoint initially lost one of four segments.
The return hooks recovered all four. Omitting establishment had silently
hidden four retries. The corrected observer reported one untracked open
and no guessed segment count.

We repeated the omitted-establishment test with a write-side shutdown
before the first retry. The sender reached `FIN_WAIT1` and `TCP_INFO`
recorded two retries. Previously the observer reported neither the retries
nor a warning. It now reports one untracked open when it sees the socket
leave `ESTABLISHED`. A direct `AF_UNSPEC` disconnect with the same missing
baseline also reports one untracked open. Neither case invents a segment
count. With establishment observed, the half-close control counted both
retries. Connection refusal and a simultaneous open closed from `SYN_RECV`
reported zero tracking losses. These tests injected the callback omission
directly. They do not measure how often the kernel skips a callback.

### Capacity, interruption and recovery

- **Group pressure.** 1,100 destinations with two retries each produced
  2,048 grouped and 152 unattributed segments in a single sample. Two fresh
  retries on the same previously excluded socket appeared in the next
  sample. The window then held 1,025 groups and still showed 152 unattributed.
- **Socket pressure.** With 32,768 slots occupied, one pending and one
  established connection raised tracking loss by two. Retries on the missed
  socket did not affect either segment counter. Freeing one slot admitted
  a fresh connection and counted its two retries.
- **Paused reader.** Eight waves on 768 sockets sharing 24 destinations
  produced 6,144 Tail Loss Probes and 6,144 timeouts. After a four-second
  plugin pause, the raw counters and all 24 rows agreed on 12,288 segments.
  Two one-second Agent rate buckets were empty. Summing the remaining buckets
  undercounts the burst. A delayed raw sample cannot recreate the missing
  time series.
- **Map errors.** A failed switch preserved the next complete interval.
  A scan error, partial delete or failed overflow-slot reset each discarded
  the damaged batch. The next clean batch contained only new retries.
  In a separate timed run, 99 consecutive amd64 and 107 arm64 switches
  each accounted for all nine retries during continuous rotation. Switch
  p95/max was 27.8/31.8 ms on amd64 and 16.0/18.8 ms on emulated arm64. Injecting
  a 250 ms delay in the switch kept the reader alive through cancellation.
  Physical shutdown took 980 ms and 827 ms respectively, including detach.
- **Retention and access.** The installed Agent exercised all eight switch
  combinations, reload, idle expiry and anonymous HTTP denial. A controlled
  plugin transport exercised the sensitive permission mask. An offline
  dashboard replay displayed coverage for empty, partial and 4,096-row
  responses. No live Cloud authorization was tested.

### Cost and limits of the comparison

The earlier single-port prototype compared tracing off, ring delivery and
in-kernel aggregation in all six orders. With 1,024 connections and repeated
loss to four destinations, median whole-guest CPU was 278, 370 and 293 ms
per 1,000 connections respectively. With 1,024 destinations it was 273, 381
and 303 ms. In a four-second pause the ring missed 7,607 of 12,288 segments.
The maps kept all of them. Those figures explain the choice of aggregation.
The prototype excluded the installed Agent and Function.

For the installed job we left PID collection and TCP outcomes on at one
second. We ran four fresh jobs in order with retransmissions off, on, on
and off. A client requested the table every 530 ms, including when it was
disabled. Kernel program timing was off. Ranges below span the two trials
per setting. CPU is milliseconds per 1,000 opens and includes both ends
of the synthetic workload in the worker figure.

| Traffic | Worker off / on | Plugin off / on | Whole guest off / on |
| --- | ---: | ---: | ---: |
| Healthy connect, request and reply | 135–138 / 139–143 | 1.06–1.29 / 1.50–1.75 | 141–144 / 145–150 |
| 768 sockets, 24 peers | 605–635 / 605–616 | 117 / 156–169 | 1,289–1,523 / 1,224–1,380 |
| 768 sockets, 768 peers | 595–661 / 642–652 | 91–117 / 286–313 | 1,341–1,393 / 1,823–1,862 |

- Healthy throughput fell from 7,219 to 7,127 opens/s and from 7,379 to
  6,945 opens/s in the two pairs (1.3% and 5.9%). Connect and accept p95
  was 92–111 microseconds off and 89–91 on. Including a request and reply
  gave 150–167 microseconds off and 148 on.
- Each loss phase used 14 waves and counted 21,504 retries. Recovery p95
  was 448–458 ms across modes. High fan-out increased the cost of building
  and serving the table. With 768 peers, Function p95 reached 14 ms and
  plugin CPU reached 250 ms over 10.49 seconds. With 24 peers it used
  120–130 ms over a similar period. Idle plugin CPU rose from 6.7 to
  11.7–12.5 ms per second. CPU ticks were 10 ms.
- The five maps reported 6,428,624 bytes of locked memory, including
  6,031,040 for connection tracking. Peak sampled plugin RSS was 29.3 MiB
  with the option enabled and 27.1 MiB with it disabled. Across 96 distinct
  observed samples the native scan p95/max was 28.1/29.1 ms. Sample
  spacing p95/max was 1.001/1.147 seconds. No observed interval exceeded
  1.5 seconds.

A separate check put all retries on the accepted sockets of 768 local
connections. Each trial excluded all 10,752 of those segments. A refused
connect loop reached 28,847–30,260 attempts/s with the option off and
28,928–30,700 with it enabled. The corresponding p95 times were 48–50 and
44–48 microseconds. These two pairs used build `6d8ad9736c`.
Neither case generated a grouped or unattributed retry.

Healthy churn varied enough to warrant a second experiment. Eight
alternating trials on `6d8ad9736c` gave median throughput of 6,945 opens/s
with the option off and 6,566 with it on. Median request p95, including
connect, changed from 160.5 to 170.5 microseconds. Enabling kernel program
timing separately measured 2.76 microseconds per open in the new programs.
Connect and state processing accounted for 1.89 microseconds. A healthy
connection still pays to record its origin, follow state and clean up.
Program time overlaps application CPU. These virtual-machine measurements
do not predict a fixed slowdown on other systems.

## Outbound TCP connection outcomes

On December 10, 2026 a private validation build of `2831336c44`, based on
`1894ef826b`, exercised three socket charts. At that stage, only a private overlay
enabled the chart reader. The later [failure table](#recent-outbound-tcp-failures)
replay used the public opt-in and the ordinary development build. The observer
counts locally initiated TCP transport connects across network namespaces. It excludes accepts, restored
sockets and errors before transport entry. The chart-only build kept no endpoint history.

### Counts and recovery

A two-vCPU Debian 13.8 amd64 guest ran Linux `6.12.111+deb13-amd64` with
kernel BTF, the installed Agent at `838ddd97b4` and the validation plugin
built with Clang 19 and Go 1.27.0. The guest ran as root with no external
network interface. The Agent API used a Unix socket so queries could not
increment the TCP counters. Each run made 17 attempts in the initial
namespace and 21 in a second namespace. We compared client results, poll and
socket errors with kernel deltas after drain, then integrated the native
Agent rate buckets with two idle buckets at the end.

| Outcome | Client and kernel per run | Agent at 1 s | Agent at 10 s |
|---|---:|---:|---:|
| Starts | 38 | 37.9999993 | 38 |
| Established | 13 | 13.0000005 | 12.999999 |
| Refused | 10 | 10.0000001 | 9.999999 |
| Kernel timeout | 4 | 4 | 4 |
| Unreachable | 5 | 5.0000001 | 5 |
| Local error | 2 | 2 | 2 |
| Closed while pending | 4 | 4 | 4 |
| Other error or unknown outcome | 0 | 0 | 0 |

All four timeouts crossed chart intervals. Starts and completions can land in
different intervals. Dividing same-interval outcomes by starts can mislead.
The workload covered blocking and nonblocking clients, IPv4, IPv6 and mapped
addresses. A transient unreachable error followed by establishment counted
as established. A pending close after the error was observed counted as
unreachable. An ordinary early close gave no evidence of a kernel timeout.
The local failures exhausted a socket's restricted port range before a SYN.
The reader groups address allocation and memory or buffer errors as local.
A separate invalid-family test exercised the other-error counter.

- At `5650f107a9`, a canceled socket could give its next attempt a stale
  error, masking local port allocation failure. Closing during simultaneous
  open also left one of two pending attempts behind. At `fe7a32365f` the
  transport return supplied the local error and both early closes counted.
  Restoring a socket with `TCP_REPAIR` contributed no starts.
- A canceled connect left an unread host-unreachable error on the descriptor.
  At `fe7a32365f` the silent retry was still labeled unreachable if
  [TCP promoted the old error on expiry](https://github.com/torvalds/linux/blob/v6.12/net/ipv4/tcp_timer.c#L64-L74).
  At `2831336c44` both reading the inherited error and waiting for expiry
  gave one unknown outcome for the retry. A fresh, different network error
  on the retry still counted as unreachable. The pending map drained in
  every case.
- With TCP Fast Open deferring the handshake until the first write, a
  shutdown and reconnect on the same socket left `ECONNRESET` unread.
  Closing the retry without writing counted as `other_error` in all three
  baseline runs. The [retry test](tests/kernelcoverage/tcp_outcome_linux_test.go)
  now checks that the ambiguous retry counts as unknown, including when the
  client reads the reset during the retry. Clearing the error before the
  retry preserved both pending closes. A fresh deferred socket closed once
  while pending.
- A second test left a refusal unread and wrote one byte after reconnecting.
  The retry sent a new SYN and received its own refusal. Comparing error
  numbers alone lost that second refusal. The probe preserved both
  refusals in two isolated Debian runs.
- An outbound segment alone does not prove a new handshake. When the peer
  connected back before the first write, its retransmitted SYN elicited a
  challenge ACK while the old reset was still present. In two additional
  isolated runs, closing locally gave two pending closes and one unknown
  across the three attempts. The old reset never counted as a peer error.
- The 4,097th simultaneous attempt incremented unknown outcomes once.
  Canceling a pending connect freed a slot for a retry on the same descriptor.
  Closing and replacing another socket also worked before the rest drained.
  The same checks passed with a one-slot test build.

The job lifecycle checks used the original chart integration at `5650f107a9`.
The four-mode check also passed at `fe7a32365f`.

- A missing required hook prevented the combined job from starting. The
  normal PID-only build, PID-only recovery and the combined validation build
  each published 60 IPv4 connects in the v6 row for a burst of 60.
- Replacing the socket job released its maps. The same Agent and plugin
  retained chart IDs, started a new baseline at zero after nine refusals
  and counted three subsequent refusals once each.
- A failed fifth snapshot produced no TCP sample. Check the socket job's
  `netdata.plugin_data_collection_status` failed dimension and collector log.
  The Agent can interpolate across an isolated miss. In one replay the
  counter went from 21 to 34 over two seconds and history showed 6.60
  attempts/s in the missed bucket. All 46 refusals reached the kernel
  counter. Read failures and loss of individual connection outcomes are
  independent.

### Timing successful opens

On Debian 13 amd64 (Linux 6.12.111), an experimental copy of the outcome
observer at `d1272732b755` timed local TCP connect entry to the
`ESTABLISHED` transition. It recorded one of seven duration buckets
on each successful completion. The unchanged Agent ran alongside it
with the three optional TCP modes enabled at ten-second polling.
Per-PID collection was off.
The plugin does not publish this distribution.

Across 15 loopback trials the stored charts accounted for 231 starts,
230 establishments and one refusal. The private observer timed all 230
successes. In a separate test with only two pending slots, five clients
connected successfully but the observer timed two and reported three
unknown outcomes. The normal limit is 4,096 pending attempts.

Delaying the SYN-ACK by 140 ms and delaying a service reply by 140 ms
produced similar request durations. With no competing slow connection,
only the first case added a slow establishment. In three pairs of mixed
trials, we moved the handshake delay to a neighboring workload while
delaying the foreground reply. All six intervals had the same distribution,
with 33 opens under 1 ms and one between 100 and 250 ms. The two
workloads ran sequentially within each interval. A pooled request also
shared an interval with a slow open from another workload.

The same-target Portcheck collector measured 140 ms on both dials during
a sustained delay and 1 ms or less when the brief delay fell between
checks. With the foreground sockets deliberately held open, Network
Viewer showed a smoothed RTT around 123 ms for the delayed handshakes
and under 1 ms for the delayed replies in the mixed trials. Those rows
disappeared after closure.

The timer also includes time before the first packet. With a warm TCP
Fast Open cookie, `connect()` returned in 0.05 ms and the application
waited 140 ms to write. The observer measured 140.30 ms. Loopback packet
timestamps put the SYN and SYN-ACK less than 0.01 ms apart. Conversely,
a nonblocking client that checked readiness late observed about 140 ms
even though TCP established in under 1 ms.

This comparison tests which delays the measurements can distinguish.
It does not measure production frequency, operator performance or
the incremental cost of shipping a timing chart.

### Cost of the internal chart path

On the 16-vCPU Debian builder we alternated six pairs of tracing off and on
in two series per topology at `2831336c44`. Each client had its own CPU
affinity and cgroup. We used a dedicated listener and one-second plugin
cadence.
The mixed case combined 5,000 successes and 15,000 refusals per second.
Four clients shared the 50,000 refusals/s load. The external peer ran
across a virtual Ethernet pair in another network namespace on the same
kernel.

| Workload | Extra client CPU (µs/connect) | Extra peer CPU | Plugin CPU | Paired p95 connect time change | Paired throughput change |
|---|---:|---:|---:|---:|---:|
| Loopback, 10,000 successes/s | 4.55 | 0.32 | 0.21 | +13.8% | <0.1% |
| Loopback, 50,000 refusals/s | 2.00 | 0 | 0.06 | +19.8% | <0.1% |
| Loopback, mixed | 2.61 | 0.02 | 0.10 | +5.1% | <0.1% |
| Loopback, unpaced successes | 0.67 | 0.84 | 0.07 | +4.2% | -1.7% |
| Virtual link, 10,000 successes/s | 5.11 | 2.23 | 0.24 | +17.4% | <0.1% |
| Virtual link, mixed | 0.69 | 0.05 | 0.15 | +4.7% | <0.1% |
| Virtual link, unpaced successes | 3.01 | 0.40 | 0.09 | +7.6% | -7.4% |

Values are medians of paired differences. CPU uses µs per client connect in
all three columns. For multiple workers we compared the median of their
p95s. The two maps accounted for 331,728 bytes of kernel-reported locked
memory. The idle plugin used about 0.18% of one CPU. Collection p95 and
maximum both rounded to 0 ms across 31 loopback samples at whole-millisecond
resolution. We observed no unknown outcomes in the timing runs. Background
connects appeared in node totals, so use the isolated guest for exact counts.

The application impact crossed the 5% investigation threshold in both
series for paced successes on both paths, loopback refusal latency and
unpaced virtual-link throughput. Five separate profiles gave median
idle-corrected BPF runtime of 2.00 µs per success and 1.27 µs per refusal.
That time already contributes to application CPU. A separate 30,000-success
profile measured 0.84 µs per connect across state transitions and 0.57 µs
at entry. Both ends run on the monitored kernel. These figures cannot
predict latency on a physical link.

Two additional four-pair comparisons at `fe7a32365f` measured other users
of the same kernel before the inherited-error correction.

- With a separate loopback workload offering 10,000 successes/s, its
  listener used 14.5% of one CPU with tracing off and 14.0% with it on.
  This includes concurrent active opens. It does not isolate inbound-only
  traffic. The foreground virtual-link p95 rose 6.2% for successful connects
  and 12.9% for mixed traffic.
- With PID tracking already active, adding the observer raised idle plugin
  CPU from 0.18% to 0.46% of a core. The paired change in total client,
  peer and plugin CPU per attempt was -0.03 µs for successes, +2.49 µs for
  refusals and +1.64 µs for mixed traffic. Paced throughput changed by less
  than 0.1%. The small negative differences are within run-to-run noise.

The chart-only results motivated the full comparison below. They cover
this amd64 kernel and ordinary socket calls.
They do not establish a general overhead bound or validate arm64, other
kernels or alternate submission paths such as io_uring.

### Recent outbound TCP failures

The December 10 replay used the ordinary development build with
`collect_tcp_outcomes: true` and PID collection off. The socket job published
the three charts and one sensitive `network-connection-failures` table.
We used the same installed Agent and no-NIC Debian guest as the chart-only
replay. The tests used synthetic clients and independent socket results.
These are machine checks. They do not measure human time to diagnosis.

| Check | Observed result |
|---|---|
| One-second and stock ten-second collection | Each replay matched all 38 starts and the outcome mix above. The Function grouped 21 errors and four pending closes into 23 rows. The 13 established connections contributed no rows. |
| Repeated reads | The initial runs made 47 and 80 reads during collection. After the activation and loss counter fixes, 44 and 100 reads gave the same final result. Twelve concurrent reads after each drain returned identical aggregates. |
| Pending only | One pending attempt, no rows, no loss. Closing the client produced one `closed_pending` row and no pending attempts. |
| Detail pressure | One workload attempted 30 connects to each of 5,000 closed ports. All 150,000 refusals reached the chart counters. The first 4,096 ports accounted for 122,880 attempts. The Function and kernel counted exactly 27,120 omitted details and zero unknown outcomes. |
| Concurrent writers | Eight workers repeatedly connected to one closed port. The native test checked that a single aggregate plus any declared omissions accounted for all 1,024 refusals. Two full native test runs passed. |

Three workers used the same guest PID in succession, moved out of their
initiating cgroups while connecting, then closed their sockets. We removed
each cgroup before reading the table. All three IDs remained separate, even
when we reused the leaf name. A name that exceeded the capture limit stayed
unresolved. No PID lookup was needed.

In a private build with six-second periods, we filled the detail map, then
held 4,097 simultaneous attempts across a boundary. Before turnover the
table showed 4,096 pending, one unknown and one omission. The next period
accounted for all 4,096 tracked closes and combined a repeated key across
periods. Both loss signals expired with the original period, while the
later completions remained. Skipping two periods returned an empty view.
A new attempt to an old destination started at one. Two disjoint sets of
4,096 keys in adjacent periods produced 8,192 rows without loss.

The final atomic loss update in `f31e58ba3c` passed the 150,000-refusal
replay again with exactly 27,120 omissions. It also passed the accelerated
rollover and two full periods of disjoint keys.

#### When the row counts settle

The kernel can update a row while the job scans the maps. Live counts and
completion times can therefore differ for one poll. To test the first
settled sample, we recorded when the clients had finished and the kernel
pending map was empty. We then checked the first scan that **started**
after that point against the client records.

| Poll interval | Scan started after drain | Scan duration | Retained completions | Rows |
|---|---:|---:|---:|---:|
| 1 second | 490 ms | 63 µs | 25 | 23 |
| 10 seconds | 7.382 s | 110 µs | 25 | 23 |

Both runs matched every grouping key and count, with no omissions or
unknown outcomes. First and last completion times fell within each group's
client activity range with a 120 ms allowance for scheduling and timestamp
conversion. The 13 successful connections appeared only in the charts.
The delay to the first settled scan depends on when the workload ends
in the poll cycle.

#### Job and access checks

- A private Linux time namespace advanced the process boot clock by 3,700
  seconds. Before the offset correction the kernel counted 1,024 refusals
  but the reader evicted the current row. With the correction in
  `590f5abc52`, both repeated native runs retained the row with the expected
  count. The reader also checks freshness using elapsed boot time so a
  backward wall-clock adjustment cannot extend retention.
- PID-only jobs stayed PID-only with the option omitted, false or null.
  Invalid text was rejected. With a required outcome hook deliberately
  unavailable, Dynamic Configuration accepted the combined update with
  HTTP 202, then reported a failed job. Restoring PID-only mode recovered.
- Injecting a failure on the fifth counter read made the Function return
  503 without stale rows. The next successful poll accounted for all five
  refusals. Disabling the job withdrew the Function. Re-enabling counted
  one new refusal, and an Agent restart returned an empty window.
- The installed unclaimed Agent forwarded signed-out requests with
  anonymous permission. The Function denied both info and data with 403.
  The plugin protocol tests rejected missing sign-in, same-Space or
  sensitive access and accepted the full mask. The permission tests used
  synthetic identities at the plugin boundary, without a live Cloud login.

#### Finding failures after exit

In six service incidents, each worker made 18 unsuccessful attempts and
exited before the first query. We removed three of the cgroups before that
query. All six names and all 108 completions were still visible 600 seconds
after the last exit. The backlog cases showed listener overflow and recovery
in the independent fixture. Their client sockets closed while pending, with
no evidence of a kernel timeout.

On the builder, we kept new failures and Function calls running across two
real 15-minute boundaries. An initial workload filled all slots. A second
workload had five omissions before the first boundary and was visible at the
first fresh poll after it. The old loss counts still appeared. After the
second boundary, the 4,095 one-off groups had expired. Each active workload
had one row with 215 attempts. Six requests near the two boundaries returned
503 while waiting for a fresh poll. The worker rows were filtered by cgroup
and network namespace. Background traffic affected the node-wide counters,
so we used the quiet guest for the exact loss comparison.

Dashboard 7.142.0 rendered captured Agent responses in an offline browser
with a synthetic permitted role. From the outcome chart, **Live** on the
same node showed the matching six-refusal row. The dashboard ignored a
generic message on an empty table. Its retention notice showed the bounds,
age, pending count and both loss counters with zero or 4,096 results. Idle
and pending-only were visibly different. We verified both scan timestamps
and the one-poll warning in the idle, pending-only, settled and 4,096-row
partial responses. The notice follows the rows and can require scrolling.

#### Cost of recent failure detail

We compared tracing off, the private chart-only build of `2831336c44`
and the development plugin with failure details at `9cb8c1ea03`. Two balanced
series on the same Debian builder rotated all three configurations, with
six comparisons per workload and path. The 180 trials included idle. Both
endpoints ran on this kernel.
The plugin polled once a second, with no Function requests in these trials.

| Workload | Total CPU off / charts / full (µs per attempt) | Full vs charts p95 | Full vs off p95 | Full vs charts throughput |
|---|---:|---:|---:|---:|
| Loopback, 10,000 successes/s | 62.98 / 65.78 / 64.52 | −3.9% | +9.9% | <0.1% |
| Loopback, 50,000 refusals/s | 24.82 / 26.95 / 28.33 | +8.9% | +19.6% | <0.1% |
| Loopback, mixed | 33.69 / 38.08 / 38.45 | +4.9% / +7.6% | +14.9% / +37.7% | <0.1% |
| Loopback, unpaced successes | 52.98 / 52.98 / 60.71 | +18.8% | +18.6% | −13.9% |
| Virtual link, 10,000 successes/s | 63.72 / 70.80 / 68.67 | −0.8% | +21.3% | <0.1% |
| Virtual link, 50,000 refusals/s | 26.18 / 28.74 / 32.58 | +10.2% | +29.3% | <0.1% |
| Virtual link, mixed | 38.35 / 37.50 / 42.33 | +3.0% / +24.6% | +9.8% / +18.1% | <0.1% |
| Virtual link, unpaced successes | 54.39 / 60.71 / 58.17 | +2.0% | +8.0% | +0.9% |

Total CPU is the median client, peer and plugin CPU combined. The changes
are medians of paired deltas. Mixed p95 reports successes then refusals.
Negative differences in the paced success cases varied between runs and
do not demonstrate a speedup. We observed no unknown outcomes or omissions
in these timing trials. Idle plugin CPU was 0.19–0.24% of one core for the
chart-only build and 0.22–0.23% for the full build.

The incremental cost crossed our 5% investigation threshold in both
series for unpaced loopback throughput and p95, and for virtual-link
refusal p95. At a paced rate, the client can meet its target despite higher
latency. We separately enabled kernel program statistics and subtracted
idle runtime across three paired runs. BPF time is already part of the
client and peer CPU figures.

| Workload | Charts only (µs/attempt) | Full (µs/attempt) | Median paired increase |
|---|---:|---:|---:|
| Loopback, 10,000 successes/s | 2.24 | 3.07 | 0.71 |
| Loopback, 50,000 refusals/s | 1.79 | 2.37 | 0.55 |
| Virtual link, 10,000 successes/s | 2.77 | 2.85 | 0.24 |
| Virtual link, 50,000 refusals/s | 1.68 | 2.61 | 0.90 |

The full loopback success profiles ranged from 2.75 to 3.91 µs per attempt,
straddling the 3 µs investigation threshold. For those successes, median
IPv4 entry time went from 0.69 to 1.13 µs and state transition time from
0.99 to 1.32 µs. On entry, even an eventual success needs enough identifying
data to attribute a later failure. The measurements do not isolate the cost
of an individual helper.

#### Repeated Function requests at capacity

With 4,096 groups retained, we alternated three runs each with and without
batches of four simultaneous Function requests. Clients offered 10,000
refusals/s to already admitted destinations. The test driver waited 140 ms
between batches. This measures sustained pressure on the plugin protocol.
We did not measure a single dashboard session in this test.

| Measurement | Loopback | Virtual link |
|---|---:|---:|
| Successful responses | 192 / 192 | 196 / 196 |
| Response size | 709,498 B | 717,690 B |
| Median / p95 response time | 107 / 191 ms | 102 / 162 ms |
| Plugin CPU without / with requests, idle workload | 1.0% / 36.3% of a core | 1.45% / 38.3% |
| Plugin CPU without / with requests, active workload | 0.86 / 40.60 µs per attempt | 1.06 / 38.04 µs per attempt |
| Poll p95 without / with requests | 15 / 110 ms | 14 / 87 ms |

All 388 responses succeeded. There were nine active polls for each p95
measurement, so p95 was also the maximum. The largest source sample
interval was 1.048 seconds.

In a separate trial on each path, the harness stopped reading the plugin
pipe while clients offered 25,000 refusals at 12,500/s. The pauses lasted
2.05–2.07 seconds. The largest sample interval reached 1.87 seconds at
source and 2.67 seconds on the wire. No sample failed. Both trials accounted
for all 25,000 additional refusals. The next response took 54–59 ms.
This test does not establish how a slow HTTP client would affect an Agent.

Kernel-reported locked map memory went from 331,728 to 3,133,584 bytes,
including the spare rotation bank. Peak plugin RSS during the pressure
check was about 50 MiB. Keep the feature opt-in. On busy nodes, measure
both application latency and how often clients fetch full results.

#### Repeat after the timing review

We repeated four workloads in 72 timed trials and ran 24 separate profiles
after changing the activation gauge and tagging loss counts with their
period. The final clock-offset correction affects startup and sample timing.
The additional atomic loss update only runs on loss. The timed trials did
not exercise that loss path.

| Workload | Full vs charts p95 | Full vs off p95 | BPF CPU charts / full (µs per attempt) |
|---|---:|---:|---:|
| Loopback, 10,000 successes/s | +11.4% | +29.6% | 2.01 / 2.60 |
| Virtual link, 10,000 successes/s | −0.02% across mixed series | +15.9% | 2.06 / 2.65 |
| Virtual link, 50,000 refusals/s | +8.5% | +26.1% | 1.61 / 2.42 |
| Loopback, unpaced successes | −4.8% | +19.5% | unpaced workload not profiled |

The clearest additional cost of failure detail was the virtual-link refusal
p95. It rose in both series of both comparisons with the chart-only build.
The earlier 13.9% unpaced loopback throughput drop relative to charts did
not repeat. Compared with tracing off, throughput was 16.5% lower in the
first comparison and 13.4% lower in the repeat. The repeat kept median BPF
time below 3 µs per attempt. Locked map memory was 3,133,192 bytes with
details and 331,728 bytes with charts alone. These results do not establish
a general bound for other kernels or machines.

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

The ring lost events in two of eight 14-worker bursts and three of eight 15-worker bursts. Its missing worker records accounted for the entire measured ring reservation deficit in each burst. Neither return probe reported misses. In the adjacent five-second idle controls, median collector CPU was 29.21 and 30.63 ms per wall-second for the ring at 14 and 15 workers, respectively. The arena used 0.39 and 0.41 ms per wall-second. The arena consumed less CPU while delivering far fewer records. Keep the native ring and its existing cumulative PID-map fallback on ringless kernels.

Two controls show where the loss occurred:

- **One worker, host-only versus PID collection.** Six matched blocks on two vCPUs each issued 180,000 opens and 180,000 closes in six seconds. Steady traffic issued 600 pairs every 20 ms. Bursty traffic issued 60,000 pairs every two seconds. All 12 PID runs agreed with the worker and cgroup totals. Integrating the app charts differed by at most 0.008 calls per action. Median worker/collector CPU seconds per million calls rose from 2.803/0.046 to 7.045/3.530 for steady traffic and from 2.601/0.039 to 9.240/3.317 for bursts. Collector CPU included a 12.5-second work-and-drain window.
- **Concurrency ramp.** An earlier ramp saw no loss through 13 workers. At 14 workers, one of three bursts lost 60,712 events. The workers completed 840,000 opens and 840,000 closes. The PID rows and cgroup charts counted 809,644 of each, and the app chart integrals were 809,644.04 and 809,643.96. At 15 workers one of five bursts lost 26,143 events. Both affected runs sampled the ring with only 16 bytes free. Two longer 15-worker runs and three 24-worker runs on the same 16 vCPUs were lossless. Worker count or mean rate alone did not predict overflow.

### File descriptor counts when an idle PID moves between cgroups

On `master` at `37a1a067dc`, delaying one publication preserved the stationary worker's total. Moving the idle worker after the fifth cgroup poll made the two cgroup charts report **1,100 opens and 1,100 closes** for a burst of 600 opens and 600 closes.

An eight-vCPU Debian 13 amd64 guest on Linux 6.12.111 ran the Agent, `apps.plugin` and `ebpf-dev.plugin` built from that revision. One worker opened `/dev/null` and closed the descriptor 600 times in the source cgroup, then stayed idle. The Go fd writer published every six seconds. The app and cgroup readers polled every second. Pausing the writer just before its next scheduled publication extended the gap to 11.65–11.71 seconds in all four trials. The table gives totals per trial. Each case ran twice, reversing the order in the second pair. In the move trials the worker stayed in the destination through the last nonzero sample.

| Worker placement | PID row, opens / closes | App | Source cgroup | Destination cgroup | Cgroups combined |
| --- | ---: | ---: | ---: | ---: | ---: |
| Stationary | 600 / 600 | 600 / 600 | 600 / 600 | 0 / 0 | 600 / 600 |
| Moved after poll 5 | 600 / 600 | 600 / 600 | 500 / 500 | 600 / 600 | 1,100 / 1,100 |

The app's cumulative counters advanced once. With the worker stationary, the source reported 100 opens/s and 100 closes/s for six polls. With the move, the source reported five such polls and the destination reported six more. Summing the Agent's stored one-second rates through the return to zero reproduced every app and cgroup total in the table. Independent per-PID kernel probes counted 600 opens and 600 closes and saw no further calls from the worker. Semaphore-protected reads showed the same publication, PID row bytes and fd timestamp across the move and the missed deadline.

At the tested master revision, the Agent's cgroup fd reader tracked the last timestamp and rate expiry separately for each PID and cgroup. When the destination first saw that timestamp, it started a full six-poll window for the same interval. The app reader remembered the timestamp per PID. [Cgroup rate tracking](https://github.com/netdata/netdata/blob/37a1a067dc5a97d4613144c09624a62a02a64016/src/collectors/cgroups.plugin/cgroup_ebpfgo_fd.c#L34-L49) · [Rate expiry](https://github.com/netdata/netdata/blob/37a1a067dc5a97d4613144c09624a62a02a64016/src/collectors/cgroups.plugin/cgroup_ebpfgo_fd.c#L148-L170) · [App reader](https://github.com/netdata/netdata/blob/37a1a067dc5a97d4613144c09624a62a02a64016/src/collectors/apps.plugin/apps_ebpf_shared_memory.c#L209-L244)

#### After the cgroup fd reader fix

With the cgroup reader at `1d5eb4df3e`, **the two cgroups combined reported 600 opens and 600 closes in all four trials**. We repeated the stationary and late-move cases twice with the same Debian fixture, `apps.plugin` and Go fd writer. In each stationary trial the source reported 600 of each and the destination zero. In each move trial the source reported 500 of each over polls 1–5. The destination reported the remaining 100 of each on poll 6 and zero thereafter. The stored one-second chart rates gave the same totals. The delayed publication arrived 11.653–11.656 seconds after the burst publication in all four trials. The protected PID row and timestamp stayed fixed through the missed deadline, and the app counted 600 of each exactly once.

The reader now remembers the expiry per PID. If membership lists overlap during a move, only the first group visited can report the PID's rate on that poll. The C regression covers call and error rates, a return after expiry while the old row is still published, and a fresh interval in the destination. It failed on the parent reader and passed with the fix. [Cgroup fd regression](../../../collectors/cgroups.plugin/tests/test_cgroup_ebpfgo_fd_rate.c)

### Directory-cache lookups

Revision `2f44b18a70`. First, four pinned workers each issued 256 paced operations per test case. A warmed relative `fstatat` produced one reference. An `unlinkat` of a fresh absent name produced one slow lookup and one miss. A `mkdirat` on an existing directory produced one slow hit. With three warmed stats per absent unlink, both the per-CPU kernel counters and the published PID rows reported **192 references, 64 slow lookups and 64 misses per worker**. A slow miss consumes one queue record. The resulting dcstat hit ratio was 66⅔%, calculated as `100 × max(0, references − misses) / references`.

Eight matched pairs per cohort repeated that mix without pacing, 120,000 calls per worker. Half targeted a start 120 ms after publication and half targeted 1,970 ms. The CPU columns give median process CPU seconds per million completed worker lookups over a seven-second work-and-drain window, including idle CPU. Ratio errors use summed counters before integer chart rounding and are expressed in percentage points. A PID burst with zero published references has no measurable ratio.

| Workers | Backend | Published / expected events | Pooled ratio error | Worst PID ratio error | PID bursts without a ratio | Worker CPU s/M | Collector CPU s/M |
|--------:|---------|----------------------------:|-------------------:|---------------------:|---------------------------:|---------------:|------------------:|
| 4 | Native ring | 3,840,000 / 3,840,000 | 0 | 0 | 0 / 32 | 4.786 | 1.145 |
| 4 | Shipped arena | 8,168 / 3,840,000 | +0.065 | 0.667 | 0 / 32 | 2.684 | 0.0100 |
| 14 | Native ring | 13,439,997 / 13,440,000 | +0.000017 | 0.00111 | 0 / 112 | 7.992 | 0.475 |
| 14 | Shipped arena | 8,116 / 13,440,000 | +0.524 | 4.762 | 7 / 112 | 3.261 | 0.0026 |
| 15 | Native ring | 14,400,000 / 14,400,000 | 0 | 0 | 0 / 120 | 8.842 | 0.373 |
| 15 | Shipped arena | 8,168 / 14,400,000 | +0.412 | 3.333 | 3 / 120 | 3.337 | 0.0025 |

The ring missed one reference and two slow misses in a single 14-worker burst, exactly matching the kernel reservation deficit. The arena published only 24,452 of 31.68 million worker events. Its drop counter reconciled with attempted minus accepted reservations in every trial. Sampling a small part of the interleaved mix was enough to keep its pooled ratio within 0.524 points of the target. In adjacent three-second idle controls, the ring collector used 29.42, 27.60 and 30.49 CPU ms per wall-second at 4, 14 and 15 workers. The arena used 0.39, 0.37 and 0.36. Keep the dcstat ring on supported kernels and its cumulative per-PID map fallback on ringless kernels.

### Directory-cache counts when an idle PID moves between cgroups

On `master` at `97c551f829`, **the app counted one burst and the two cgroups combined counted it twice** in both live trials. An eight-vCPU Debian 13 amd64 guest on Linux 6.12.111 ran the Agent, `apps.plugin` and `ebpf-dev.plugin` built from that revision. The dcstat ring writer published every six seconds. The app and cgroup readers polled every second.

Both cgroups had previously held the same worker. In each trial it issued 192 successful warm relative `fstatat` calls and 64 absent-name `unlinkat` calls in the source cgroup. Independent PID-filtered kernel probes and the published PID row agreed on 192 references, 64 slow lookups and 64 misses. After the source counted the burst, the idle worker stayed there for another poll, moved to the destination for one observed poll and returned before the next publication. Semaphore-protected reads showed the same PID row bytes and collection timestamp throughout the move. The kernel probes recorded no further worker lookups.

| Reader poll | App references / slow / misses | Source cgroup | Destination cgroup |
| --- | ---: | ---: | ---: |
| Source first sees the interval | 192 / 64 / 64 | 192 / 64 / 64 | 0 / 0 / 0 |
| Worker stays in source | 0 / 0 / 0 | 0 / 0 / 0 | 0 / 0 / 0 |
| Worker moves to destination | 0 / 0 / 0 | 0 / 0 / 0 | 192 / 64 / 64 |
| Worker returns to source | 0 / 0 / 0 | 0 / 0 / 0 | 0 / 0 / 0 |
| Two further polls in source (each) | 0 / 0 / 0 | 0 / 0 / 0 | 0 / 0 / 0 |
| **Total over the six-second publication, per trial** | **192 / 64 / 64** | **192 / 64 / 64** | **192 / 64 / 64** |

The destination replay raised the combined cgroup count to **384 references, 128 slow lookups and 128 misses**. Both nonzero cgroup samples showed a 66% hit ratio, which hid the duplicate. On the first poll of a fresh publication after each return, the app and source recorded the new burst of 96 / 32 / 32 and the destination recorded zero.

A local control using the same revision's production accumulation functions reproduced the live poll sequence with a fixed in-memory v6 row. At that revision `apps.plugin` remembered the consumed timestamp per PID. Each cgroup remembered its own latest timestamp, so the destination counted a row the source had already consumed. The source retained its timestamp while empty, which explains the zero on return. [App reader](https://github.com/netdata/netdata/blob/97c551f829364f460da01966737ecdc08ce8cf05/src/collectors/apps.plugin/apps_ebpf_shared_memory.c#L151-L190) · [Cgroup reader](https://github.com/netdata/netdata/blob/97c551f829364f460da01966737ecdc08ce8cf05/src/collectors/cgroups.plugin/cgroup_ebpfgo_dcstat.c#L30-L89)

#### After the per-PID fix

With the Agent's cgroup reader at `4eb966073a`, **both cgroups combined counted 192 references, 64 slow lookups and 64 misses per trial**, matching the worker and the app. We repeated the two Debian trials with the same guest fixture and the baseline `apps.plugin` and `ebpf-dev.plugin` binaries. In each trial the source counted the burst on the first of six one-second polls. The destination recorded zero on its one poll with the idle worker, and the return added zero. All six protected resamples matched the original publication, including the PID row and its timestamp. A fresh burst after the return registered 96 / 32 / 32 in the source and app and zero in the destination.

The reader now remembers the consumed timestamp per PID across cgroups. A temporary gap in monitored membership retains the record while the interval remains published. The C regression also checks a fresh interval in the destination, a PID appearing in overlapping membership lists, and a previously unseen interval older than a peer's. The parent reader failed those duplicate and lagging-PID checks. The fixed reader passed them on Debian. [Cgroup dcstat regression](../../../collectors/cgroups.plugin/tests/test_cgroup_ebpfgo_dcstat.c)

### Detecting dcstat loss during continuous load

The [on-demand loss check](dcstat-ring-loss.md) reads the host's reference and slow-lookup counters and the ring's producer and consumer positions. Each reference or slow lookup attempts one reservation. For the compact record, a successful reservation advances the producer position by 24 bytes. Comparing two stable, drained boundaries gives the number of failed reservations across the whole job. In an earlier control, four workers issued 480,000 lookups and all were published with unrestricted collector CPU. At a collector quota of 10 ms per 100 ms, 197,779 reservations failed and the published workers accounted for all 282,221 accepted records. That check established the count after the workload stopped. [Original kernel experiment](https://github.com/netdata/netdata/pull/25136)

On December 5, revision `f3d8dc5bdf`, a 16-vCPU Debian 13 amd64 guest on Linux 6.12.111 ran the installed Agent with dcstat PID collection enabled. Four long-lived workers ran the calibrated mix of three warm `fstatat` calls per absent-name `unlinkat`. Each ran on its own CPU through 12 seconds of unrestricted collection, 16 seconds with a CPU quota on the collector alone, and 16 seconds of unrestricted recovery. The workers stayed alive for at least ten seconds after their final lookup so the same PID rows could publish and drain.

The documented probe ran at one-second intervals on the same maps. A reading requires two identical snapshots, at least 10 ms apart, with the consumer caught up to the producer. Each invocation gets 20 attempts. We timed detection at the first returned loss count above that run’s drained baseline. We also sampled ring positions and host counters every 20 ms and checked fresh v6 publication deltas against each worker's completed calls.

A control with at least 50 µs between each worker's calls and a collector quota of 1 ms per 100 ms throttled the collector in all 160 quota periods. All 43 probe invocations that started and finished during the continuous workload returned no stable sample. After drain, all 1,943,880 worker events were present in the PID rows, and the host recorded 2,422,305 attempts and 2,422,305 accepted records including background activity. The collector kept up across quota periods in this run.

The two overload runs used a minimum spacing of 30 µs per worker and limited the collector to 1 ms per **1,000 ms** for the throttled phase. The collector exhausted its quota in all 16 periods of each run. All four workers made progress in every full second through both quota changes. Both runs used the same collector, map IDs and workers. Losses below are increases above each run’s drained baseline.

| Run | Host attempts | Ring accepts | Failed reservations | Worker calls | Worker events published | Missing worker events | Background loss |
|----:|--------------:|-------------:|--------------------:|-------------:|------------------------:|----------------------:|----------------:|
| 1 | 2,517,781 | 1,798,610 | 719,171 | 2,299,350 | 1,639,494 | 659,856 | 59,315 |
| 2 | 2,481,396 | 1,716,619 | 764,777 | 2,263,525 | 1,557,314 | 706,211 | 58,566 |

The ring reached 1,048,560 bytes occupied in both runs. The independent 20 ms samples first showed a sustained surplus of attempts over accepts at **0.943 s** and **0.977 s** after throttling began (at least 64 excess attempts in three successive reads). These reads are asynchronous and only approximate the onset of loss. After CPU was restored, the first observed empty ring came at **39 ms** and **119 ms**. Lookups continued for the full recovery period.

In each run, **all 43 polls that started and finished while workers were issuing lookups returned no stable sample**. By phase at poll start, 12/12 were unavailable before the quota, 16/16 during throttling and 15/16 during recovery. The remaining recovery poll completed after the final lookup. It was the first to report increased loss, at 32.020 s and 32.015 s after throttling began, 16.019 s and 16.017 s after CPU was restored, and 21 ms and 18 ms after the final lookup, respectively. The 20 ms observer could see the ring empty briefly during recovery. The one-second diagnostic needed it to stay drained across two unchanged snapshots.

All ten polls started after the workers stopped in each run returned the same cumulative loss, 719,171 after the first run and 1,483,948 after the second. The fresh worker PID rows independently showed the worker deficits in the table. The remaining loss belongs to background activity in the guest, which includes pathname lookups from launching the diagnostic. This workload demonstrates that the on-demand check can verify loss after traffic subsides and can remain unavailable throughout an active incident.

### Live metric for failed dcstat ring reservations

The benchmark ran on `master` at `f3d8dc5bdf` with the dcstat change published in `7093d31b41`. Both dcstat ring probes count failed reservations per CPU. The chart `ebpf.dcstat_pid_ring_drops` reports its whole-job rate in `dropped` (events/s). Host-only dcstat and the ringless PID map omit the chart. The independent drained check above still uses only attempted lookups and ring positions.

The same Debian 13 amd64 guest configuration on kernel 6.12.111 repeated the four-worker control and two overload runs. Each worker issued the calibrated lookup mix throughout 12 seconds of unrestricted collection, 16 seconds under a collector-only quota and 16 seconds of recovery. The collector sampled every two seconds. We polled the installed Agent once per second for the latest stored rate and the raw cumulative sample. Detection time starts when the collector quota took effect and ends when the Agent returned a fresh positive rate. Final comparisons use distinct raw collection timestamps after drain.

| Run | Host attempts | Ring accepts | Failed reservations | Increase in raw Agent counter | First positive Agent rate | Observed after throttle began |
|-----|--------------:|-------------:|--------------------:|------------------------------:|--------------------------:|------------------------------:|
| Control, 1 ms CPU per 100 ms | 2,141,569 | 2,141,569 | 0 | 0 | 0 events/s throughout | — |
| Overload 1, 1 ms CPU per second | 2,466,286 | 1,785,825 | 680,461 | 680,461 | 27,345 events/s | 4.98 s |
| Overload 2, 1 ms CPU per second | 2,332,394 | 1,707,361 | 625,033 | 625,033 | 17,515 events/s | 5.99 s |

All 44 once-per-second polls started during each workload returned a numeric rate. Direct reads of the kernel counter first observed loss 1.00 s and 1.08 s after throttling began. All four workers made progress around each positive Agent observation. The collector still had 11.02 s and 10.01 s of throttling left in the two runs. The earlier on-demand diagnostic ran alongside the metric and returned no stable sample on all 43 polls completed entirely under load in each overload run.

After drain, five fresh Agent samples per run agreed with the sum of all 16 per-CPU slots and with the independent attempted-minus-accepted total. The same attachment carried the counter from zero to 680,461 and then to 1,305,494. The four worker PID rows were short by 624,622 and 582,373 events. The remaining 55,839 and 42,660 failures came from other guest activity. The rate chart showed loss during active traffic in both runs. Its update time includes the collector cadence, available CPU, and the one-second polling interval.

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

**Transport decision.** Keep native process maps for cachestat and socket on amd64 and arm64. Cachestat retains the released per-thread fallback on other architectures. The native maps aggregate in the kernel and do not need a queue entry for every operation. We skipped further arena comparisons for those two jobs after the fd and dcstat results. Their arena loss rates remain unmeasured. Revisit transport if a representative deployment shows map exhaustion, contention or excessive CPU. The native dcstat PID ring now reports failed reservations as `ebpf.dcstat_pid_ring_drops`.

### Page-cache hit ratios across worker exits and cgroup moves

On revision `7b5f31a150`, an 8-vCPU Debian 13 amd64 guest on Linux 6.12.111 ran three ext4 readers in one app. The source and destination cgroups each had one permanent worker. A third worker in the source cgroup accumulated a cold-heavy history, then exited or moved to the destination while both permanent workers kept their membership. In the transition interval each permanent worker completed **768 warm and 256 cold reads**. The third worker issued no fixture reads in that interval.

The workers checked page residency before and after each burst. Independent probes counted all four cachestat hooks by worker PID, including after the last requested read. We matched two-second v6 publications with timestamped, as-collected samples from the one-second app and cgroup charts. We verified the loaded maps for three configurations. Each ran each scenario twice, once with normal reader scheduling and once with the Agent and apps briefly paused across the membership change and publication.

| Writer and event | App hit ratio | Source cgroup | Destination cgroup |
|------------------|--------------:|--------------:|-------------------:|
| Expected from the two permanent workers | 75% | 75% | 75% |
| Development writer, exit | 100% | 100% | 75% |
| Development writer, move | 75% | 100% | 36% |
| Shipped default buffer, exit | 100% | 100% | 75% |
| Shipped default buffer, move | 75% | 100% | 37% |
| Shipped base object, exit | 100% | 75% normal / 100% paused | 75% |
| Shipped base object, move | 75% | 100% | 37% |

The table gives the first chart sample after the transition publication. In the normally scheduled base-object exit, the source cgroup sampled the membership change before the new publication. Each exit also generated **154 additional access hooks** on the departing PID, with zero cache insertions. Including those hooks gives an event-time ratio of **76.75% for the app** (1,690 hits, 512 misses) and **78.27% for the source** (922 hits, 256 misses). The mover generated zero hooks during migration, so 75% is the reference for that entire interval under either membership.

With both the development writer and the shipped default buffer, the app counted 1,536 hits and 512 misses and each cgroup counted 768 and 256 in every transition sample. A fixed-membership control with a cold-heavy third worker produced the expected 30% for the app, 22% for the source and 75% for the destination in all eight runs. For both writers, all three ratios returned to 75% on the next active publication. One publication later, the shipped buffer omitted the idle mover from both migration runs. Its app and destination ratios rose to 100% again while their hit and miss counts still gave 75%. With the development writer, both recovery publications matched in every scope. Its cgroups also showed a separate startup effect. Both initially displayed 0% on their first counted 75% interval while initializing their cumulative baseline.

At the tested revision, the shared readers subtracted consecutive sums of **current members’ cumulative counters**. On exit, removing the third worker’s history made the aggregate decrease. The readers clamped the decrease to zero and reported 100% despite fresh misses. On migration, the destination included the incoming worker’s earlier reads, and app membership stayed constant. The same readers already consumed stamped per-PID interval counts for their hit and miss charts. [App aggregation at the baseline](https://github.com/netdata/netdata/blob/7b5f31a150ece6ce15f4c80fab57afda5736c1c3/src/collectors/apps.plugin/apps_ebpf_shared_memory.c) · [Cgroup aggregation at the baseline](https://github.com/netdata/netdata/blob/7b5f31a150ece6ce15f4c80fab57afda5736c1c3/src/collectors/cgroups.plugin/cgroup_ebpfgo_cachestat.c)

Selecting the shipped base object with `ebpf co-re tracing = probe` exposed a separate freshness problem under fixed membership. The loaded `cstat_pid` per-CPU hash stamped new entries at creation. Worker timestamps stayed constant as their counters advanced. All four runs omitted every worker row in two active publications, one before and one after the transition. In all four transition samples the two permanent workers had the expected v6 hit and miss deltas, yet both cgroups counted zero hits and zero misses. At that revision, the cgroup reader accepted interval counts only when the PID timestamp exceeded the cgroup’s previous watermark. On the second publication after the transition, both cgroups again counted 768 hits and 256 misses, but each reported 0% as it reinitialized its baseline. [Shipped writer’s timestamp and stale-row handling](../../../collectors/ebpf.plugin/ebpfgo.plugin/cachestat_shared_memory.go)

#### After the shared reader fix

We repeated all 12 Debian cases with the original writer binaries and workloads. The tested build was `0d2847512b` on top of master `7b5f31a150`. Its reader code and regression tests match published commit [`b52f03a18c`](https://github.com/netdata/netdata/commit/b52f03a18c96f6980799c0e6463f11c0101c5b7e). Of 216 scope intervals checked, 200 had charts. Every reported percentage agreed with the hits and misses its reader accepted in that interval, including the 100% convention for zero hits and zero misses.

- **Development writer and shipped default buffer.** Across both exits and moves, the app reported **75%** on 1,536 hits and 512 misses. Each cgroup reported **75%** on 768 hits and 256 misses. All 24 transition readings and both subsequent active publications matched the workers. The mixed control still gave 30% for the app, 22% for the source and 75% for the destination. The source and destination also reported 75% on their first counted 75% interval. The 154 extra access hooks during each exit belonged to the departing PID and were absent from the readers’ accepted counts.
- **Shipped base object.** The app also reported **75%** at each transition. The cgroup reader rejected the fixed-stamp rows, so both cgroups reported **100% on zero hits and zero misses** while each permanent worker recorded 768 hits and 256 misses. Both returned to 75% when they next accepted those counts. The 16 intervals without charts were the two early intervals in each cgroup across the four base-object runs, before the cgroups accepted their first activity.

### Page-cache counts when an idle worker leaves and returns between publications

On Debian 13 amd64 (Linux 6.12.111), the app counted each worker burst once. The two cgroups combined counted each burst **three times**. The development writer ran continuously at a six-second interval on master `9a1f58903e`. Apps and cgroups collected every second. Both cgroup charts were active before the test.

A single worker read known warm and cold pages in the source cgroup, then stayed idle. After the source counted the burst, one stationary poll returned zero new hits and misses. We moved the worker to the empty destination for exactly one observed poll and returned it to the now-empty source before the next publication. The destination counted the burst on arrival and the source counted it again on return.

All count pairs below are hits / misses over one publication. The app column uses the change in its cumulative counters. The cgroup columns sum the six one-second samples from each chart.

| Worker burst | Fixed PID timestamp (`ct`, ns since boot) | App | Source cgroup | Destination cgroup | Both cgroups |
| --- | ---: | ---: | ---: | ---: | ---: |
| 768 / 256 | 29,029,528,483 | 768 / 256 | 1,536 / 512 | 768 / 256 | 2,304 / 768 |
| 384 / 128 | 47,029,613,707 | 384 / 128 | 768 / 256 | 384 / 128 | 1,152 / 384 |

In each trial, six reads under the shared-memory semaphore confirmed that the publication header and all PID rows stayed byte-for-byte identical. Independent probes verified the worker's burst and recorded zero additional cache events during the moves. The worker returned 2.591 s and 2.569 s after publication, respectively. A fresh burst of 128 hits and 64 misses after each trial advanced the PID timestamp. Apps and the source each counted it once at the next active sample. The destination counted zero.

At the tested revision, apps remembered which sample each PID had contributed. The cgroup reader compared each PID timestamp with the maximum timestamp from that cgroup's previous membership. An empty poll reset that maximum to zero, so the same published counts qualified again when the worker entered. This experiment measured one worker moving between otherwise empty cgroups. [App sample check](https://github.com/netdata/netdata/blob/9a1f58903e20a37c5c331b22bf0149ea336a747d/src/collectors/apps.plugin/apps_ebpf_shared_memory.c#L32-L49) · [Cgroup timestamp check](https://github.com/netdata/netdata/blob/9a1f58903e20a37c5c331b22bf0149ea336a747d/src/collectors/cgroups.plugin/cgroup_ebpfgo_cachestat.c#L179-L226)

#### After tracking the last counted interval per PID

The cgroup reader at `554dec966d` identifies an interval by its PID, timestamp and both sets of cumulative counters. The first monitored cgroup that observes the interval counts it. A later move can change which cgroup receives the next interval. The tested reader and regression match the rebased implementation. [Published reader fix](https://github.com/netdata/netdata/commit/4e6e2e774f2322a6af0b16f990a7e499d2f7260b)

We reran both trials on Debian 13 amd64 with the patched Agent and apps binaries and the same development writer binary as the master run. The two cgroups combined counted each burst **once**. Every hit and miss stayed with the source, which had already counted the burst before the worker moved.

| Worker hits / misses | Fixed PID timestamp (ns since boot) | App | Source cgroup | Destination cgroup | Both cgroups |
| --- | ---: | ---: | ---: | ---: | ---: |
| 768 / 256 | 29,116,117,281 | 768 / 256 | 768 / 256 | 0 / 0 | 768 / 256 |
| 384 / 128 | 47,116,365,935 | 384 / 128 | 384 / 128 | 0 / 0 | 384 / 128 |

The worker spent one reader poll in the destination and returned 2.684 s and 2.708 s after publication, respectively. In each trial, six reads under the shared-memory semaphore found identical header and PID rows. Independent probes counted zero cache events during the moves. After each return, a fresh burst of 128 hits and 64 misses advanced the PID timestamp. Apps and the source counted it once, and the destination counted zero.

The C reader regression failed on parent `257a74324b`. The idle move added 10 hits, 81 misses and 2 dirty pages to the destination. In a separate poll, the reader missed 1 hit and 4 misses when the timestamp stayed fixed but the counters advanced. The same test passed with the fix on Linux arm64, including a fresh interval counted at the destination and a PID listed twice in one group and once in another. The apps cachestat regression also passed. [Cgroup reader regression](../../../collectors/cgroups.plugin/tests/test_cgroup_ebpfgo_cachestat.c)

### Socket collection faster than the shipped shared-memory publisher

The shipped `ebpf-go.plugin` elects a single publisher for the merged PID rows. With socket collecting every five seconds and cachestat publishing every ten, the shipped store at `b5be3f0dec` replaced the first socket delta with the second. Extending the reader's expiry can reproduce a steady rate, but cannot recover a burst overwritten before publication.

On Debian amd64 we supplied known per-PID counter readings to the shipped Go store, published through a private v6 shared-memory segment, and ran the stack's C cgroup socket reader against it. We integrated one-second chart inputs over each publication window. The fixture used distinct values for all ten socket fields. The table shows sent bytes.

| Socket / publisher interval | Traffic | Expected bytes | Before | With producer fix |
| --- | --- | ---: | ---: | ---: |
| 5 s / 10 s | Steady 100 B/s for 10 s | 1,000 | 500 | 1,000 |
| 1 s / 10 s | Steady 100 B/s for 10 s | 1,000 | 100 | 1,000 |
| 5 s / 10 s | 100 B in the first half, then idle | 100 | 0 | 100 |
| 5 s / 10 s | 100 B in the second half, then idle | 100 | 100 | 100 |
| 3 s / 10 s | Steady 100 B/s across three publications | 3,000 | 900 | 3,000 |

When the elected publisher is slower, the corrected producer accumulates each live PID's socket deltas until they are copied successfully. The exported divisor is the publisher's configured interval. At 3 s / 10 s the three publications carried 900, 900 and 1,200 B. A failed write can move earlier traffic into a later publication. A PID absent from a successful socket scan loses its pending data and baseline because v6 identifies the row by PID. Already-installed writers that export only the last socket sample need the producer fix to recover early bursts. [Producer regression tests](../../../collectors/ebpf.plugin/ebpfgo.plugin/socket_shared_memory_test.go)

The socket-only control still counted exactly 1 MiB across twelve one-second polls of a six-second row. The development writer also counted a single 100 B burst once during a ten-second publication stall with a one-second socket row and a ten-second header. It publishes independently on each contributor's update and advertises the longest active interval in the header. Extending expiry to that header interval would count the burst ten times. [Development writer](internal/pidshm/writer_linux.go)

A separate live run on Debian 6.12.111 confirmed the shipped binary elected the six-second cachestat publisher with socket configured at one second. The receiving peer read both 6,000 B warm-up sends, but the sender's merged row had zero in every socket field, including the divisor. A previous direct check of the released buffer object also recorded zero per-PID ring events for loopback and non-loopback TCP. This live run verified election only. The byte and call totals above come from the controlled producer-to-reader replay.

The IPv4, IPv6 and TCP/UDP call-rate changes use the same socket row and benefit from the producer fix. A separate replay of the shipped fd and dcstat stores found a similar pre-existing sampling limit. With two five-second samples between ten-second publications, they exposed 500 of 1,000 steady events, zero of an early 100-event burst and all 100 of a late one. The fd reader counted the same 500 stationary calls before and after the cgroup-move fix. Cachestat itself owns publication when enabled for these scopes. Its ratio follows the hit and miss counts the reader actually receives. [Shipped publisher election](../../../collectors/ebpf.plugin/ebpfgo.plugin/main.go) · [Cgroup fd reader](../../../collectors/cgroups.plugin/cgroup_ebpfgo_fd.c)

### Cgroup socket bandwidth after a delayed publication

On Debian 13 amd64 (Linux 6.12.111), master `37a1a067dc` charted a single 1 MiB TCP transfer as **1 MiB with normal publication and 2 MiB when the next publication was delayed**. We ran each case twice in reverse order. The sender stayed alone in its cgroup and the receiver stayed outside it on the same host. In every trial, the sender wrote and the receiver read exactly 1,048,576 bytes with matching payload hashes. Both endpoints then stayed connected and idle.

The development socket collector published every six seconds and the cgroup reader polled every second. After the transfer appeared in shared memory, we let the writer run normally or paused it through its next deadline. In all four trials, the kernel PID map and the semaphore-protected PID rows independently showed 1,048,576 bytes sent by the sender and received by the peer. The published rows covered six seconds.

| Next publication | Measured gaps in the two runs | Nonzero one-second samples per run | Bytes from stored outbound chart per run |
| --- | ---: | ---: | ---: |
| On time | 5.999 s, 6.001 s | 6 | 1,048,575.975 |
| Delayed | 11.653 s, 11.722 s | 12 | 2,097,151.950 |

We integrated the `sent` dimension of `cgroup.net_total_bandwidth` through its return to zero. Each nonzero one-second sample was 1,398.1013 kilobits/s. Multiplying the sum by 125 converts it to bytes. At full precision the raw chart inputs gave exactly 1 MiB and 2 MiB, respectively.

The cgroup reader sums the published PID byte deltas on every poll. The bandwidth chart uses the socket interval in its dimension divisor to convert that total to kilobits per second. During the missed deadline the publication timestamp and PID rows stayed fixed, and the endpoints and kernel counters showed no additional payload. The reader continued reporting the previous transfer’s rate for six extra polls, until the writer published again. [Socket PID delta and interval](https://github.com/netdata/netdata/blob/37a1a067dc5a97d4613144c09624a62a02a64016/src/go/plugin/ebpf/collector/socket/pids.go#L33-L55) · [Cgroup PID aggregation](https://github.com/netdata/netdata/blob/37a1a067dc5a97d4613144c09624a62a02a64016/src/collectors/cgroups.plugin/cgroup_ebpfgo_socket.c#L21-L50) · [Bandwidth chart conversion](https://github.com/netdata/netdata/blob/37a1a067dc5a97d4613144c09624a62a02a64016/src/collectors/cgroups.plugin/cgroup_ebpfgo_socket.c#L139-L158)

#### After expiring bandwidth from a delayed publication

With the patched Agent at `dc6e176844`, **all four Debian trials charted 1 MiB**. We repeated the normal and delayed cases twice with the same Go writer and TCP workload. The endpoints, kernel PID counters and protected PID rows each confirmed 1,048,576 bytes per transfer. All four runs had six positive one-second samples. The raw chart inputs integrated to exactly 1,048,576 bytes and the stored rates to 1,048,575.975 bytes.

The next publication arrived after 6.001 s and 6.000 s in the normal trials and after 11.653 s in both delayed trials. In each delayed trial, polls 7–12 reported zero outbound bandwidth while the protected snapshot still held the original 1 MiB row.

A later reader change at `8424cb059a` measures age during snapshot refresh and uses that age for every PID row in the poll. If the snapshot is at least as old as a PID row’s socket interval, that row contributes zero sent and received bytes, even if the PID first appears in the cgroup after expiry. A fresh publication with identical byte counts starts a new interval. The C regression failed on the parent reader and passed with the fix. [Cgroup reader regression](../../../collectors/cgroups.plugin/tests/test_cgroup_ebpfgo_socket_bandwidth.c)

The shipped Go writer can publish nonzero per-PID retransmit deltas. The development writer keeps the PID retransmit field at zero. The [outbound observer](#outbound-tcp-retransmissions) groups retries by connecting cgroup and peer separately. The cgroup reader aggregates TCP close deltas from both writers. The same expiry applies to both the retransmit and TCP close fields. [Shipped Go socket rows](../../../collectors/ebpf.plugin/ebpfgo.plugin/socket_shared_memory.go) · [Development socket rows](internal/pidshm/writer_linux.go)

The v6 timestamp belongs to the whole publication. When another module republishes a cached socket row, the reader sees the same bytes and interval it would see for a new socket sample with identical traffic. Such a publication can still extend the old rate. The Debian comparison used the socket collector as the sole publisher. [v6 socket row and snapshot header](../../../collectors/ebpf.plugin/ebpfgo.plugin/apps_ebpf_shared_pid_row.h) · [Development publisher’s retained samples](pidpublish/service.go)

### Outbound IPv4 TCP connections after a delayed publication

On Debian 13 amd64 (Linux 6.12.111), master `affc14d088` charted **60 connections in both normally scheduled trials, and 110 and 120 when the next publication was delayed**. In each trial a worker made 60 successful IPv4 TCP connections to a listening peer outside its cgroup, then stayed idle. The peer accepted the same 60 connections, matched by client and server port. The kernel probe counts calls to `tcp_v4_connect` at entry. All measured calls succeeded in this workload. [Per-PID IPv4 connect probe](https://github.com/netdata/netdata/blob/affc14d088c80813a52560b8be1527bcb566962f/src/go/plugin/ebpf/bpf/socket.bpf.c#L384-L390)

The development socket collector was the only publisher. After warming the worker and chart, we started each measured burst from a quiet publication. The worker stayed alone in its cgroup, and we polled once a second through the return to zero. For the delayed trials we paused the writer after it published the burst and resumed it after its next six-second deadline.

| Trial in run order | Time to next publication | Client connects | Server accepts | Kernel PID delta | Published PID delta | Nonzero one-second samples | Stored chart total |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Normal 1 | 6.000 s | 60 | 60 | 60 | 60 | 6 | 60 |
| Delayed 1 | 11.653 s | 60 | 60 | 60 | 60 | 11 | 110 |
| Delayed 2 | 11.846 s | 60 | 60 | 60 | 60 | 12 | 120 |
| Normal 2 | 6.000 s | 60 | 60 | 60 | 60 | 6 | 60 |

The protected PID row held 60 connects over six seconds. The cgroup reader applied that delta on every poll until the next publication, so each positive sample in `cgroup.net_conn_ipv4` was 10 connections/s. The replacement reached the reader before the twelfth poll in the first delayed trial and after it in the second. That one poll explains the difference between 110 and 120. Integrating the stored one-second rates agreed with the raw chart inputs in all four trials. The endpoint counts and the kernel’s IPv4 connect count stayed fixed throughout idle. [Cgroup socket aggregation](https://github.com/netdata/netdata/blob/affc14d088c80813a52560b8be1527bcb566962f/src/collectors/cgroups.plugin/cgroup_ebpfgo_socket.c#L35-L49) · [Outbound connection rate chart](https://github.com/netdata/netdata/blob/affc14d088c80813a52560b8be1527bcb566962f/src/collectors/cgroups.plugin/cgroup_ebpfgo_socket.c#L120-L125)

#### After expiring the IPv4 connection rate

With the patched Agent at `47da501053`, **the chart counted 60 connections in all four Debian trials**. We repeated the two publication schedules with the same Go writer and TCP workload. Each trial produced 60 client connects, 60 matching server accepts, a 60-connect kernel PID delta and a protected PID row with 60 connects over six seconds. The chart stored six one-second samples at 10 connections/s and then returned to zero.

The delayed publications arrived after 11.728 s and 11.653 s. In both runs, polls 7–11 returned zero while the original 60-connect PID row was still published. On the baseline reader the two delayed runs had charted 110 and 120 connects.

The cgroup reader counts a PID’s IPv4 connect delta while the age of the protected publication is less than the row’s socket interval. At expiry the PID contributes zero, even if the row still holds 60 connects or the PID has just joined the cgroup. The C regression failed on the parent reader and passed with the fix, including the exact expiry boundary, the fallback to the chart interval, and a fresh publication carrying the same count. Because v6 timestamps the merged snapshot, another module can still refresh the timestamp of a cached socket row. [Cgroup socket regression](../../../collectors/cgroups.plugin/tests/test_cgroup_ebpfgo_socket_bandwidth.c)

### Native IPv6 TCP connections after a delayed publication

On Debian 13 amd64 (Linux 6.12.111), master `38e53cd8d3` charted **60 outbound IPv6 connections in both normal trials and 120 in both delayed trials**. In each trial a worker made 60 successful TCP connections over `::1` to a listener outside its cgroup, then stayed idle. Both endpoints used IPv6-only sockets and reported the same 60 address and port pairs. The worker’s kernel IPv6 connect counter increased by 60, and its shared PID row published 60 connects for a six-second interval. The IPv4 connect counter and cgroup IPv4 chart stayed at zero. [Per-PID IPv6 connect probe](https://github.com/netdata/netdata/blob/38e53cd8d3699dbf47c57531038c7c06a6c04ab4/src/go/plugin/ebpf/bpf/socket.bpf.c#L399-L405)

| Next socket publication | Measured gaps | One-second samples at 10 connections/s per trial | Connections from the stored IPv6 chart per trial |
| --- | ---: | ---: | ---: |
| On time | 6.000017 s, 6.000176 s | 6 | 60 |
| Delayed | 11.734046 s, 11.718319 s | 12 | 120 |

The socket collector was the sole publisher. In the delayed trials we paused it after it published the burst, through its next deadline. On polls 7–12 the protected row and its timestamp stayed fixed. The endpoints and kernel counters also stayed fixed, but the cgroup reader continued to report 10 connections/s from that row. The first poll after the replacement publication returned zero. Integrating the stored one-second rates agreed with dividing the raw chart inputs by the six-second interval in all four trials. [Cgroup socket aggregation](https://github.com/netdata/netdata/blob/38e53cd8d3699dbf47c57531038c7c06a6c04ab4/src/collectors/cgroups.plugin/cgroup_ebpfgo_socket.c#L35-L49) · [Outbound IPv6 connection chart](https://github.com/netdata/netdata/blob/38e53cd8d3699dbf47c57531038c7c06a6c04ab4/src/collectors/cgroups.plugin/cgroup_ebpfgo_socket.c#L127-L132)

#### After expiring the IPv6 connection rate

With the patched Agent at `1c52e76baa`, **the chart counted 60 connections in all four Debian trials**. We repeated the native `::1` workload with the same Go writer and apps plugin as the baseline. In each trial, 60 client connects matched 60 accepts outside the cgroup, a kernel PID delta of 60 and a published PID row of 60 over six seconds. The chart stored six one-second samples at 10 connections/s, then returned to zero. The IPv4 control stayed at zero.

The next publication arrived after 5.999 s and 6.000 s in the normal trials and after 11.727 s and 11.654 s in the delayed trials. In both delayed trials, polls 7–11 reported zero while the original 60-connect row and its timestamp were still visible. The same workload had charted 120 connections in each delayed trial on master.

The regression checks distinct IPv4 and IPv6 counts at the exact expiry boundary, after a fresh publication with equal counts, when a PID joins after expiry, and when the socket interval falls back to the cgroup interval. Shared memory v6 timestamps the merged publication. Another module republishing a cached socket row can still extend its apparent lifetime. [Cgroup socket regression](../../../collectors/cgroups.plugin/tests/test_cgroup_ebpfgo_socket_bandwidth.c)

### Cgroup TCP and UDP call rates after a delayed publication

On Debian 13 amd64 (Linux 6.12.111), master `38e53cd8d3` counted each TCP and UDP send and receive delta once in both normal trials and twice in both delayed trials. One worker exchanged data over persistent IPv4 loopback sockets with a peer outside its cgroup. In every trial the worker made 60 TCP sends, 96 TCP reads, 132 UDP sends and 168 UDP receives, then went idle. Both endpoints verified the byte counts and payload digests in each direction. The TCP receive chart counts process-owned calls to `tcp_cleanup_rbuf`. The 96 reads produced between 109 and 144 such calls per trial. [TCP receive probe](https://github.com/netdata/netdata/blob/38e53cd8d3699dbf47c57531038c7c06a6c04ab4/src/go/plugin/ebpf/bpf/socket.bpf.c#L278-L293)

Each cell below shows the worker’s **kernel delta → stored chart total**, in calls. All sixteen kernel deltas matched the corresponding fields in the published PID row.

| Trial | Gap to next publication | TCP send | TCP receive cleanup | UDP send | UDP receive |
| --- | ---: | ---: | ---: | ---: | ---: |
| Normal 1 | 6.000060 s | 60 → 60 | 109 → 109 | 132 → 132 | 168 → 168 |
| Delayed 1 | 11.654074 s | 60 → 120 | 125 → 250 | 132 → 264 | 168 → 336 |
| Delayed 2 | 11.653500 s | 60 → 120 | 144 → 288 | 132 → 264 | 168 → 336 |
| Normal 2 | 6.000518 s | 60 → 60 | 114 → 114 | 132 → 132 | 168 → 168 |

The socket collector was the sole publisher. It published a six-second row after each burst. In the delayed trials we paused the writer through its next deadline. On polls 7–12 the published row and timestamp stayed fixed, the endpoints were idle, and the worker’s kernel counters stayed fixed. All four charts continued to report the previous rate until the first poll after the replacement publication. Each chart had six positive one-second samples in the normal trials and twelve in the delayed trials, followed by zero. The reader sums the same four deltas on every cgroup poll and divides each by the socket interval. [PID row construction](https://github.com/netdata/netdata/blob/38e53cd8d3699dbf47c57531038c7c06a6c04ab4/src/go/plugin/ebpf/collector/socket/pids.go#L50-L58) · [Cgroup socket aggregation](https://github.com/netdata/netdata/blob/38e53cd8d3699dbf47c57531038c7c06a6c04ab4/src/collectors/cgroups.plugin/cgroup_ebpfgo_socket.c#L35-L49)

Totals from the raw chart inputs matched the table exactly. Summing the one-second rates returned by the tier-0 API gave 109.00002 and 249.99996 TCP receive calls in the first two trials, shown rounded to whole calls above. The other fourteen stored totals were exact.

#### After expiring TCP and UDP call rates

With the patched Agent at `a1b95ab80a`, **all four charts counted each PID delta once in both normal and both delayed trials**. We repeated the combined workload with the same Go writer, apps plugin, endpoints and six-second socket interval. Each value below is the worker’s kernel delta, which matched the published PID count and the chart total to the nearest call.

| Trial | Gap to next publication | TCP send | TCP receive cleanup | UDP send | UDP receive |
| --- | ---: | ---: | ---: | ---: | ---: |
| Normal 1 | 5.999836 s | 60 | 124 | 132 | 168 |
| Delayed 1 | 11.654146 s | 60 | 106 | 132 | 168 |
| Delayed 2 | 11.932969 s | 60 | 108 | 132 | 168 |
| Normal 2 | 5.999339 s | 60 | 106 | 132 | 168 |

All sixteen raw chart totals matched the PID counts exactly. The sums of the stored one-second rates differed by at most 0.00002 calls. Each chart had six positive samples and then returned to zero. While the original burst row and its timestamp were still visible, all four charts reported zero on polls 7–11 in the first delayed trial and polls 7–12 in the second. Before the fix each delayed trial reported twice the PID count for every chart.

The grouped regression uses distinct counts for the four fields and checks the exact expiry boundary, a fresh publication with equal counts, late cgroup membership and interval fallback. It failed on the parent reader and passed with the fix. The replay used the socket collector as the sole publisher. Shared memory v6 timestamps the merged publication, so another module can refresh the timestamp of a cached socket row. [Cgroup socket regression](../../../collectors/cgroups.plugin/tests/test_cgroup_ebpfgo_socket_bandwidth.c)

## Short-lived workers and service restarts

**Use the unit journal to check for restarts and the supervisor's progress to check for retries.**
Counting nonzero exits or failed `execve` calls alone would have flagged successful work in these trials.

Two isolated Debian 13 amd64 guests (Linux 6.12.111, systemd 257 as PID 1) ran a test service that
attempted to start a short-lived helper five times per second. We used the Agent, apps.plugin and ebpf-dev.plugin
from `d1272732b755` and go.d.plugin from `226615b74c77`. We enabled `collect_pids` and `report_errors`
for the process job and collected unit state with [systemdunits](../go.d/collector/systemdunits/README.md).
Both jobs ran every second. The supervisor recorded each launch result and wrote a completion record
only when the job could advance.

### One supervisor, different outcomes

Each row covers 24 attempts under the same main PID in the first guest. We summed one-second service
rates including idle edges and compared them with the launch results, completion records and unit journal.
The unit stayed active throughout these attempts. Both scope capture failure rates stayed at zero.

| Helper check | Process starts | Task exits | Task creation errors | Supervisor result | Jobs completed |
| --- | ---: | ---: | ---: | --- | ---: |
| Required marker present | 24 | 24 | 0 | Status 0 | 24 |
| Optional marker absent | 24 | 24 | 0 | Status 1 | 24 |
| Required marker absent | 24 | 24 | 0 | Status 1 | 0 |
| Same missing requirement with logging | 24 | 24 | 0 | Status 1 | 0 |
| Service at its task limit | 0 | 0 | 24 | `EAGAIN` | 0 |
| Limit lifted and marker present | 24 | 24 | 0 | Status 0 | 24 |

The same `grep` command searched identical input in the two absent-marker cases. [Status 1](https://man7.org/linux/man-pages/man1/grep.1.html#EXIT_STATUS) meant no
match. The supervisor could accept that result for an optional check. For a required check it retried
the same job. Neither case produced a unit journal message until we added a supervisor summary.

With `pids.max` reduced from 128 to 1, the supervisor alone occupied the available slot. The service's
`pids.events` field `max` rose by 24. The existing `systemd.service.task_error` chart located the
failed creation attempts. We needed the controller counters and limit to explain them.

### A missing executable and a successful search

In the second guest we used a search path with a missing first candidate. In one trial the helper
was available in the second directory. In the other there was no second directory. Both trials showed
24 starts, 24 exits and zero task creation errors. Both produced 24 `execve` failures with `ENOENT`.
Kernel events paired by child PID showed a successful `execve` after each miss in the first trial.
All 24 jobs completed. In the second trial every child exited without a successful `execve` and no job
completed. The kernel trace was a lab reference. The process job does not report these calls.

### When the main process exited

After the worker trials we made the main process exit with status 17 three times per guest.
The unit journal recorded all six exits and scheduled restarts. In each guest, systemd's `NRestarts`
reached three. The one-second unit state chart sampled `activating` once in one guest and twice in
the other. Neither sampled `failed`. The current service had a new cgroup ID after the restarts.
Querying the earlier chart ID still returned the worker trials from Agent RAM in both guests.

These tests used a synthetic supervisor and short observation windows. They do not measure production
frequency, crash signals or the cost of collecting exit details. Revisit tracing when a recurring
incident lacks useful supervisor evidence and a bounded observation, such as a failed executable search
followed by exit, can distinguish the failing work from expected behavior and change the next action.

## Process lifecycle and System V shared memory between app scans

On Debian 13 amd64 (Linux 6.12.111, eight vCPUs), the Go process and SHM collectors on master `b6cb46929f` attributed every measured event to its cgroup. The app charts counted every event from children that apps.plugin classified. Children that lived entirely between two scans added zero to the app charts, even when their parent belonged to the monitored app.

Each case forked 32 single-threaded children in one cgroup. Each child created a private segment with `shmget`, attached with `shmat`, wrote one byte, detached with `shmdt` and removed it with `shmctl(IPC_RMID)`. A separate kernel trace verified all four successful returns and one process start, exit and deferred release per PID. For classified cohorts, the parent held the children until apps.plugin read each PID twice with the same birth time and finished publishing that scan. For the other cohorts, all 32 were born and reaped after one scan finished and before the next began.

Each chart total below is **per event**. For example, 32 means 32 starts, 32 exits, 32 releases and 32 calls to *each* of the four SHM syscalls. The SHM window spans the first `shmget` entry through the last `shmctl` return. In two fresh guests, the paced workload let one child run its SHM sequence about every 5 ms. Opening a common gate in the synchronized workload produced four overlapping SHM sequences across four vCPUs.

| Burst | Child seen by apps.plugin | SHM window, run 1 / run 2 | Host | App | Cgroup |
| --- | --- | ---: | ---: | ---: | ---: |
| Paced | Yes | 161.26 / 160.39 ms | 32 | 32 | 32 |
| Paced | No | 161.26 / 161.01 ms | 32 | 0 | 32 |
| Synchronized | Yes | 1.17 / 1.61 ms | 32 | 32 | 32 |
| Synchronized | No | 1.22 / 1.47 ms | 32 | 0 | 32 |

The chart deltas came from raw cumulative samples. The kernel trace and the collectors’ per-CPU host counters agreed in all eight cases. Thread starts stayed at zero. The last deferred release followed the last exit by 26–207 ms. Both 1 MiB rings drained before the final chart readings. All per-CPU activity and classification-witness loss counters stayed at zero, as did the process release-loss counter.

Account for warm-up before measuring idle. In a preliminary run, the app published the warm-up child’s four calls, exit and release during the first idle interval. Both final runs waited for two fresh scoped samples containing the full warm-up counts. The following idle interval added zero at every scope. [Process attribution](README.md#process-activity-by-workload) · [SHM attribution](README.md#system-v-shared-memory-calls)

### CPU and loss during sustained process and SHM churn

Two fresh Debian 13 amd64 guests per mode used the same Agent, apps.plugin and development eBPF builds from master `2662e4f14e`. The tracing-off mode disabled the eBPF plugin. Host-only enabled `process` and `shm` with `collect_pids: false`. Scoped enabled both jobs with `collect_pids: true`. The second pass reversed the mode order. All guests ran Linux 6.12.111 with eight vCPUs and a one-second collection interval.

Each driver lane forked one child, waited for it, then started the next. Each successful child created a private SysV segment, attached, wrote one byte, detached and removed it. All 32 lane threads existed before measurement. Between 4 and 32 lanes were active on the same four vCPUs. The Agent and plugins used three other vCPUs and the observer used the eighth. Each eight-second window reports actual reaped children per second.

Worker CPU is the workload cgroup’s CPU time, including the driver and its children. Plugin CPU is the whole Go eBPF process, including both jobs and all its threads. The table gives CPU milliseconds per 1,000 successful children, measured during churn through the last reap. Each range covers the two runs.

| Workload | Mode | Children/s | Worker CPU (ms/1,000) | Plugin CPU (ms/1,000) |
| --- | --- | ---: | ---: | ---: |
| 200/s, 4 lanes | Tracing off | 199–200 | 868–906 | 0 |
| 200/s, 4 lanes | Host-only | 200 | 831–833 | 10.8–14.3 |
| 200/s, 4 lanes | Scoped | 200 | 854–900 | 240.2–256.9 |
| 1,000/s, 4 lanes | Tracing off | 987–995 | 750–835 | 0 |
| 1,000/s, 4 lanes | Host-only | 956–999 | 733–883 | 2.3–11.7 |
| 1,000/s, 4 lanes | Scoped | 983–994 | 767–775 | 49.7–79.4 |
| Unpaced, 4 lanes | Tracing off | 1,864–2,198 | 930–1,086 | 0 |
| Unpaced, 4 lanes | Host-only | 2,199–2,268 | 907–934 | 1.0–1.5 |
| Unpaced, 4 lanes | Scoped | 2,174–2,210 | 934–952 | 26.1–51.0 |
| Unpaced, 16 lanes | Tracing off | 1,702–1,979 | 842–979 | 0 |
| Unpaced, 16 lanes | Host-only | 1,758–1,935 | 864–952 | 1.3–1.7 |
| Unpaced, 16 lanes | Scoped | 1,891–1,942 | 865–885 | 29.5–34.5 |
| Unpaced, 32 lanes | Tracing off | 1,901–1,937 | 842–851 | 0 |
| Unpaced, 32 lanes | Host-only | 1,563–1,899 | 847–1,021 | 1.3–2.0 |
| Unpaced, 32 lanes | Scoped | 1,852–1,879 | 849–864 | 27.5–39.9 |

Across the ten scoped windows the workers completed 114,913 children. The host and cgroup charts each counted 114,913 starts, exits and deferred releases, plus 114,913 calls to each of the four SHM syscalls. The app charts recorded 47 of each event. This is consistent with children exiting between classification scans. The preceding experiment traced scan membership per child. The timed churn runs measured aggregate chart deltas. The 111,913 children in the host-only runs also matched the kernel host counters and host charts exactly.

With the normal CPU allotment neither scoped job reported loss. The highest rate tested in that configuration was 2,210 children/s. In both scoped runs on the same four worker vCPUs, 16 and 32 lanes each delivered fewer children/s than four lanes. Samples taken about every 100 ms saw at most 17,136 bytes pending in the process ring and 21,888 bytes in the SHM ring, each with a capacity of 1 MiB. Both rings drained after each level.

The scoped plugin used more CPU at every tested level. Its per-child cost was highest at the lowest rate, where recurring work was spread over fewer children. Worker CPU varied across the two runs, with overlapping ranges at the 1,000/s target. The worker’s own CPU accounting, including reaped children, agreed with its cgroup within 0.02% across all 30 windows. The table excludes the subsequent wait for drain and fresh chart samples. At the 1,000/s target the scoped plugin used a further 17.5–19.9 ms per 1,000 children during that wait.

#### First loss and recovery with a CPU-limited reader

In four additional guests, only the running Go plugin entered a cgroup with a CPU quota. Each guest ran three ten-second windows with four lanes, first at targets of 200 and 1,000 children/s and then unpaced. The two budgets were 2 ms per 100 ms (2% of one CPU) and 1 ms per 200 ms (0.5%). After each window, the worker reaped its final child, the plugin regained its normal CPU allotment, and both rings drained before chart readback. The Agent, apps.plugin and worker kept their original CPU allotments throughout.

All four low-rate windows and both 2% windows at the 1,000/s target had zero loss. The table shows the remaining windows. Missed process events sum the cgroup shortfalls in starts, exits and deferred releases. Missed SHM calls sum the shortfalls across the four syscalls. Times are seconds from the start of the window to the first nonzero loss sample for that job. A dash means no loss was observed.

| Writer budget | Run | Children/s | Process events missed | SHM calls missed | First process / SHM loss (s) |
| --- | ---: | ---: | ---: | ---: | ---: |
| 2% | 1 | 2,181 | 0 | 8,345 | — / 3.11 |
| 2% | 2 | 2,251 | 0 | 0 | — / — |
| 0.5% | 1 | 996 | 10,061 | 5,747 | 5.83 / 4.72 |
| 0.5% | 1 | 2,223 | 26,477 | 50,938 | 2.81 / 2.61 |
| 0.5% | 2 | 1,000 | 3,008 | 7,331 | 8.84 / 8.24 |
| 0.5% | 2 | 2,305 | 24,176 | 40,992 | 2.71 / 1.70 |

In every pressure window, the host charts and per-CPU host counters matched the worker. After drain, the missing cgroup process events equalled the kernel’s activity and release losses combined. The missing cgroup SHM calls equalled the SHM activity losses. Classification-witness drops were counted separately. At the 2% budget, the second unpaced run reached 2,251 children/s with zero missed SHM calls. The first reached 2,181 children/s and missed 8,345 SHM calls. Neither 2% run missed a process event. The harness flagged the second run because it expected to induce loss. All three raw counter windows and both recovery checks were verified and are included here.

With the normal CPU allotment restored and both rings empty, each pressure guest ran a fresh 32-child cohort on the existing app and cgroup charts and a second cohort on new charts. A separate trace verified that apps.plugin read each child twice in a completed scan and that the child completed its SHM calls, exited and reached deferred release. Every app and cgroup control counted 32 starts, 32 exits, 32 releases and 32 of each SHM syscall, with zero new loss. The earlier cgroup deficits remained visible at drain. [Process attribution and loss handling](README.md#process-activity-by-workload) · [SHM attribution](README.md#system-v-shared-memory-calls)

#### What the Agent reports during process and SHM loss

Two fresh Debian 13 amd64 guests on Linux 6.12.111 ran master `37ec6ca9f3` with the same four-lane churn workload and 0.5% plugin CPU budget. Each guest ran three ten-second windows, restoring the plugin's CPU allotment and draining both rings between windows. An independent reader sampled the per-CPU kernel loss counters and tailed the Agent log about every 100 ms. A second reader queried the Agent's chart inventory and raw metric values once per second.

Both 200 children/s windows had zero kernel loss and zero scope-loss warnings. The table shows the four higher-rate windows. Warning delay runs from the first observed kernel activity loss to the first observed log warning for that job. “During” means the worker was still running. “After” means the worker had finished and the plugin's normal CPU allotment had been restored.

| Run | Children/s | Process events lost | First process warning | SHM calls lost | First SHM warning |
| --- | ---: | ---: | --- | ---: | --- |
| 1, paced | 1,000 | 10,859 | 0.8 s, during | 13,968 | 5.7 s, after |
| 1, unpaced | 2,144 | 23,671 | 2.5 s, during | 53,176 | 7.7 s, after |
| 2, paced | 930 | 10,503 | 4.2 s, after | 11,637 | 2.8 s, during |
| 2, unpaced | 2,166 | 48,979 | 7.6 s, after | 66,313 | 7.7 s, after |

Neither job exposed a scoped loss metric or a loss-reporting Function. Both DynCfg jobs reported `running` at every check. In four of the eight cases with loss, the Agent received a new `success=1, failed=0` collection status after the kernel reader had confirmed loss and before CPU was restored. The raw sample timestamp records when the Agent received the dimension update. In three of the four unpaced cases the Agent served a success from before throttling throughout the burst. Generic collection-skip messages also appeared in both loss-free windows.

The ordinary charts show how much work the collector counted. In run 1's unpaced burst, all ten scrapes returned the same host and cgroup `shmget` values and timestamps. By the last scrape the kernel had already recorded 46,840 lost SHM calls across the four syscalls. After drain the host chart showed all 21,442 calls to each syscall. The cgroup chart showed 8,148 per syscall, a combined shortfall of 53,176.

For every window, adding the per-job warning increments through drain reproduced the kernel totals for both activity and app identity failures. Process activity includes lost deferred releases. Identity failures are separate and do not add to the missing cgroup events. Host charts counted all generated events, and each cgroup shortfall equalled that job's kernel activity loss. Short-lived children could exit before app classification even in the loss-free control. After drain, each guest ran 32 classified children in the existing scopes and 32 in fresh scopes. Host, app and cgroup charts counted all 32 starts, exits, deferred releases and calls to each SHM syscall in each cohort. No new loss appeared in either recovery cohort or the final four idle seconds. [Scoped warning implementation](workload/scoped_runtime.go) · [Process loss counters](internal/process/scope_reader.h)

#### Verifying the process and SHM capture failure metrics

Two fresh Debian 13 amd64 guests on Linux 6.12.111 repeated the four-lane, ten-second windows with the writer limited to 0.5% of one CPU. The only installed binary that changed from the preceding check was `ebpf-dev.plugin`. It was built from master `37ec6ca9f3` with the loss-metric change from `9737034c92`. The embedded process and SHM BPF objects matched the baseline byte for byte.

Both jobs exposed `ebpf.scope_capture_failures` with incremental `activity` and `app_identity` dimensions in events/s. The table gives **cumulative counts since attachment**, read from the Agent with `source=as-collected`. At each checkpoint, two separately timestamped Agent samples matched independent, stable per-CPU kernel sums for all four series. At startup and after both 200 children/s controls, all four totals were zero.

| Run and completed workload | Children/s | Process activity | Process app identity | SHM activity | SHM app identity |
| --- | ---: | ---: | ---: | ---: | ---: |
| 1, paced | 982 | 5,629 | 560 | 8,684 | 787 |
| 1, unpaced | 2,081 | 30,967 | 1,688 | 38,391 | 1,633 |
| 2, paced | 991 | 0 | 0 | 7,155 | 286 |
| 2, unpaced | 2,259 | 26,073 | 1,153 | 43,911 | 1,439 |

Seven combinations of job and workload recorded kernel loss. The one-second scrapes caught increases during the workload in five of those seven, including both dimensions for both jobs in each unpaced burst. In run 1's paced burst, both jobs lost events, but none of the ten scrapes completed during the burst showed an increase. In run 2's paced burst the scrapes showed SHM loss, and both the kernel and Agent process counters stayed at zero. Throttling can still delay publication until the job gets CPU to collect.

In these workloads, each cgroup's shortfall matched the increase in that job's activity counter. For example, in the first paced burst the process total of 5,629 included 3,754 ordinary activity failures and 1,875 lost deferred releases. Warning increments matched both counter increases through drain. The host charts counted all generated events. In each guest, the host, app and cgroup charts counted all 32 children and their SHM calls on both the existing and fresh scopes. All four loss counters held their final totals through these cohorts and the four-second idle check. [Metric definitions](README.md#scope-capture-failures)

## Swap ownership and OOM victim accounting under cgroup memory pressure

Seven fresh Debian 13 amd64 guests on Linux 6.12.111 ran the Agent and plugins from master `2662e4f14e`. Each guest had eight vCPUs and a private 256 MiB swap device with zswap disabled. The Agent and apps plugin ran in all three modes. Tracing off disabled the Go eBPF plugin. Host-only enabled `swap` and `oomkill` together. Scoped also enabled `collect_pids` on both jobs. The jobs used one-second updates for this check. Both default to ten seconds.

### Swap after a cgroup move

In each of four cycles, a classified worker populated 24 MiB of anonymous memory in cgroup A. A separately classified process in a third cgroup requested 12 MiB of reclaim from A. The worker then moved to B and verified the marker byte on every page. An independent trace recorded the outer swap read and write calls and their issuers. The worker's pagemap identified the pages that were swapped out, and `/proc/kpagecgroup` identified their memory cgroup after refault.

All 92,547 page observations across the 28 cycles still identified A as the owner after the worker refaulted in B. In both scoped runs, the host and A's charts matched the traced calls. App reads followed the migrated worker and app writes followed the reclaimer. B and the reclaimer's cgroup recorded zero in both directions. The host-only charts also matched the trace across both runs, with 24,948 reads and 26,444 writes combined.

| Scoped run | Traced reads | Worker app reads | A reads | Traced writes | Reclaimer app writes | A writes |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 12,536 | 12,536 | 12,536 | 12,872 | 12,872 | 12,872 |
| 2 | 12,424 | 12,424 | 12,424 | 13,855 | 13,855 | 13,855 |

### OOM marks with the victim and allocator in different cgroups

Each guest then ran six OOM cycles in a separate, swap-disabled 32 MiB subtree. A 16 MiB victim and a 24 MiB allocator had distinct app names and sibling cgroups. The harness kept each victim alive for three seconds so apps.plugin could classify it before the allocator triggered pressure. The kernel trace recorded both the allocating PID and the victim PID at each `oom:mark_victim` event. All 42 marks across the seven guests identified the intended victim. The victim cgroup's local kill counter corroborated all six selections per guest. The allocator's stayed at zero.

The host chart counted all 24 marks in the four tracing-enabled runs. In each scoped run, the raw cumulative host, victim app and victim cgroup series each advanced six times by exactly one. Each of the first five increments was visible before the following mark. The sampler saw the sixth on all three charts within one second after the workload ended. The allocator app and cgroup stayed at zero. No chart added another mark during idle. After the victims exited, the victim app series stopped appearing in the as-collected export. Its chart remained in the Agent inventory. Both scoped rings drained and their loss counters stayed at zero in both pressure phases. [Swap ownership](README.md#swap-requests) · [OOM victim accounting](README.md#oom-victims)

### Worker and plugin CPU under memory pressure

The table gives the range across fresh guests. Worker CPU comes from the workload subtree's `cpu.stat`. It includes the memory worker and reclaimer during swap, and the victims and allocator during OOM. Plugin CPU is the entire Go eBPF process while the workload ran. All modes ran the same independent kernel trace. The CPU window excludes decoding that trace and waiting for idle chart samples.

| Mode | Guests | Swap worker ms / 1,000 calls | Swap plugin ms / 1,000 calls | OOM worker ms / mark | OOM plugin ms / mark |
| --- | ---: | ---: | ---: | ---: | ---: |
| Tracing off | 3 | 22.1–31.2 | 0 | 77.7–149.8 | 0 |
| Host-only | 2 | 16.5–28.0 | 0.6–0.9 | 101.2–106.2 | 10.3–13.3 |
| Scoped | 2 | 16.9–17.6 | 15.9–16.3 | 116.2–164.2 | 220.9–243.4 |

Swap CPU is divided by traced reads plus writes. In tracing-enabled runs, the CPU figure per OOM mark includes roughly three seconds of recurring collection by both jobs. At this pace the scoped plugin averaged 7.1–7.9% of one CPU during the OOM phase. Scoped collection used more plugin CPU in both workloads. Worker CPU varied across repeats, including with tracing off.

## Shared limits and node-wide OOMs

Two Debian 13 amd64 guests on Linux 6.12.111 ran the Agent from `d1272732b755`
with cgroup v2, no swap, the standard cgroup selection rules and the naming
helper. The Go plugin ran only `oomkill` with `collect_pids` enabled at the
default ten-second interval. The test used predefined app groups and gave
the intended victim a high OOM score. A separate observer compared local
cgroup counters and limits with kernel journal summaries, tracepoint records
and worker exit statuses.

In the first guest, a 32 MiB parent limit covered two sibling scopes.
When one worker allocated memory, the resident in the other scope died.
The parent recorded two local `oom` increments and zero local kills.
The victim scope recorded one local `oom_kill` and zero local `oom` events.
The parent slice had no chart under the default selection rules. In the
second guest, a node-wide OOM produced the same victim-local counts.
The kernel summaries distinguished the parent limit from `global_oom`.

Across eight cgroup pressure cases in the first guest, integrating the
Agent's rates over their sample intervals gave ten kernel kill counts,
nine host marks, eight app marks and seven cgroup or service marks.
Nine distinct OOM victims exited. During a group kill the kernel logged
the same PID twice and counted three kills for two exits. App and cgroup
attributions overlap. A service outside the monitored paths and a short-lived
scope were missing from the scoped counts.

The observer sampled local counters along selected paths. It saw pressure at six of the eight limits.
Its selection omitted a filtered branch and its polls missed a short-lived scope. In a control with a
15 MiB `memory.high` threshold and a 64 MiB cap, the observer saw 85 `high` events and no OOM. A SIGKILL control also
left the host OOM count unchanged.

The journal identified the primary victim and limiting path in each of the
eight cases, including two concurrent limits. The group kill produced only
one primary summary. These observations depend on kernel message format
and journal availability. [Investigating victim marks](README.md#find-the-limit-behind-a-victim-mark)

## CPU runnable delay

**Check quota and CPU placement before attributing a slow request to the scheduler.** A runnable task can wait
on a busy CPU while the node has spare capacity. A quota can also produce long waits. A workload can contain
both the task serving a request and unrelated work.

Two isolated Debian 13.8 amd64 guests (Linux 6.12.111, four vCPUs, cgroup v2) ran the Agent at
`d1272732b755`. Each trial sent 60 commands per worker at ten per second over pipes. Each CPU command used
about 5 ms of thread CPU. Latency runs from dispatch to worker completion. The table shows nearest-rank p95
and interval totals. We summed one-second Agent samples including the adjacent idle samples to capture the
edges of each trial. The two chart columns use `cgroup.cpu_some_pressure_stall_time` (CPU pressure stall
information, or PSI) and `cgroup.throttled_duration`. The task column is the change in the second field of
`/proc/PID/schedstat`. We also read `cpu.pressure`, `cpu.stat`, task affinity and TASKSTATS CPU delay directly.

| Single worker | Command p95 | Task wait | Cgroup CPU PSI | Cgroup throttling |
| --- | ---: | ---: | ---: | ---: |
| Alone | 5.3 ms | 0 ms | 3 ms | 0 ms |
| Share one CPU with a busy neighbor | 13.1 ms | 307 ms | 308 ms | 0 ms |
| Move the worker to a spare CPU, keep the neighbor busy | 5.2 ms | 0 ms | 2 ms | 0 ms |
| Limit the worker to 4 ms per 50 ms, no neighbor | 24.5 ms | 1,154 ms | 1,157 ms | 1,152 ms |
| Sleep for 30 ms instead of using CPU | 30.5 ms | 0 ms | 0 ms | 0 ms |

With the busy neighbor, the node averaged about 25% utilization and the worker's cgroup about 5%.
The opt-in per-core utilization chart showed the shared CPU near saturation. The worker's affinity allowed
only that CPU. Moving it left the neighbor on the original CPU. A later return to contention produced
108 ms of task wait and 11.0 ms p95. The size of the penalty varied. In the quota trial the kernel recorded
60 throttled periods. Adding throttling time to task wait would double count much of that delay here.

The host CPU PSI chart (`system.cpu_some_pressure_stall_time`) sampled every two seconds. Looking only at
complete intervals within the trials in the table, it showed 89–101 ms/s with the busy neighbor, under 2 ms/s
after the move and 181–182 ms/s under quota. The later return to contention gave 51–68 ms/s. Host pressure
alone could not distinguish the source of the wait.

An initial contention trial with both `sched_schedstats` and `task_delayacct` off still reported 307 ms of
wait in both task totals on this kernel. For the per-wait comparison we enabled both settings, started fresh
workers and filtered `sched_stat_wait` events by worker PID. The traces and task totals are lab references.
No eBPF scheduler probe ran.

### When totals hide long waits

We gave the worker's cgroup idle scheduling priority (`cpu.idle=1`). On the same CPU a normal-priority neighbor
started a 30 ms CPU burst just before one command each second, or a 3 ms burst just before every command.
We repeated the pair in reverse order. Across the four trials, the worker accumulated 178–182 ms of wait
and the Agent showed 179–182 ms of cgroup CPU pressure.

Each long-burst trial had six individual waits over 10 ms and a command p95 of 35 ms. The timestamps put
all six waits inside the commands that competed with the bursts. One additional command in the first trial
took 37.6 ms with only 0.012 ms of traced wait. Its delay remains unexplained. Neither short-burst trial had
a wait over 10 ms. Both had a p95 near 8 ms. Moving the worker to a spare CPU during the long-burst pattern
reduced p95 to 5.3 ms.

### Which worker benefited from moving?

In the second guest, two workers shared one app name, priority and cgroup. Once per second one worker
competed with the 30 ms burst and the other slept for 35 ms. We swapped their roles and repeated each
case with both workers moved to a spare CPU. The neighbor stayed in place.

| Worker competing for CPU | Cgroup CPU PSI before move | Waits over 10 ms before move, both workers | Foreground p95 before move | Foreground p95 after move |
| --- | ---: | ---: | ---: | ---: |
| Foreground | 182 ms | 6 | 35.0 ms | 5.3 ms |
| Background | 183 ms | 6 | 35.3 ms | 35.3 ms |

In both cases the move eliminated all waits over 10 ms. Knowing which worker served the request
let us distinguish the two cases using its own wait total before the move (about 180 ms versus 0.2 ms).
A histogram can reveal a tail that totals hide. The number of long waits in the workload alone could
not tell us whether moving it would help the request. This comparison used known, long-lived workers
and deliberately timed interference. It did not measure scheduler probe overhead, short-lived tasks
or the ability to identify a request's worker in a production service.

## Hardware and software interrupt time under disk and UDP load

Both charts tracked the expected handlers. During active workloads they consistently reported more elapsed time than the independent kernel trace. The native counters showed the difference before the Agent stored the chart samples.

Eight fresh Debian 13 amd64 guests on Linux 6.12.111 ran the Agent built from master `37ec6ca9f3`. One pass ran both IRQ jobs, hardirq only, softirq only and tracing off. A second pass reversed the order. The disk worker issued aligned 4 KiB direct reads from a verified file on a private virtio-blk device. The UDP worker sent and received 64-byte datagrams over IPv4 loopback and verified their contents. The workers used separate vCPUs. Low load targeted 100 reads/s and 500 datagrams/s. At high load, reads ran unpaced and UDP targeted 20,000 datagrams/s.

### Chart time and independently traced handler time

Each workload ran alone and with the other worker. Each traced burst lasted 0.68 s at low load or 0.50 s at high load. An independent ftrace instance paired handler entry and exit on each vCPU for the scratch disk’s eight request IRQs and the `NET_RX` software interrupt vector. Both charts sum elapsed handler time across CPUs. We integrated the installed Agent’s one-second `milliseconds/s` samples and summed the trace durations for the same bins. The bins cover the burst and parts of the surrounding idle and drain periods. The observer made its loopback HTTP requests outside the bursts. Those requests also contribute to the chart bins for `NET_RX`. [Interrupt handler time](README.md#interrupt-handler-time) · [Kernel coverage](tests/kernelcoverage/README.md#interrupt-handler-timing)

Each side of a pair below sums four bursts in which that chart was enabled, two with the job alone and two with both jobs. The disk column follows the active scratch-device IRQ (`35`, `virtio1-req.1`).

| Workload | Load | Disk IRQ chart / trace (ms) | NET_RX chart / trace (ms) |
| --- | --- | ---: | ---: |
| Disk | Low | 3.95 / 3.54 | 17.01 / 16.76 |
| Disk | High | 69.43 / 62.00 | 15.87 / 15.60 |
| UDP | Low | 0 / 0 | 20.52 / 19.39 |
| UDP | High | 0 / 0 | 89.46 / 83.79 |
| Disk + UDP | Low | 3.26 / 2.89 | 20.54 / 19.43 |
| Disk + UDP | High | 66.98 / 60.37 | 98.26 / 92.40 |

During the 48 bursts, the trace paired 37,605 disk handlers for 37,605 verified reads and 164,743 `NET_RX` handlers for 164,743 verified datagrams. The device statistics recorded eight 512-byte sectors per read. All scratch completions used IRQ 35. All workload-window `NET_RX` events ran on the UDP worker’s vCPU, with zero during disk-only bursts. The trace buffers lost zero events and the attached BPF programs recorded zero recursion misses.

When hardirq was enabled, the disk chart exceeded ftrace by 9.00–14.44% in the 16 bursts with disk activity and returned zero in all eight UDP-only controls. The native BPF counter showed the same excess. With UDP traffic, the `NET_RX` chart exceeded ftrace by 5.02–7.25% per chart window. Across both charts, every exported counter delta lay within the native-map bounds at its publication timestamps. All 145 one-second bins were present. Per comparison, the stored total differed from independently interpolating the exported counter by at most 4 ns for disk and 1.65 µs for `NET_RX`. The timing difference is already visible at the probes. BPF and ftrace read the clock in separate entry and exit callbacks on the same events.

### Worker CPU, plugin CPU and throughput

The same six workloads used a 3.6 s target with ftrace detached and per-program runtime accounting off. Each range covers two fresh guests. Worker CPU is the thread’s CPU time per verified read or datagram. The Go plugin column gives process CPU as a percentage of one vCPU, including recurring collection. The Agent ran in all modes and launched the plugin in the three enabled modes.

| Workload | Load | IRQ jobs | Reads/s | Datagrams/s | Disk worker µs/read | UDP worker µs/datagram | Go plugin % of one CPU |
| --- | --- | --- | ---: | ---: | ---: | ---: | ---: |
| Disk | Low | Off | 100 | — | 101.6–107.1 | — | 0.00 |
| Disk | Low | Hard | 100 | — | 113.8–137.1 | — | 0.20–0.26 |
| Disk | Low | Soft | 100 | — | 114.3–114.7 | — | 0.16–0.17 |
| Disk | Low | Both | 99–100 | — | 126.2–156.6 | — | 0.35–0.83 |
| Disk | High | Off | 4,602–5,186 | — | 40.9–43.4 | — | 0.00 |
| Disk | High | Hard | 4,392–4,480 | — | 45.1–46.1 | — | 0.23–0.31 |
| Disk | High | Soft | 4,893–4,945 | — | 41.1–42.3 | — | 0.38–0.53 |
| Disk | High | Both | 4,328–4,745 | — | 44.4–46.1 | — | 0.49–0.79 |
| UDP | Low | Off | — | 500 | — | 52.48–59.45 | 0.00 |
| UDP | Low | Hard | — | 499–500 | — | 60.47–63.77 | 0.33–0.39 |
| UDP | Low | Soft | — | 494–500 | — | 55.34–73.03 | 0.12–0.20 |
| UDP | Low | Both | — | 444–500 | — | 60.16–64.91 | 0.24–0.96 |
| UDP | High | Off | — | 19,933–19,988 | — | 10.94–11.04 | 0.00 |
| UDP | High | Hard | — | 19,852–19,872 | — | 10.75–11.06 | 0.19–0.20 |
| UDP | High | Soft | — | 19,810–19,974 | — | 10.82–11.99 | 0.17 |
| UDP | High | Both | — | 19,758–19,996 | — | 10.52–10.93 | 0.28–0.34 |
| Disk + UDP | Low | Off | 100 | 500 | 118.9–119.8 | 55.88–59.84 | 0.00 |
| Disk + UDP | Low | Hard | 100 | 499–500 | 129.6–137.8 | 62.73–80.75 | 0.41–0.46 |
| Disk + UDP | Low | Soft | 100 | 499–500 | 101.2–113.8 | 54.75–56.56 | 0.18–0.22 |
| Disk + UDP | Low | Both | 99–100 | 495–500 | 115.8–174.3 | 54.65–60.54 | 0.33–1.43 |
| Disk + UDP | High | Off | 4,650–5,214 | 19,821–19,982 | 42.7–43.8 | 11.18–11.35 | 0.00 |
| Disk + UDP | High | Hard | 4,362–4,776 | 19,935–19,970 | 41.1–46.3 | 11.63–11.78 | 0.20–0.50 |
| Disk + UDP | High | Soft | 5,032–5,500 | 19,869–19,966 | 39.3–40.6 | 12.32–12.54 | 0.17–0.18 |
| Disk + UDP | High | Both | 4,654–5,226 | 19,380–19,957 | 40.9–43.9 | 10.93–12.41 | 0.17–0.48 |

The 48 timed windows completed 282,922 reads and 1,173,625 datagrams. In the high-rate disk-only workload, reads/s was 8.5% lower in the first pass and 6.0% lower in the second with both jobs enabled than with tracing off. With UDP running alongside disk at high load, both jobs sustained 4,654–5,226 reads/s, within 0.3% of the paired controls. UDP throughput in that mixed workload was 0.7% higher in one pass and 3.0% lower in the other. The off-mode disk rate itself varied by about 11% between guests. Two passes show the size of that variation and give limited precision for smaller throughput differences.

The UDP pacer skipped missed send slots. The lowest UDP-only result with both jobs enabled was 444 datagrams/s against the low-load target of 500. The worker sent and verified all 1,599 datagrams it attempted in that run.

### CPU spent executing IRQ probes

A ninth guest ran both jobs with kernel BPF runtime accounting enabled and ftrace detached. It repeated each workload in forward and reverse order with a 3.6 s target and included two idle windows. Percentages use actual elapsed time. One low-rate disk window lasted 3.78 s. The table gives summed kernel execution time for all 26 attached entry and exit programs as a percentage of one vCPU. It includes all device IRQs, softirq vectors and 11 x86 vector pairs.

| Workload | Low load | High load |
| --- | ---: | ---: |
| Disk | 0.19–0.20% | 0.62–0.64% |
| UDP | 0.21–0.24% | 0.93–1.04% |
| Disk + UDP | 0.286–0.291% | 1.51–1.60% |

At idle, the attached programs used 0.033–0.041% of one vCPU. Under combined high load, the device IRQ programs accounted for 0.45–0.47%, the softirq programs for 0.71–0.82%, and the x86 vector programs for 0.32–0.33%. The kernel and process measurements came from separate runs. Probe execution can overlap time charged to a worker, so the two measurements cannot be added to estimate total CPU. The figures cover execution inside this amd64 guest. Coverage of physical arm64 pseudo-NMI handlers remains open.

### Hardirq map memory and poll time with eight CPUs online

The hardirq job uses a preallocated hash with up to 4,096 numbered IRQs and one 16-byte timing value per possible CPU for each IRQ. On Debian 13 amd64, Linux 6.12.111, we ran the same master build (`37ec6ca9f3`) with CPUs 0–7 online and present in every guest. The possible mask was either 0–7 or 0–63. Both memory readings below come from the loaded maps. The kernel reported the bytes in the map file descriptors’ `memlock` field. The payload column is the capacity for timing values alone.

| Possible CPUs | Online CPUs | Device map payload | Device map kernel bytes | Vector map kernel bytes | Both maps, kernel bytes |
| ---: | ---: | ---: | ---: | ---: | ---: |
| 8 | 8 | 512 KiB | 853,120 | 1,896 | 855,016 |
| 64 | 8 | 4 MiB | 4,524,928 | 12,648 | 4,537,576 |

The extra 56 possible CPUs added 3.51 MiB across the two maps even though those CPUs stayed offline. All sampled timing values for offline CPUs were zero. Map sizes reflect reserved capacity and kernel bookkeeping. [IRQ map layout](internal/irq/layout.h) · [IRQ programs](bpf/irq.bpf.c)

Two guests per topology each ran a 31-second idle window and a 31-second window targeting 100 direct 4 KiB reads/s on the private virtio disk. The repeats reversed both topology order and workload order. The plugin and Agent shared vCPUs 5–7. Plugin CPU is the entire Go process clock as a percentage of one vCPU. Worker CPU is the reading thread’s clock per completed read.

Two uprobes in the stock binary bracketed the hardirq job’s collection and chart preparation, before final publication. No other job ran in that plugin. The timings include the observer traps. Each p95 uses the nearest rank among complete polls in that window. The ranges give the results of the two runs at each topology.

| Possible CPUs | Workload | Complete polls | Plugin CPU (% of one vCPU) | Worker CPU (µs/read) | Per-run p95 (ms) | Per-run maximum (ms) |
| ---: | --- | ---: | ---: | ---: | ---: | ---: |
| 8 | Idle | 62 | 0.36–0.39 | — | 2.07–2.35 | 4.33–6.30 |
| 8 | Direct reads | 62 | 0.29–0.48 | 120.7–130.4 | 1.11–3.24 | 1.57–4.49 |
| 64 | Idle | 62 | 0.33–0.40 | — | 1.38–2.40 | 2.28–6.77 |
| 64 | Direct reads | 62 | 0.29–0.61 | 116.1–140.2 | 1.37–5.78 | 1.50–7.39 |

All 248 polls completed. The four loaded windows delivered 3,072–3,100 verified reads each (99.1–100.0/s), all accounted for by the scratch device’s block statistics. The idle windows had zero scratch reads. The trace lost no poll events and the hardirq job recorded no device-map drops. The largest loaded poll at 64 possible CPUs took 7.395 ms in one run and 1.498 ms in the other. The memory increase reproduced exactly. The two repeats did not establish a consistent increase in plugin CPU or poll latency. All workloads used eight online CPUs and one active scratch-device request IRQ.

Two additional guests measured CPU spent in the 24 attached hardirq BPF programs, including the x86 vectors. Each ran two eight-second windows per condition with the poll-timing probes detached and the observer asleep during reads. At eight possible CPUs, kernel-accounted probe execution used 0.028–0.031% of one vCPU at idle and 0.056–0.061% under direct reads. At 64 possible CPUs it used 0.031–0.037% at idle and 0.072–0.075% under reads. Two earlier control guests checked for worker completion every millisecond and measured 0.154–0.176% under reads. The local-timer entry and exit programs alone ran 27,302–28,420 times per window with frequent checks and 6,898–8,118 times with the observer asleep. These programs measure timer activity across the guest, including wakes of the observer.

### Reusing a hardware IRQ number between devices

Five fresh Debian 13 amd64 guests on master `37ec6ca9f3` used two single-queue virtio block devices. Each device had a distinct serial and kernel action. The hardirq job polled once a second. Each run published a burst from the old device, unbound its driver, then bound the replacement. Both used IRQ 43. The same chart ID retained its `irq=43` label and changed its `handlers` label from `virtio2-req.0` to `virtio3-req.0`.

| Replacement schedule | IRQ map key | Native counter at first replacement sample (ms) | First replacement chart counter (ms) | Next 256 reads, chart and map (ms) | Same burst, ftrace (ms) |
| --- | --- | ---: | ---: | ---: | ---: |
| Absent for one poll, run 1 | Pruned and recreated | 0.113 | 0 | 0.727 | 0.644 |
| Absent for one poll, run 2 | Pruned and recreated | 0.113 | 0 | 0.839 | 0.731 |
| Between adjacent publications, run 1 | Retained | 0.891 | 0 | 0.686 | 0.611 |
| Between adjacent publications, run 2 | Retained | 1.097 | 0 | 0.706 | 0.606 |
| Between traced polls | Retained | 1.133 | 0 | 0.513 | 0.393 |

When a poll saw the device absent, the raw export still served the old sample with its original timestamp. When replacement took place between polls, the kernel map retained the old device’s accumulated time. In all five runs the first sample with the new label established a zero baseline. It also absorbed the time for the replacement’s first 32 reads, which finished before that sample. The next 256 reads advanced the chart by exactly the native map delta. Ftrace paired 256 replacement handlers and zero old handlers in each follow-up burst. Across the five bursts, the chart measured 12.3–30.4% more elapsed time than ftrace, an average difference of 0.29–0.47 µs per handler. There were no lost trace events or spikes in the stored chart at reset.

The fifth guest traced the start and return of the collection call directly. Removal began 3.2 ms after the previous poll returned. Rebinding and the initial 32 reads finished 935.1 ms and 921.9 ms, respectively, before the next poll began. The replacement’s first chart sample was zero even though the retained counter had accumulated 1.133 ms across both owners.

These replacements changed the kernel descriptor and action. Reappearance with the same descriptor entirely between polls remains indistinguishable from continuous ownership. The between-poll trials also leave open the narrower race where Linux reassigns the number during a single inventory and pruning pass. [Interrupt handler time](README.md#interrupt-handler-time)

## Filesystem and disk heatmaps for warm and direct reads

The ext4 heatmap counted every warm and direct read. The disk heatmap stayed flat for warm reads and counted one request per direct read on this device. At 16 lanes, enabling both jobs reduced throughput by 26–29% on warm reads and 9–13% on direct reads compared with tracing off in the same pass.

### What reached each heatmap

Eight fresh Debian 13 amd64 guests on Linux 6.12.111 used the Agent and Go eBPF plugin built from master `2662e4f14e`. The Agent ran in all four modes. The plugin ran in the three tracing-enabled modes. One pass ran both jobs, filesystem only, disk only and tracing off. A second pass reversed that order. Each guest had eight vCPUs. One or 16 synchronous worker threads shared four vCPUs, the Agent and plugin shared three, and the observer used the eighth. Both jobs polled once a second when enabled.

Workers issued aligned 4 KiB reads across a verified 256 MiB file on a private ext4 virtio-blk disk. Warm reads began with every file page resident. Direct reads used `O_DIRECT`. For each of the four workloads, an independent trace paired ext4 read-method entries and returns by thread and matched the scratch device’s block requests from issue to final completion. Separate four-second throughput runs detached the reference probes. [Filesystem method latency](README.md#filesystem-method-latency) · [Block request latency](README.md#block-request-latency)

Each of the 32 traced bursts returned 512 full reads with the expected data. The independent kernel traces recorded 16,384 worker ext4 returns, zero scratch-device requests for the warm half, and 8,192 completed 4 KiB requests for the direct half. The device statistics agreed. The traces had zero lost events or missed returns, and the disk collector recorded zero dropped completions.

Across the four guests with each job enabled, the filesystem map counted all 8,192 method returns and the disk map counted all 4,096 direct requests. All 24 exported buckets matched the map deltas in 31 of the 32 heatmap comparisons. In one filesystem-only direct burst, the Agent chart advanced by 513 while the trace and map counted 512. Its baseline sample was 0.85 s old and lacked one previous observation in the 64 µs bucket. The final chart matched the map in every bucket. One combined guest also recorded 170 background ext4 reads after the warm burst. They were visible in the trace and map after the last chart poll. The filesystem chart covers both ext4 mounts in the guest.

### Comparing the latency buckets

Each range below covers four traced bursts for the indicated heatmap. The difference column gives the minimum number of the 512 observations that would have to move between buckets to make the two distributions agree. The p95 columns give inclusive bucket upper bounds. The kernel trace and the collector take separate timestamps.

| Heatmap | Read path | Lanes | Minimum observations in different buckets | Trace p95 (µs) | Collector p95 (µs) |
| --- | --- | ---: | ---: | ---: | ---: |
| ext4 read | Warm | 1 | 31–53 | 4 | 2 |
| ext4 read | Warm | 16 | 63–185 | 4–16 | 2–8 |
| ext4 read | Direct | 1 | 1–4 | 256–512 | 256–512 |
| ext4 read | Direct | 16 | 3–11 | 512–1,024 | 512–1,024 |
| Disk request | Direct | 1 | 1–4 | 512 | 512 |
| Disk request | Direct | 16 | 1–10 | 512 | 512 |

Both heatmaps agreed with the independent p95 bucket in every direct burst. For warm ext4 reads, the tracefs entry and return probes placed p95 one power-of-two bucket above the collector in all eight comparisons.

Two additional guests repeated 512 warm reads twice at each concurrency with both jobs running. An independent fentry/fexit probe recorded raw durations by worker thread on the same ext4 method. We attached it before the collector in one guest and after it in the other, bucketed its durations offline, and compared them with the collector map on the worker CPUs. Both counted all 4,096 calls. One observation per single-lane burst and 4–16 per 16-lane burst would have to move to reconcile the distributions. The p95 buckets agreed in seven of eight bursts. In the eighth, the reference counted 493 of 512 reads within 4 µs and the collector counted 483. The p95 rank was 487, giving bounds of 4 and 8 µs. The independent callbacks read the clock at different instants even on the same hook. This limits how precisely the warm distribution can be verified near a boundary.

### Read cost and throughput

Ranges cover two fresh guests per mode. Worker CPU sums the reading threads’ CPU clocks. Plugin CPU is the entire Go process during the read window, divided by successful reads. It includes recurring collection. The application p95 times each synchronous `pread` and uses the upper edge of its latency bin, with at most 1.6% bin width. Throughput is completed 4 KiB reads per second. These process CPU measurements exclude the hypervisor and storage backend.

| Read path | Lanes | Tracing | Thousand reads/s | Read p95 (µs) | Worker CPU (µs/read) | Go plugin CPU (ns/read) |
| --- | ---: | --- | ---: | ---: | ---: | ---: |
| Warm | 1 | Off | 483.3–509.1 | 1.85–2.03 | 1.96–2.07 | 0 |
| Warm | 1 | Filesystem | 359.5–365.0 | 2.81–2.94 | 2.74–2.78 | 8.6–8.8 |
| Warm | 1 | Disk | 468.8–474.5 | 1.87–1.97 | 2.11–2.13 | 4.3–6.5 |
| Warm | 1 | Both | 368.4–387.0 | 2.53–2.72 | 2.58–2.71 | 13.4–14.4 |
| Warm | 16 | Off | 1,506.9–1,606.2 | 2.46–2.75 | 2.49–2.65 | 0 |
| Warm | 16 | Filesystem | 1,114.0–1,211.5 | 3.55–3.90 | 3.30–3.59 | 2.3–2.9 |
| Warm | 16 | Disk | 1,346.8–1,622.9 | 2.53–3.04 | 2.46–2.97 | 1.4–2.5 |
| Warm | 16 | Both | 1,109.9–1,142.4 | 3.71–3.81 | 3.50–3.60 | 4.0–4.9 |
| Direct | 1 | Off | 4.8–5.4 | 242–315 | 39.51–42.41 | 0 |
| Direct | 1 | Filesystem | 5.2–5.3 | 256–287 | 41.63–42.63 | 589.4–700.9 |
| Direct | 1 | Disk | 4.4–4.5 | 319–328 | 48.75–51.66 | 381.3–547.5 |
| Direct | 1 | Both | 4.7–4.8 | 295–303 | 44.50–45.39 | 820.8–966.2 |
| Direct | 16 | Off | 51.2–51.5 | 496–508 | 30.16–32.23 | 0 |
| Direct | 16 | Filesystem | 46.9–47.5 | 541–573 | 34.51–35.18 | 54.2–71.0 |
| Direct | 16 | Disk | 46.0–47.9 | 541–557 | 34.45–36.16 | 48.9–77.9 |
| Direct | 16 | Both | 44.7–47.1 | 541–590 | 35.53–38.49 | 121.4–129.8 |

Across all 32 timed windows the workers verified 57,995,360 reads. Device statistics counted all 1,688,081 direct reads and zero warm reads. In the enabled windows the Agent’s 24 bucket deltas matched the corresponding map deltas, covering 25,057,241 ext4 methods and 816,908 disk requests.

The largest repeatable throughput cost was on warm reads with filesystem tracing. At 16 lanes, worker CPU rose from 2.49–2.65 µs per read with tracing off to 3.50–3.60 µs with both jobs enabled. The Go plugin used 0.40–0.61% of one vCPU across the combined timed windows. Single-lane direct p95 varied from 242 to 315 µs even with tracing off. These two repeats on virtual storage leave the cost on physical NVMe and at higher device queue depths open.

## Slow PostgreSQL commits and file synchronization

**Use the existing workload and volume evidence first.** A slow filesystem sync can explain a slow commit,
but even simultaneous events on the same device can belong to different applications. These tests support
holding off on a new per-cgroup table of slow sync calls. A timer limited to the `fsync` and `fdatasync`
syscalls would also miss some synchronous writes.

In December 2026, isolated Debian 13.8 amd64 guests (Linux 6.12.111, cgroup v2) ran PostgreSQL 17.12
with local sockets, `fsync=on` and `synchronous_commit=on`. The Agent and `ebpf-dev.plugin` came from
`d1272732b755`, and `go.d.plugin` from `226615b74c77`. Each trial measured 24 client `COMMIT` calls after
single-row inserts. A second writer overwrote 8 KiB and synchronized it at each commit. We timed both
operations, paired kernel events by task, and checked PostgreSQL counters and the Agent's stored samples.
The trial workloads targeted four commits per second. We enabled `disk`, `filesystem`, `sync` and VFS
workload collection. We compared one-second Agent samples from those jobs, proc, cgroups, IOPing in
both read and write mode, and the PostgreSQL collector. The client timer covered only the commit command.

### Two writers on the same volume

The write-ahead log (WAL) and the other writer shared an ext4 volume on a memory-backed virtio disk.
This isolated delays above the disk. PostgreSQL used `wal_sync_method=fdatasync` with WAL I/O timing disabled.
We set a cgroup v2 `io.max` write limit of 64 KiB/s first on the database and then on the other writer. In the second
case we also set PostgreSQL `commit_delay` to 95 ms with `commit_siblings=0`. Times are medians. A slow call
here took more than 32.768 ms, a heatmap boundary.

| Trial | Commit | Backend fdatasync | Slow backend calls | Slow calls by the second writer |
| --- | ---: | ---: | ---: | ---: |
| Baseline | 0.8 ms | 0.5 ms | 0 | 0 |
| Limit the database | 124.9 ms | 124.6 ms | 13 | 0 |
| Limit the other writer and delay commits | 96.0 ms | 0.5 ms | 0 | 12 |
| Remove both settings | 0.7 ms | 0.5 ms | 0 | 0 |

The client and kernel timestamps put the delay on different sides of the write. With the database limited,
the backend started its write a median 0.09 ms after the client sent `COMMIT`. With the other writer limited
and commit delay enabled, 95.2 ms had already elapsed before the backend started writing.

In both slow trials the median `disk.await` write value was 0.25 ms and the median IOPing write including
sync on the same mount stayed below 0.6 ms. The probe ran outside the limited cgroups. The disk heatmap
recorded no requests over 32.768 ms. The ext4 sync heatmap recorded slow calls in both trials. The VFS
charts showed about 25 syncs for the database cgroup and 24 for the other writer in each trial.

The cgroup I/O pressure charts separated the two cases. The database and writer recorded about 1,174 and
0 ms of stalls with the database limited, then 3 and 1,403 ms when the other writer was limited. We summed
one-second `cgroup.io_some_pressure_stall_time` samples including idle intervals at the edges and checked
the totals against `io.pressure`. The workload counts and pressure cover the whole cgroup. The call timings
above cover only the two issuing tasks. Even with the database limited, its cgroup wrote just 200 KiB
over about 5.8 seconds according to `io.stat`. An average rate below the limit did not rule out delays.

We repeated the comparison with PostgreSQL using `fsync`. With only the database limited, 12 commits
finished in under 2 ms and the other 12 took 126–135 ms. The Agent's PostgreSQL active-session samples
missed the I/O waits in the complete one-second intervals. Database I/O pressure still totaled 1,183 ms.
Removing the limit brought the median commit back to 1.6 ms. Limiting only the second writer also gave
a 1.6 ms median commit. With the 95 ms commit delay, the median was about 97 ms whether the second
writer was limited or unrestricted.

### What changed for systemd services

We repeated the `fsync` trials with synthetic `.service` cgroups under `system.slice` instead of `.scope`
cgroups. The Agent published `systemd.service.vfs_calls` for both services. In the baseline build, the
[cgroup collector](../../../collectors/cgroups.plugin/cgroup-charts.c) skipped I/O pressure charts for
cgroups it classified as systemd services. The experiment tested that classification without running
a systemd manager.

| Trial | Slow ext4 syncs on the host | Slow syncs by database / other writer in the trace | Kernel I/O pressure, database / other writer |
| --- | ---: | ---: | ---: |
| Limit the database | 13 | 13 / 0 | 1,322 / 0 ms |
| Limit the other writer and delay commits | 13 | 0 / 13 | 1 / 1,284 ms |

The ext4 totals sum the one-second rates above 32.768 ms, including the idle edges. Neither trial had
a PostgreSQL active-session sample showing an I/O wait. The per-service VFS charts counted 24 or 25 sync
completions per service without identifying the slow ones. Only the lab trace assigned durations to tasks.
The kernel `io.pressure` deltas also pointed to the limited service, but a counter read after the incident
cannot recover those deltas by itself.

### Retaining I/O pressure for systemd services

**Retaining one series separated database stalls from stalls in another service.** The service total
could not identify the stalled task or device. We compared the baseline with two experimental
`cgroups.plugin` builds. The resource measurements below apply to these builds.

On cgroup v2, [cgroups.plugin](../../../collectors/cgroups.plugin/sys_fs_cgroup.c) already reads
`io.pressure` for monitored services when available. We changed only chart publication. The first build
exposed the increase in the [kernel's `some` total](https://docs.kernel.org/6.12/accounting/psi.html),
which measures time with at least one task stalled on I/O. We repeated the service trials above with
PostgreSQL using `fsync`. After removing the limits and waiting over a minute, we queried the original
intervals. Each sum of one-second samples including idle edges matched the kernel delta within 1 ms.

| Trial | Stored stall time, database / other writer | Slow sync calls in the trace, database / other writer |
| --- | ---: | ---: |
| Baseline | 1 / 0 ms | 0 / 0 |
| Limit the database | 1,295 / 0 ms | 12 / 0 |
| Limit the other writer | 1 / 1,263 ms | 0 / 12 |
| Limit the other writer and delay commits | 2 / 1,507 ms | 0 / 12 |
| Delay commits alone | 2 / 0 ms | 0 / 0 |
| Remove both settings | 1 / 0 ms | 0 / 0 |

The existing service charts showed 192 KiB and 24 writes for the database in both the baseline and
database-limited trials. The other writer recorded 192 KiB and 48 writes in all six trials. Those totals
gave no indication of the change in waiting time.

A second build also recorded `full` stall time, when all non-idle tasks in the service were stalled on
I/O, and the 10-, 60- and 300-second averages for both counters. Two cases show the limits of these
additional series.

- **Which task stalled?** We ran a writer in the database service on a separate disk. The service's
  write limit applied only to that disk. The service accumulated 1,182 ms of `some` and 1,132 ms of `full`
  stalls. No database sync crossed 32.768 ms. With the 95 ms commit delay added, the service accumulated
  1,222 ms of `some` stalls and the median commit took 97 ms. The writer made all 13 slow sync calls.
- **When did the pressure stop?** After we lifted the other service's limit, its 10-second `some`
  average still ranged from 5.56% to 8.28% during the complete seconds of the commit-delay-only trial.
  Its stall counter did not advance.

Discovery also matters. In a separate startup test, two bursts of 16 synchronized writes each added
about 1,034 ms to the writer's kernel counter. The first burst ended before discovery and had no samples.
The second burst appeared in the history after the chart had a baseline.

#### Cost of keeping service history

In a four-vCPU guest we ran the Agent with 256 synthetic service cgroups, each with one sleeping task.
We disabled other workload collectors, streaming, health and ML. After discovery we measured 12 collection
cycles per run, rotating the build order across three runs per build. The table shows additional service
charts and dimensions, median whole-Agent resident memory at the end of each run, and the range of
cgroup collector thread CPU time per cycle across runs. RAM mode used 2,048 history entries.

| Service I/O pressure | Extra charts | Extra dimensions | Agent RSS | Collector CPU per cycle |
| --- | ---: | ---: | ---: | ---: |
| Standard build | 0 | 0 | 64.6 MiB | 36.0–90.1 ms |
| `some` stall time | 256 | 256 | 67.6 MiB | 36.8–37.7 ms |
| All four charts | 1,024 | 2,048 | 84.9 MiB | 38.0–39.1 ms |

In a separate DBEngine check, one run per build gave 40.0, 43.4 and 47.3 MiB of Agent RSS respectively.
These short tests did not measure long-term retention or streaming costs.

We observed 12 opens and reads of `io.pressure` on each of three watched services over the 12 cycles
in every run. The collector thread made 39,936 read calls per run in all three builds. One control run
had uneven sampling and unusually high CPU use. The results cannot resolve a small CPU difference.

For comparing services after an incident, the single `some` stall-time series preserved the distinction
between services with one eighth of the extra dimensions of the four-chart build. Check any rise against
database waits, WAL volume latency and other tasks in the service.

### Delay above the backing disk

In another guest we added 60 ms of write delay to one of two device-mapper volumes on separate ext4 mounts.
The median commit took 67.5 ms when we delayed the WAL volume. With the delay on the other volume and a
65 ms `commit_delay`, the median was 69.1 ms. The median PostgreSQL `fdatasync` fell from 67.1 to 3.6 ms.
The median IOPing write on the WAL mount fell from 65.8 to 3.1 ms. The slow probe moved to the other mount.
On the WAL volume itself, median write await fell from 34 to 2.1 ms. In the first trial the backing
disk heatmap showed no requests above 32.768 ms. Check the mapped volume even if the backing disk looks fast.

With `track_wal_io_timing` enabled, `pg_stat_wal.wal_sync_time` increased by 1,683 and 104 ms respectively.
The Agent's one-second PostgreSQL active-session samples showed zero sessions waiting on I/O inside
both windows. A separate observer sampling the backend roughly every 6 ms saw `WalSync` in both cases.
In a separate trial the two writers shared one cgroup. All 24 slow calls among the two traced tasks came
from the other writer. Grouping by cgroup alone would have put them under the database's identity.

### A sync inside a write

With `wal_sync_method=open_datasync` and delay on the WAL volume, all 24 client commits included a
`pwrite64` with no separate sync syscall by the backend. In a repeat, the kernel's ext4 entry and exit
events placed one successful sync inside each write. The median write took 69.1 ms and the nested sync
69.0 ms. PostgreSQL recorded WAL write time and zero separate WAL syncs. Both the write and sync heatmaps
showed slow calls.

### Limits and next decision

Quiet I/O pressure could coexist with slow syncs. In a separate mapped-volume `fsync` run, the baseline
median commit was already 26 ms. During a trial with artificial delay only on the other volume, 22 of 24
database `fsync` calls exceeded 32.768 ms. Database `io.pressure` rose by just 0.8 ms. The WAL-mount IOPing
write median reached 38.9 ms and the backing disk also showed slow requests. This run cannot establish
what caused the database stalls.

Setting both ext4 journal batching limits to 60 ms on a memory-backed volume failed to produce a
predictable 60 ms stall. With two alternating PostgreSQL backends, median commit latency was 1.5 ms
before the change and 1.6 ms with it.

These comparisons used controlled delays and known tasks. They do not measure production frequency,
the cost of the eBPF probes or a shared database serving many clients. Revisit workload timing if an operator still
cannot tell which workload needs attention after checking database waits, I/O pressure, limits and volume
latency in a real incident. Test the filesystem or VFS boundary and keep the issuing task distinct from
the affected transaction.

## RAID1 writes, MD preflushes and member-disk latency

Plain writes produced zero MD preflushes. With 16 workers, 32 `fdatasync` calls reached the array as 32 preflushes, while each virtual member dispatched 16–22 flush requests. The MD chart counted the arrivals at the array. Each disk heatmap counted the flushes its member dispatched alongside the 512 data writes.

Eight fresh Debian 13 amd64 guests on Linux 6.12.111 used binaries built from master `37ec6ca9f3`. Each guest had a healthy 512 MiB RAID1 with two write-back virtio-blk members and four queues per member. The array used no persistent MD metadata, and resync stayed idle. The workload used the raw array, with the guest root and evidence on separate devices. Workers issued synchronous, aligned 4 KiB `O_DIRECT` writes to preallocated, disjoint regions. One or 16 threads shared four vCPUs. The Agent and plugin shared three, and the observer used the eighth. The Agent ran throughout, and the Go plugin ran in the three tracing-enabled modes. The four modes were tracing off, `mdflush` only, `disk` only and both jobs. The second pass reversed the mode order. Enabled jobs polled every second.

### What the array and the members counted

Each of the 32 correctness bursts wrote 512 blocks. After the final chart sample and the end of tracing, a separate readback verified all 512 blocks. Periodic sync meant one `fdatasync` per 16 successful writes on each thread, giving 32 calls at either concurrency. With the worker's descriptor held open through drain, a private tracefs instance counted preflush bios at `md_submit_bio` and independently at the array's block bio queue. On each member it paired first issue with final completion by kernel request pointer, checked standard block tracepoint counts and bucketed the elapsed nanoseconds. Both members and the array also had matching checksums over the 65 MiB prefix containing all worker regions at the end of each guest. [MD array flush requests](README.md#md-array-flush-requests) · [Block request latency](README.md#block-request-latency)

The table shows counts for one correctness burst. MD preflushes are counted at the array. Each member received 2 MiB of data per burst. Member request counts are per disk, and the ranges span the observed members and runs.

| Write workload | Workers | MD preflushes | Member data requests | Member flushes dispatched | Dispatched requests per member |
| --- | ---: | ---: | ---: | ---: | ---: |
| Plain | 1 | 0 | 512 | 0 | 512 |
| Plain | 16 | 0 | 512 | 0 | 512 |
| Periodic sync | 1 | 32 | 512 | 32 | 544 |
| Periodic sync | 16 | 32 | 512 | 16–22 | 528–534 |

The 16 exported MD counter deltas matched both MD traces. In the disk-enabled guests, the 32 member heatmap deltas counted all 16,791 traced requests. Every exported bucket matched its native map. The trace recorded zero lost events or missed MD probes, and the disk collector recorded zero dropped completions. All three charts stayed flat in the idle controls. Summing the Agent’s one-second stored rates through drain reproduced each raw chart total to within 0.01 request.

The block layer can batch pending flushes. In each periodic burst, every member received 32 zero-byte parent requests. Their completion did not add observations to the heatmap because the member never dispatched those parent requests. The dispatched flush counts matched each member’s Linux disk statistics. The trace and collector clocked the request at different instants. Across the 32 member heatmaps, 1–9 observations per heatmap would have to move between buckets to reconcile the distributions. The p95 bucket agreed in all 32 comparisons.

### Workload and collector cost

Each row spans two runs with the independent traces detached. Workers submitted writes for four seconds and waited for their final operation to finish. IOPS counts successful application writes per elapsed second, including time spent waiting for scheduled syncs. Write and sync p95 use the nearest rank across all workers’ timings for each system call. Worker CPU sums the writing threads' CPU clocks. Go CPU covers the whole plugin process. The BPF column uses a separate repeat with kernel program runtime accounting enabled. Each CPU column is in microseconds per successful application write, numerically equal to CPU-seconds per million writes. Kernel program time can overlap worker CPU.

| Write workload | Workers | Tracing | Thousand writes/s | Write p95 (µs) | Sync p95 (ms) | Worker CPU (µs/write) | Go CPU (µs/write) | BPF CPU (µs/write) |
| --- | ---: | --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Plain | 1 | Off | 3.40–3.45 | 395–396 | — | 69.1–70.7 | 0 | 0 |
| Plain | 1 | MD | 3.71–3.93 | 340–358 | — | 62.3–63.3 | 0.53–0.65 | 0.33–0.37 |
| Plain | 1 | Disk | 3.61–3.63 | 367–382 | — | 68.4–69.2 | 0.84–1.07 | 6.35–6.79 |
| Plain | 1 | Both | 3.72–3.75 | 363–371 | — | 66.6–66.7 | 1.03–1.09 | 6.73–6.95 |
| Plain | 16 | Off | 23.57–23.62 | 927–946 | — | 32.6–33.4 | 0 | 0 |
| Plain | 16 | MD | 24.19–24.51 | 926–936 | — | 32.8–34.5 | 0.07–0.08 | 0.29–0.30 |
| Plain | 16 | Disk | 23.33–24.27 | 922–980 | — | 38.0–38.1 | 0.15–0.16 | 5.01–5.51 |
| Plain | 16 | Both | 23.13–24.83 | 920–984 | — | 36.0–38.2 | 0.14–0.15 | 4.95–5.31 |
| Periodic sync | 1 | Off | 0.22–0.94 | 438–487 | 29.5–131.3 | 78.9–99.3 | 0 | 0 |
| Periodic sync | 1 | MD | 0.36–1.53 | 429–513 | 16.1–81.7 | 76.9–84.4 | 0.89–6.10 | 0.47–0.53 |
| Periodic sync | 1 | Disk | 0.20–0.24 | 515–527 | 128.0–157.0 | 84.1–88.1 | 11.52–12.28 | 8.17–8.49 |
| Periodic sync | 1 | Both | 0.56–0.60 | 471–473 | 60.0–64.7 | 82.8–84.8 | 5.98–10.81 | 7.82–10.69 |
| Periodic sync | 16 | Off | 3.13–7.16 | 905–916 | 52.8–262.7 | 41.1–45.6 | 0 | 0 |
| Periodic sync | 16 | MD | 5.75–7.98 | 919–935 | 46.1–87.2 | 42.4–44.0 | 0.26–0.57 | 0.40–0.41 |
| Periodic sync | 16 | Disk | 2.57–5.04 | 916–1,010 | 92.4–220.8 | 46.4–51.5 | 1.05–1.16 | 5.97–6.67 |
| Periodic sync | 16 | Both | 4.02–8.44 | 964–992 | 40.9–164.1 | 48.6–51.0 | 0.59–1.00 | 5.88–5.90 |

MD alone used 0.29–0.53 µs of BPF runtime per write across these workloads. Disk alone used 5.01–8.49 µs across its issue and completion probes. At 16 workers doing plain writes, both jobs sustained 23.13–24.83 thousand writes/s versus 23.57–23.62 thousand with tracing off. Worker CPU increased from 32.6–33.4 to 36.0–38.2 µs/write. With tracing off, sync p95 varied from 29.5 to 131.3 ms with one worker and from 52.8 to 262.7 ms with 16. Even the baseline varied enough that these two passes cannot isolate the effect of tracing on periodic-sync throughput on this virtual storage backend.

## VFS read and write accounting under load

At 4,000 completed reads and writes per second, the host, app and cgroup accounted for all 32,000 worker calls, 12,000 errors and 248,000 transferred bytes. Issuing the same operations in a single burst kept the host totals exact. The cgroup reported 29,657 calls, and the app chart had no positive sample for the burst.

The installed Debian 13 amd64 Agent ran on Linux 6.12.111 in an eight-vCPU guest. The target was master `6051fb95e4`. The binaries were built at `38e53cd8d3`. The intervening changes affected only documentation and the separate PostgreSQL collector. Four workers in one app and one cgroup each used a dedicated vCPU and a private 31-byte memory file. The Agent and plugins shared three other vCPUs. The observer used the eighth. In each group of eight calls the workers checked the return values of four reads and four writes, including vectored I/O, a short transfer in each direction, EOF, one failed read and two failed writes. Each group transferred 31 bytes in each direction.

### Delivery to host, app and cgroup charts

The benchmark ran each 32,000-call control once per tracing mode. The larger workloads ran twice per mode, reversing their order on the second pass. In all 20 traced trials, the kernel counters on the four worker CPUs matched all six worker totals exactly, covering 65,024,000 calls. The host charts included other guest I/O. All 2,016 distinct host samples with kernel readings on both sides of their collection timestamp fell within those bounds.

The percentages below combine both directions and pool repeats. The cgroup columns use the difference between cumulative chart values before and after the workload. The app columns sum the available one-second stored rates. Some app counters restarted after capture loss. A displayed 0% means the stored intervals contained no positive sample. The Agent also returned gaps. Across every scoped trial, subtracting cgroup calls from worker calls gave exactly the activity ring failures on the worker CPUs.

| Schedule | Calls per trial | Worker ring drops per trial | Cgroup calls | Cgroup errors | Cgroup bytes | App calls | App errors | App bytes |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| Steady | 32,000 | 0 | 100.00% | 100.00% | 100.00% | 100.00% | 100.00% | 100.00% |
| Burst | 32,000 | 2,343 | 92.68% | 92.69% | 92.67% | 0.00% | 0.00% | 0.00% |
| Steady | 432,000 | 95,575 / 174,776 | 68.71% | 68.71% | 68.71% | 35.05% | 35.05% | 35.05% |
| Burst | 432,000 | 367,039 / 6,499 | 56.77% | 56.77% | 56.77% | 0.00% | 0.00% | 0.00% |
| Steady | 7,680,000 | 3,760,771 / 2,307,280 | 60.49% | 60.49% | 60.49% | 0.06% | 0.06% | 0.06% |
| Burst | 7,680,000 | 6,076,626 / 4,553,550 | 30.79% | 30.79% | 30.79% | 0.00% | 0.00% | 0.00% |

The 432,000-call paced trials ran at 48,000 calls/s in all three modes. At the larger steady load, scoped workers achieved about 575,000 calls/s against a 960,000/s target. The two large scoped bursts both achieved about 2.14 million calls/s, yet their cgroup delivery differed substantially, at 20.88% and 40.71%. Capture loss invalidates pending app assignments. The reader can keep charging delivered events to the cgroup while waiting for a verified app scan. The guest logged both capture failures and missed app scans. [Scoped reader](workload/scoped_runtime.go)

### Worker and collector CPU

Each cell gives **worker / eBPF plugin CPU seconds per million completed worker calls**, using the mean for repeated trials. Worker CPU sums the four process clocks and includes kernel tracing and timed waits in paced runs. Plugin CPU covers all its threads from before the workload through at least three seconds after the last worker finished. The 13–17 second measurement windows include background collection. During separate idle observations, host-only collection used 1.5–2.2 ms of plugin CPU per wall-second and scoped collection used 34.8–38.7 ms. This fixed cost weighs more heavily in the 32,000-call controls.

| Schedule | Calls per trial | Tracing off | Host only | Scoped |
| --- | ---: | ---: | ---: | ---: |
| Steady | 32,000 | 7.172 / 0.000 | 7.878 / 0.746 | 8.824 / 56.950 |
| Burst | 32,000 | 0.775 / 0.000 | 1.166 / 1.035 | 2.075 / 15.807 |
| Steady | 432,000 | 6.822 / 0.000 | 6.631 / 0.050 | 7.636 / 4.079 |
| Burst | 432,000 | 0.760 / 0.000 | 1.012 / 0.059 | 2.129 / 4.388 |
| Steady | 7,680,000 | 6.196 / 0.000 | 5.891 / 0.004 | 6.864 / 0.805 |
| Burst | 7,680,000 | 0.803 / 0.000 | 0.951 / 0.003 | 1.832 / 0.316 |

In the large bursts, enabling host-only tracing raised worker CPU from 0.803 to 0.951 seconds per million calls. Enabling app and cgroup attribution raised it to 1.832. The scoped plugin used another 0.316 seconds per million completed workload calls, including the calls that lost their attribution record. These measurements cover memory-backed I/O with four concurrent workers. [VFS collection and attribution](README.md#vfs-operations)

### VFS kernel map prototype

This comparison uses the same Debian 13 amd64 guest, Linux 6.12.111, four workers and eight-operation I/O sequence as the [ring benchmark](#vfs-read-and-write-accounting-under-load). The Agent and apps.plugin publish their ordinary classifications. The ring control was rebuilt from `f4c2bf57bc`. The prototype at `996d99cf9b` adds a cumulative map per process image and a separate map per cgroup. It still uses the ring to capture the classifier’s proc reads. Each witness includes the image counters at that observation. The workload and metadata publishers need no protocol changes.

Each 32,000-call run produces **16,000 reads, 16,000 writes, 4,000 read errors, 8,000 write errors and 124,000 returned bytes in each direction**. Worker return values supply the expected counts. The workers have four dedicated vCPUs, so the corresponding kernel counters provide an independent check. Host charts also include the rest of the guest. App and cgroup measurements compare cumulative Agent samples before the workload and after drain. For app counters that reset, the stored one-second call rates show whether any positive sample survived.

#### Chart delivery and CPU

The prototype delivered every call, error and byte to both scoped charts in both bursts at 1.82 and 1.86 million calls/s. The ring controls ran at 1.65 and 1.64 million calls/s. In each, the cgroup shortfall equaled the number of failed activity reservations on the worker CPUs. Both app series reset and had zero positive stored call samples during the ring burst. The map runs had zero failed image inserts, failed cgroup inserts, unstable image captures or lost witnesses across the guest.

| Backend and trial | Schedule | App calls delivered | Cgroup calls / errors / bytes | Worker CPU s/M calls | eBPF plugin CPU s/M calls |
| --- | --- | ---: | ---: | ---: | ---: |
| Ring 1 | Steady | 32,000 | 32,000 / 12,000 / 248,000 | 9.036 | 33.916 |
| Ring 2 | Steady | 32,000 | 32,000 / 12,000 / 248,000 | 8.721 | 27.238 |
| Maps 1 | Steady | 24,472 | 32,000 / 12,000 / 248,000 | 8.515 | 77.976 |
| Maps 2 | Steady | 32,000 | 32,000 / 12,000 / 248,000 | 8.246 | 33.478 |
| Ring 1 | Burst | 0 | 27,746 / 10,407 / 215,021 | 2.057 | 13.129 |
| Ring 2 | Burst | 0 | 25,055 / 9,393 / 194,197 | 2.196 | 52.548 |
| Maps 1 | Burst | 32,000 | 32,000 / 12,000 / 248,000 | 1.942 | 10.573 |
| Maps 2 | Burst | 32,000 | 32,000 / 12,000 / 248,000 | 1.857 | 11.913 |

In the second map burst, the app published the full increase in all six counters and held it over several polls. A missed scan **after delivery** then reset the app series. The stored read and write samples each integrated to approximately 16,000. Subtracting the last cumulative sample across that reset would hide the delivered burst.

The two trials per backend used opposite workload orders. Worker CPU sums the four process clocks. Plugin CPU includes background collection through drain over 14.0–15.1 seconds, divided by only 32,000 worker calls. Both burst runs used less worker CPU with maps. The wide plugin CPU range, including the paced runs, limits any comparison of collector cost. The dedicated worker CPU kernel counters matched all six worker totals in all eight runs. Of 906 whole-host chart values with bracketing kernel reads, four fell below the lower bound at one idle timestamp in the second ring run. The whole-host observations include guest traffic.

#### Where 7,528 paced calls left the app total

The development collector keeps the VFS counter maps and the ring for identity. In the first paced map trial, the four workers completed 4,000 groups of eight calls. The kernel counters on their CPUs and the cgroup chart accounted for every group. The app was short by exactly 941 groups, and VFS reported two missed classifications during the work. Debian replays traced the loss to the new app baseline taken after a classification gap.

| Paced trial | Read calls | Write calls | Read errors | Write errors | Read bytes | Write bytes |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| Workers, kernel on worker CPUs, and cgroup | 16,000 | 16,000 | 4,000 | 8,000 | 124,000 | 124,000 |
| App after recovery | 12,236 | 12,236 | 3,059 | 6,118 | 94,829 | 94,829 |
| Missing from app | 3,764 | 3,764 | 941 | 1,882 | 29,171 | 29,171 |

**Original Debian run.** The first warning about two missed scans occurred during idle, at 13:35:16.001 UTC. The app counter was zero before paced work began at 13:35:17.617. From 13:35:17.400 through 13:35:19.478 the witness ring consumer position stayed fixed while apps.plugin continued reading proc entries. At the last observation 193,536 bytes were pending in the 1 MiB ring. By 13:35:19.499 the reader had caught up. The app sample timestamped 13:35:19.498 still showed zero. At 13:35:20.001 VFS reported two more missed scans. Both map insertion failure counters, the unstable-image counter and the witness-loss counter stayed flat through the workload.

At the scheduled pace, 941 groups take 1.882 seconds. The deficit is consistent with omitting the work from startup until the reader caught up. Nine positive stored app samples integrated to 12,236 calls per direction, matching the raw app counters. A later direct read of one worker’s unchanged image retained all 1,000 of its paced groups. The original capture had no Go runtime trace, scan sequence numbers or per-worker recovery baselines. It cannot identify what first delayed VFS or exactly which groups it omitted.

**Why the prototype dropped app attribution.** Before the queue fix, the Go feed published each complete classification, kept only its latest snapshot and gave each subscriber one pending notification. If three frames arrived before VFS processed that notification, it saw only the newest snapshot. A skipped scan could have reassigned a process. Detecting the gap made VFS clear its app assignments and witnesses, then use the current image counters as the baseline for new attribution. The next verified scan credited only subsequent increases. Cgroups kept their own counter history. [Classification receiver](workload/feed.go) · [Publisher and subscriber](workload/service.go) · [Gap recovery](workload/scoped_runtime.go) · [Image baselines](workload/vfs_maps.go)

**Unforced Debian replay.** While the workers were active, the Go runtime recorded a 2.296-second stop-the-world pause at the start of garbage collection. It began as the feed receiver grew a slice while decoding the app rows. apps.plugin finished scans 18, 19 and 20 about one second apart. When Go resumed, the receiver delivered all three within a millisecond on the same connection. VFS went directly from scan 17 to 20. The four images still held all 32,000 calls. Recovery skipped 13,256 calls, and the app published 272 before its series reset and 18,472 afterwards. Together these account for all 32,000. A Go runtime thread accumulated 4.83 seconds of guest run-queue wait around the stall. The trace establishes the pause and the batched delivery, but leaves the reason for the long pause unresolved. A separate idle gap in the same replay occurred when the VFS subscriber was runnable for 1.85 seconds before it ran, while the feed continued publishing.

**Controlled Debian replay.** Delaying only the VFS subscriber’s classification updates for 2.6 seconds left both classifier publication and chart collection running. When VFS applied scan 38 after 35, the four image counters contained 3,016, 3,016, 3,024 and 3,024 calls above their previous baselines. Recovery adopted all 12,080 calls as baseline. The app published 7,264 calls before the reset and 12,656 afterwards, giving **19,920 credited + 12,080 skipped = 32,000**. Both the unforced and controlled replays reproduce the point where work leaves the app total. The number of calls skipped depends on when recovery runs.

#### Ordered delivery of VFS app classifications

The VFS subscriber now keeps up to four pending scans and applies them in publication order. The three scans seen together in the Debian replay fit within that bound. The subscriber also applies queued scans from its enrolled publisher before acting on a disconnect. After an overflow, the first retained scan with both observations establishes a new app baseline. A regression evicted one of five queued scans and recovered the four retained frames, including a change of app. A late subscriber also kept the first complete frame queued behind its partial enrollment frame. Under repeated witness loss, the reader released retired process images as it discarded each covering frame, with no I/O credited to an unverified app. [VFS reader](workload/service.go)

In a regression with a single process image, three scans arrived between reader updates and the process changed apps at the middle scan. The original reader credited 2 of 20 read calls. The queued reader credited 12 to the old app and 8 to the new one, with matching errors and bytes. Disconnecting the publisher before delivery gave the same totals. Delivering five scans before an update reported one missed scan and resumed attribution after a new baseline. [Regression tests](workload/vfs_maps_test.go)

We reran the four-worker paced workload on Debian 13 amd64, Linux 6.12.111, using the queue fix at `9749e2987e`. Each worker completed 1,000 groups of eight calls over eight seconds. The stock run used the uninstrumented collector. The delayed run used the same Agent, apps.plugin and VFS kernel object, with a diagnostic build that deferred VFS classification updates for 2.6 seconds while chart collection and witness draining continued.

| Debian run | Worker calls | App chart calls | Cgroup chart calls |
| --- | ---: | ---: | ---: |
| Stock | 32,000 | 32,000 | 32,000 |
| Delayed VFS subscriber | 32,000 | 32,000 | 32,000 |

In both runs, each chart gained **16,000 reads and 16,000 writes**, including 4,000 read errors and 8,000 write errors, with 124,000 bytes returned in each direction. All six values matched the workers’ checked returns, the kernel counters on their dedicated CPUs, the sum of the four process-image entries and the cgroup map entry. The raw chart counters advanced without a reset. The stored one-second call rates also integrated to within 0.001 call of 16,000 per direction for each chart. Both runs drained the witness ring, with zero new witness losses, unstable image captures or failed map insertions during paced work.

In the delayed run, scans 21 and 22 arrived during the pause. Scan 23 arrived just after release, and the subscriber took all three together 4.837 seconds after the workload started. It applied 21, 22 and 23 in that order, with zero missed scans. The subscriber credited every call from the four process images to the app. In the earlier subscriber-only delay, the single-snapshot reader had credited 19,920 and skipped 12,080.

#### Reclassification and exit between polls

The real apps.plugin gauges moved from 5 workers in one app and 1 in the other to 4 and 2 when one worker changed its `comm`. PID, process birth, executable and cgroup stayed fixed. With work on opposite sides of confirmed classifications, all four measured runs assigned 232 calls to the old app and 376 to the new app. Each app had zero calls from the other phase. Both error and byte totals matched the workers for each phase. A cgroup containing the switcher received both bursts.

A second, already classified worker contributed 136 calls to seed its chart, then issued 296 calls and exited before the next VFS poll. Each backend credited the final 148 reads and 148 writes, 37 read errors and 74 write errors, and 1,147 bytes in each direction exactly once to the app and cgroup. In the two final map runs, the worker was reaped about 56 ms after the preceding poll and 943–944 ms before the next one. Idle workers kept the two app charts present, and a direct image-map read still found the exited worker’s counters.

A separate run placed the rename **between** app scans. The worker finished 184 calls and acknowledged the rename less than 0.5 ms later. A passive observer of the identity ring saw the first post-rename proc read 993 ms later, with the same image and no intervening witness for that PID. The old app received all 184 calls, 23 read errors, 46 write errors and 713 bytes in each direction. After proof of the new assignment, the next 328 calls, 41 read errors, 82 write errors and 1,271 bytes per direction went to the new app. The cgroup received all 512 calls exactly once.

A worker that **started and exited entirely between app scans** gave a different result. It completed 152 checked calls and was reaped before the next scan. The ring recorded no classifier witness for its PID and no witness loss. Its retained executable-image row and its cgroup each contained 76 reads, 76 writes, 19 read errors, 38 write errors and 589 bytes per direction. Both app charts gained zero. This distinguishes recovering final work for an already classified process from assigning a short-lived process that apps.plugin never observed.

#### Memory and capacity

On this eight-vCPU kernel the scoped ring control used **1,067,456 bytes** across its BPF maps. The prototype used **6,251,016 bytes**, an increase of **4.94 MiB**. The preallocated image hash used 4,197,440 bytes for 16,384 slots. The cgroup hash used 986,048 bytes for 4,096 slots. Both have 168-byte values. Both implementations allocate 1,065,240 bytes for a ring with 1 MiB of data capacity. These numbers sum the kernel’s per-map `fdinfo` memory figures by unique map ID. The hash figures include allocated capacity and kernel bookkeeping. Plugin heap, BPF program memory and process RSS are separate. [Kernel map memory reporting](https://github.com/gregkh/linux/blob/v6.12.111/kernel/bpf/syscall.c#L804-L840) · [Preallocated hash accounting](https://github.com/gregkh/linux/blob/v6.12.111/kernel/bpf/hashtab.c#L2113-L2146)

A separate disposable guest filled the maps with synthetic keys after the timed runs. The image hash started with 55 real keys and accepted 16,329 more. With that hash full, a new worker made 248 checked calls. Its CPU registered **248 failed image inserts and zero failed cgroup inserts**. The previously admitted cgroup and the host counted all the calls, errors and bytes. The cgroup hash started with two real keys and accepted 4,094 more. Moving that worker to a new cgroup and issuing 296 calls produced **296 failures in each map**. The new cgroup had no row and the host remained exact. The kernel returned `E2BIG` on a new key at capacity. The reported memory of each hash was identical before and after filling it. The failure counters measure affected operations, so repeated operations on one unadmitted key each count as a failure.

#### VFS map retention under process and cgroup churn

We ran the stock collector from [#25270](https://github.com/netdata/netdata/pull/25270) (`617d932e09`) in two fresh Debian 13 amd64 guests on Linux 6.12.111. Both hashes filled through real VFS operations. With the image hash full, a newly classified worker's app chart stayed at zero. With the cgroup hash full, a newly discovered cgroup's chart stayed at zero. An already admitted control kept counting in both guests.

For process churn, a helper in one cgroup forked and reaped one child at a time. Each child made one checked 4,096-byte read. For cgroup churn, one long-lived process moved into a new cgroup, made the same read, returned home and removed the empty cgroup. We counted keys in both maps between batches, then sampled each new identity separately near capacity. Elapsed times start at the first churn read and include the time spent sampling between batches.

| Churn | Map occupancy at start → full | First identity refused | Elapsed from start | Departed workload keys still present after drain |
| --- | ---: | ---: | ---: | ---: |
| Process images | 672 → 16,384 | Child 15,713 | 40.35 s | 15,712 reaped children |
| Cgroups | 4 → 4,096 | Cgroup lifetime 4,093 | 10.658–10.759 s | 4,092 deleted cgroups |

In each guest the first guest-wide admission failure and the first on the churn CPU occurred on the same identity. The next eight identities were also refused. The nine refused children produced nine failed image inserts. The nine refused cgroups produced 18 failed cgroup inserts because both the write that moved the process into the new cgroup and its read completed there. Failed inserts count operations. During process churn, the cgroup map stayed at four keys. During cgroup churn, the image map stayed at 672. The same key sets remained at the next idle census, 20.9 seconds after the process drain census and 6.9 seconds after the cgroup drain census. At that point only 10 of the 16,384 image entries matched a live PID and birth time, and only four of the 4,096 cgroup IDs matched an existing directory in the cgroup run.

Each chart probe kept its worker alive through app classification and cgroup discovery. The worker completed 256 reads and 256 writes, including 64 read errors and 128 write errors, with 1,984 bytes returned in each direction. Before churn, both the control and a second classified worker delivered all six expected values to the app and cgroup charts in both guests. After churn we repeated the probe with the original control and a newly started worker. The new worker used an admitted cgroup in the process run and a newly created cgroup in the cgroup run.

| Full map | Worker after churn | Worker CPU kernel calls (read / write) | Whole-host chart calls (read / write) | App chart calls | Cgroup chart calls |
| --- | --- | ---: | ---: | ---: | ---: |
| Process images | Control | 256 / 256 | 6,081 / 572 | 512 | 512 |
| Process images | Fresh worker | 256 / 256 | 6,068 / 518 | 0 | 512 |
| Cgroups | Control | 256 / 256 | 6,180 / 557 | 512 | 512 |
| Cgroups | Fresh worker in new cgroup | 256 / 256 | 6,183 / 488 | 512 | 0 |

Both zeroes were visible chart values. The corresponding kernel key was absent before and after the probe, and all 512 calls incremented that map's failed-insert counter on the worker CPU. The surviving scope's calls, errors and bytes matched the worker. Neither probe lost an identity witness or recorded an unstable image.

The host chart includes background I/O. It gained exactly the worker's 128 write errors in each of the eight probes, and the dedicated worker CPU matched all six checked values each time. We also compared timestamped host chart values with independent whole-guest kernel reads. Of 96 bracketed values per guest, all 96 in the process run and 76 in the cgroup run fell inside the bounds at the chart timestamp. The other 20 were read/write call and byte values after the cgroup map filled. All 20 fit when the lower bound used one earlier kernel sample, within 60 ms of the timestamp. The collector reads host totals before it walks the cgroup map and publishes the chart. [Collector](collector/vfs/collector.go) · [Scoped collection](workload/scoped_runtime.go)

#### Reclaiming final VFS counters

Two Debian 13 amd64 guests on Linux 6.12.111 repeated the process and cgroup workloads above with the retirement fix at `50099d7e07`. Each ran 1,024 more lifetimes than the corresponding counter map has slots. The control and a newly classified worker each performed 512 checked calls before and after churn. Each app chart, cgroup chart and dedicated worker CPU recorded 256 reads, 256 writes, 64 read errors, 128 write errors and 1,984 returned bytes per direction. The host chart also includes I/O from the Agent and the rest of the guest.

| Debian workload | Lifetimes exercised | Highest sampled occupancy / capacity | Departed workload keys after ring drain | Departed workload keys at next idle census |
| --- | ---: | ---: | ---: | ---: |
| Process images | 17,408 | 1,595 / 16,384 | 512 | 0 after 5.538 s |
| Cgroups | 5,120 | 1,955 / 4,096 | 1,642 | 0 after 5.524 s |

Occupancy was sampled between batches. The reported maxima are lower bounds on the instantaneous peaks, and the idle-census times are upper bounds on when the last measured key disappeared. Across both guests, failed image and cgroup insertions, failed lifetime registrations, and kernel-reported skips of the exec, final-signal and cgroup-free probes all stayed at zero. Both guests restored their initial BPF object inventories after detach.

A separate classified worker exited immediately after its final 512 calls. The cgroup trial also removed its directory before the next chart sample. Both scoped charts counted that burst once. The image key disappeared in both trials. The deleted cgroup key disappeared, and the empty cgroup kept in the process trial remained available. A native regression separately verifies that an exited leader can still have a sibling doing I/O, that a nonleader exec retires only its preceding generation, and that an empty, existing cgroup keeps its counters. [Native lifetime regressions](tests/kernelcoverage/vfs_lifetime_linux_test.go)

On this eight-vCPU guest the scoped maps used 7,989,776 bytes of kernel-accounted memory, 1.66 MiB above the original map prototype. The 16,384-slot signal index accounted for 1,574,720 bytes. Each native counter row grew from 168 to 176 bytes for the terminal timestamp. The census scans active and terminal rows in batches even when every image is still live. These churn runs measured occupancy and delivery. They did not measure steady-state CPU at 16,384 active images.

The app reader waits for the relevant classification cut and settles any attributable tail before acknowledging the terminal image row. On kernels whose BTF supports the cgroup lifetime callback, Linux frees a deleted cgroup after outstanding references and an RCU grace period, which lets a VFS completion finish its cgroup update across a migration. Cgroup counting remains available without the callback, with rows retained until detach. The existing charts and classifier messages still use the same identifiers and fields. [Process-image lifetime](bpf/vfs_image_lifetime.h) · [Cgroup lifetime](bpf/vfs_cgroup_lifetime.h) · [Attribution logic](workload/vfs_maps.go)

A separate saturation trial filled the counter and signal indexes with synthetic entries and used two real workers at the boundary. The first worker tried while all 16,384 counter slots were occupied and acquired a signal-index slot. After 16,375 counter slots were freed, that worker retried successfully, recording four reads, four writes and 31 bytes each way. A different worker could not start app accounting while the signal index remained full. Reaping the first worker released its reservation. We keep the live worker’s reservation so it can retry after counter space opens. While all lifetime slots are reserved, a new process image can still be refused even when counter slots are available.

Linux counts tracing callbacks skipped by its recursion guard. The VFS warning includes those skips. A skipped final signal callback can keep an exited image in the map until the kernel reuses the tracked signal address or the collector detaches. The kernel counter identifies a missed invocation but does not give the process identity. [Linux tracing trampoline](https://github.com/gregkh/linux/blob/v6.12.111/kernel/bpf/trampoline.c#L839-L850) · [Native diagnostics](internal/vfs/reader_libbpf.c)

#### VFS poll cost with live processes and cgroups

The Debian comparison used the last PR build before retention (`617d932e09`) and the retention PR head (`1a119a75c8`). Each revision and workload started in a fresh Debian 13 guest on Linux 6.12.111 with eight vCPUs and 4 GiB of RAM. Only one guest ran at a time. The Agent, apps.plugin, kernel and one-second scoped VFS configuration were the same across builds. [Before retention](https://github.com/netdata/netdata/commit/617d932e092880c0d46d25098d5b083d8b2ee82d) · [After retention](https://github.com/netdata/netdata/commit/1a119a75c8007d06d0dbf65fecc528bf5760e77b)

The process workload put sleeping workers in one cgroup. The cgroup workload used one process to read once in each new cgroup, then moved it back and kept the empty directories. The combined workload put one sleeping worker in each new cgroup. Each seeded read populated a real kernel map entry. At each level the fixture checked the live identities before and after the idle window. It also checked that every target cgroup had published its seed read before timing started.

A six-second warmup was too short with the default cgroup network-interface helper. During the pre-fix 1,024-cgroup pilot, the process-image map grew from 7,026 entries to its 16,384 limit while the workers were idle. For the steady measurements the networkless guest used a no-op interface lookup, kept the real cgroup publisher, and waited for the exact cgroup IDs and seed counts in two fresh chart samples at least two seconds apart. The fixture also checked image-map occupancy before timing. Timing started after all target cgroups had appeared in the VFS charts. [Cgroup discovery and helper](../../../collectors/cgroups.plugin/cgroup-discovery.c)

Idle CPU is the eBPF plugin's total process CPU time divided by the 32-second idle window, expressed as a percentage of one vCPU. Poll duration is wall time inside VFS `Collector.Collect`, including time waiting for the scope lock. It excludes the framework work that follows collection. The matched diagnostic builds recorded durations and classification generations. Plugin CPU includes the recorder's work. The p95 is the nearest-rank 95th percentile of polls that started and finished inside the window. Chart queries and the test burst ran outside the window.

Each cell gives **before / after retention**. Population is the number of added live workers, cgroups, or both. Each zero row is the control from that pair of guests.

| Population varied | Added | Idle CPU (% of one vCPU) | Poll p95 (ms) | Poll max (ms) |
| --- | ---: | ---: | ---: | ---: |
| Processes | 0 | 4.49 / 3.84 | 0.94 / 0.95 | 1.04 / 1.03 |
| Processes | 128 | 4.07 / 4.37 | 0.33 / 0.98 | 1.16 / 1.25 |
| Processes | 1,024 | 4.63 / 4.35 | 0.66 / 1.11 | 0.74 / 1.93 |
| Cgroups | 0 | 3.56 / 3.56 | 0.46 / 0.87 | 0.86 / 1.63 |
| Cgroups | 128 | 4.37 / 4.40 | 2.64 / 3.78 | 5.60 / 3.89 |
| Cgroups | 1,024 | 10.00 / 10.87 | 16.93 / 16.43 | 18.49 / 23.62 |
| Processes and cgroups | 0 | 4.56 / 3.92 | 0.90 / 0.98 | 2.19 / 1.74 |
| Processes and cgroups | 128 | 4.38 / 4.61 | 3.09 / 4.03 | 4.09 / 4.64 |
| Processes and cgroups | 1,024 | 10.26 / 10.42 | 16.04 / 19.87 | 18.50 / 20.79 |

All 576 timed polls took less than one second. The longest took 23.62 ms. From the start of each idle window through the following burst's chart readback, VFS applied all 599 published app classifications. The job reported zero missed cgroup updates in the idle and burst checks. In all 18 bursts the control worker, its dedicated kernel CPU, both scoped map entries, and the raw app and cgroup chart counters agreed on 256 reads, 256 writes, 64 read errors, 128 write errors and 1,984 returned bytes in each direction.

The original binaries repeated the combined workload without the timing recorder, in reverse revision order. Idle CPU before / after was **3.52% / 3.77%** with no added scopes, **4.48% / 4.66%** at 128 of each, and **11.50% / 10.71%** at 1,024 of each. Both charts counted every burst in all six stock windows. At the highest combined population, the small CPU difference changed direction between the diagnostic and stock runs.

In these trials, poll duration rose more with cgroup count than with process count. With 1,024 workers in one cgroup, the post-fix p95 was 1.11 ms. With 1,024 workers in 1,024 cgroups it was 19.87 ms. In the post-fix cgroup-only run, the image map stayed at seven keys while p95 rose from 0.87 to 16.43 ms. The combined run held 1,027 cgroup keys in both builds. The pre-fix image map held 4,115–4,130 entries, including earlier process generations and discovery helpers. The post-fix map held 1,031 at both idle censuses. These measurements cover up to 1,024 live workers and cgroups. Each build contributed one timed window per level. Small CPU differences need repeated trials to distinguish them from run-to-run variation.

#### Attribution limits

Each image's app accounting starts at its opening verified proc read. Work completed before that proof can still reach the host and cgroup. An existing app can settle the final count of a worker that disappears between polls when the image’s latest completion precedes the scan fence. A torn counter read can postpone a delta until the next sample. If a change of owner straddles an unreadable boundary, the collector drops the ambiguous interval. The installed lifecycle tests use app charts with an established baseline. An incremental chart first observed after its only burst can show no stored rate. [Attribution logic](workload/vfs_maps.go) · [Regression tests](workload/vfs_maps_test.go)

The original prototype retained every key until detach. With reclamation, a normal terminal-image census batches up to 64 keys per kernel call. Enrollment, recovery and settlement of omitted apps can still require a full stable read. At 16,384 stable image keys that read takes up to 65,537 BPF system calls. A cgroup scan at 4,096 stable keys takes up to 16,385 before acknowledgments. The identity ring carries 216-byte witnesses. [Native reader](internal/vfs/reader_libbpf.c)

## Recovery, framing and configuration

| Check | Workload and independent reference | Finding |
|-------|------------------------------------|---------|
| FD writer restart, Debian amd64, `2e21f4c596` | Kill the writer, keep its shared memory and semaphore in place, keep the worker, app and cgroup alive, then issue 42 opens after restart. Run once with an idle old row and once with a still-fresh seven-open row. | The replacement published 42 in both runs. Cgroups counted 42. Apps integrated to 41.999996 and 42, respectively. Neither replayed the old row. |
| Competing PID writers, Linux arm64, `2e21f4c596` | Race two processes immediately after writer exit and again after verifying the lock is free. Read the winning writer's fresh snapshots and check exclusion of the loser. | Both immediate attempts got `EWOULDBLOCK` in 199/200 trials. Once the lock was free there was exactly one immediate winner in 200/200. Two managed fd jobs recovered on the next two-second collection after both initially failed. The regression test now covers both cases. [PID writer tests](https://github.com/netdata/netdata/pull/25228) |
| DNS writer startup, Linux arm64, `2e21f4c596` | Keep the old DNS shared memory and semaphore, hold the writer lock through a startup attempt, then query the same running viewer while generating uniquely identifiable DNS traffic. | Two stock runs gave no fresh row within 65 seconds of release. With a five-second startup retry and ten-second publication, a fresh row appeared at 10.96 s. The default in the fix produced fresh rows at 10.93 and 10.95 s without manual restart. [DNS retry fix](https://github.com/netdata/netdata/pull/25231) |
| DNS over TCP, Debian amd64, `424f6e4836` | Compare client-validated replies, packet capture and `dns-queries` on persistent connections. The six large 3,437-byte frames each arrived in three segments (1,448 + 1,448 + 541 bytes), followed by a small reply on the same stream. | The baseline reported all six large replies as timeouts. All 20 small replies were OK, including all six follow-ups. No rows were missing. With bounded reassembly at `545a3af2cc`, all 26 returned OK. [DNS reassembly fix](https://github.com/netdata/netdata/pull/25234) |
| Sync probe cost, Debian amd64, `2b20c9f62a` | Twelve balanced blocks per mode: disabled, sync-only, and all six probes. Alternate fsync and fdatasync on clean tmpfs (800,000 calls) and a dedicated virtual ext4 disk (192 flushed 4 KiB writes). Verify kernel counts on the worker CPU. | All six versus sync-only raised median paired tmpfs worker CPU by 247 ns/call and reduced throughput by 18.1%. Ext4 results varied widely, with no reliable direction. The sync change traces each supported syscall, labels chart instances by syscall and provides a native alert. [Sync change](https://github.com/netdata/netdata/pull/25225) |

The earlier grouped sync chart also exposed a shared chart-lifecycle issue. After a live replacement removed one dimension, the Agent still listed it alongside a surviving dimension that received 115 fresh samples. The removed dimension had 115 nulls. Explicit retirement in a control removed it from live metadata and allowed re-enabling the same ID. The development sync collector now gives each syscall a labelled chart with a stable `calls` dimension. Step 21 adopted that chart design for changing entities and dropped the general dimension-retirement check. [Mount and sync tests](https://github.com/netdata/netdata/pull/25180)

### Per-node DNS charts on Debian amd64

The December 7 test used Debian 13 on Linux 6.12.111, an installed Agent and
network viewer, and one development DNS producer in an isolated loopback
namespace. The live-only baseline was `9ad91ac71c`. Revision `67e7fb1015`
added the charts. Controlled clients and resolvers recorded transactions, and a
separate packet socket traced the traffic on the same network leg.

| Check | Independent observation | Agent or reader result |
|---|---|---|
| Idle | No DNS traffic on the isolated node | Seven chart contexts, all 35 dimensions zero, and an empty live Function result. |
| Mixed UDP and TCP | 11 observed requests, including a repeated request. Nine matched replies, one unanswered tracked query. The large TCP reply occupied three segments. | Nine latency samples matched the trace. The reply chart counted three NOERROR, three NXDOMAIN, one SERVFAIL, one REFUSED and one other (EDNS code 16). One expiration and zero observation losses. The live table returned ten terminal rows. |
| Delayed collection and live cap | Complete 1,200 transactions between publications, stop the isolated producer for 22 seconds, then resume it. In a separate run complete another 1,200 in 199 ms. | The delayed run added 1,200 questions, 1,200 matched replies and 1,200 latency samples. The next idle poll added zero. The aged live table was empty. In the separate run the next live snapshot held exactly 1,000 rows. |
| Pending table full | The fixture and trace observed 600 distinct unanswered queries inside five seconds. | 600 questions, 512 expirations, 88 capacity skips and zero socket drops. A subsequent exchange completed normally. |
| TCP shared buffer limit | Keep 33 simultaneous partial TCP frames open, each declaring 65,535 bytes. | One reassembly discard at the 2 MiB limit. A following request and reply were observed. |
| Capture unavailable and restart | Remove the capture capability in an isolated run, then start a clean Agent with capture available. | The unavailable run had no DNS charts and the viewer returned HTTP 503. On restart all capture totals began at zero, and one fresh exchange counted once. |
| Kernel socket drops | The responder received all 256 UDP datagrams while the capture reader was paused. | The reader decoded 222 questions and the kernel reported 34 capture-socket drops. A second statistics read preserved the total. |
| Late expiry | Admit an unanswered query, then pause the reader and collection for 26 seconds. | The native snapshot counted the expiration once after the query had aged out of the live table. |
| Live-view contention | At `28c7f5abb6`, hold the existing live semaphore across one collection. Separately fill the private shared-memory volume to prevent the next snapshot from growing. | With the semaphore held, the chart counted one request while the live timestamp stayed fixed. With the volume full the chart counted 101. Releasing the lock or freeing space refreshed the live rows on the same inode, without restarting capture. |

The CPU trial compared the live-only baseline and the chart build with the same
two-second collection interval. Each cell below is the median CPU time over
three eight-second runs. The fixture process includes both the client and the
resolver threads. Plugin CPU came from process ticks with 10 ms resolution.

| UDP exchanges/s | Exchanges per run | Fixture CPU, live only | Fixture CPU, with charts | Plugin CPU, live only | Plugin CPU, with charts |
|---:|---:|---:|---:|---:|---:|
| 100 | 800 | 0.353 s | 0.302 s | 0.16 s | 0.20 s |
| 1,600 | 12,800 | 1.701 s | 1.684 s | 0.73 s | 0.77 s |

The chart build counted all 40,800 exchanges across its six CPU runs, and the
socket recorded zero drops in both builds. The median plugin difference at
both rates was 40 ms per eight seconds, or 0.5 percentage points of one core.
These runs measure the complete plugin on this guest. During the deliberate
22-second collection gap, the Agent stored missing samples and resumed with
an elapsed-time rate. The exact reconciliation above uses the Agent's
as-collected cumulative values.

### Opt-in DNS query history on Debian amd64

The December 7 fixture ran two synthetic clients and two resolvers over loopback on Debian.
It compared endpoint logs and a packet trace with node charts, the live DNS Function and
journal-backed Logs queries. The DNS job was the sole shared-memory writer. A default
job on a clean node produced charts and live rows while leaving the history directory absent.

With recording enabled, 11 observed requests, including one retry, produced nine replies and
one unanswered transaction. The unanswered row appeared in the window containing its five-second
deadline, even when the capture process resumed later. Reply fields were absent on that row.
The forwarding case recorded both observed legs. A burst produced 1,200 history rows and 1,000
live rows. A client-and-time filter isolated the affected resolver without supplying its name.
After the DNS job had been stopped for a real 30 minutes, node/time and client/time searches
still returned the expected incident rows. Restarting the isolated Agent preserved those results.
Two runs with journal SDK `4d59387` repeated the full 30-minute wait. Each recovered
the same nine replies and one unanswered transaction before and after the Agent restart.
The updated SDK `371bb58` passed the same incident, job-stop and restart replay with the idle
delay omitted. Paging through the burst returned 1,200 distinct rows with a page size of 137.
The facets and histogram stayed identical across all pages, including the final empty page.

The paired cost run at `13448edceb` used three eight-second trials at each rate. Both modes
produced node charts and the live table. CPU numbers below are medians, in CPU seconds per trial.
Fixture CPU includes both client and resolver threads. Plugin CPU includes capture, collection
and recording.

| UDP transactions/s | Transactions per trial | Fixture, history off | Fixture, history on | Plugin, history off | Plugin, history on |
|---:|---:|---:|---:|---:|---:|
| 100 | 800 | 0.308 | 0.309 | 0.19 | 0.41 |
| 1,600 | 12,800 | 1.759 | 1.864 | 0.78 | 1.74 |

All 40,800 offered transactions appeared in the recording-on trials, with zero observed socket
drops. The first poll showing a whole trial was 1.75–2.11 seconds after the last exchange, an
upper bound that includes chart publication and polling. The journals used 23,126,016 allocated
bytes, about 567 bytes per transaction in this traffic mix. The byte limit uses logical file
sizes, including preallocation. Operators planning to retain a busy incident window should
allow for both the event rate and whole-file rotation.

Separate fault runs exercised a blocked journal open and independent age and size limits.
Capture continued during open failure, and storage recovery made new history readable.
With recording stopped, the original interval expired under a 20-second age limit.
With a two-hour age limit, a 16 MiB byte budget evicted the original interval during load.
A separate run held the private journal volume frozen before the first open. At 1,600 UDP
transactions/s, the charts counted all 8,000 questions and replies and recorded zero socket
drops. The live table remained available. After thaw, 4,093 retained workload rows plus
3,907 recorder queue rejections accounted for all 8,000 transactions. The recorder also
accepted fresh control traffic.

Freezing only the DNS journal's ext4 mount exposed a limit of the in-process writer. During
12,000 completed exchanges, one trial continued to publish charts and the 1,000-row live
snapshot through the freeze. In another trial the live timestamp stopped advancing. The
kernel stack showed a mapped journal write waiting in `ext4_page_mkwrite`. The DNS packet
reader was waiting for Go garbage collection to stop the other goroutines. The test established
a stall across the development plugin under this condition. It did not measure how frequently
ordinary storage latency produces a similar gap.

In a run allowed to thaw without signaling the plugin, live publication resumed. The affected
interval remained partial and reported 15,468 lost socket packets. One fresh control exchange
incremented both the question and reply charts by one and yielded exactly one retained row.
Socket drops count packets and cannot give an exact count of missing queries. The initial opt-in
version accepts this temporary gap. The follow-up covers reads, writes and recovery.
[DNS history storage isolation](https://github.com/netdata/netdata/issues/25302)

Anonymous requests to the stock Agent returned HTTP 403 for both DNS history metadata and
data. Positive Logs queries and DynCfg job changes used an isolated development Agent that
granted the required access. The fixture used the Agent HTTP API and synthetic loopback traffic.
Production sign-in, the browser UI and Kubernetes networking were outside this run.

#### Latest known-good recording window

Debian 13 amd64 replays at `1f7021c852` and `3472a28ff8` compared retained rows with the recorder's answer
about coverage. The fixture used the Agent's Logs Function, DNS charts and synthetic loopback traffic.

| Check | Result |
|---|---|
| Healthy traffic | Nine replies and one timeout matched the incident fixture. A separate burst returned all 1,200 rows. |
| Disable and re-enable | A control query had one row and verified coverage before disable. The same row remained searchable once while off and after re-enable. An empty filter for the old interval returned `unknown`. A full search of a fresh quiet interval returned `verified` with zero matches. |
| Restart | All ten incident rows remained searchable. Both the matching search and an empty filter for the same interval returned `unknown`. |
| Journal open failure | The charts counted 200 replies while history storage was unavailable. After recovery the old interval returned `unknown`, one new control row appeared, and a fresh quiet interval was verified. |
| Queue overflow | The charts counted all 8,000 replies. At `3472a28ff8` the workload search matched 4,094 rows. The journal held 4,095 including the recovery marker. A search spanning the loss returned `partial`, including for a filter with zero matches. An earlier retained control was searchable once with `unknown` coverage. The recorder could verify a fresh quiet interval after recovery. |
| Retention | A 20-second age limit removed a control row while the job was off. A 16 MiB byte limit removed an old control during load. Both rows remained absent after restart, with `unknown` coverage. |

A real-journal regression at `9449398a27` also exercised a clock correction across a restart.
Removing a previous run's future-dated archive left earlier coverage `unknown`, and the next
healthy interval could be verified. In the normal-time byte-limit control at the same revision,
16 bursts of 1,200 replies evicted the old marker. The Function reported `expired` while
recording, then `unknown` after restart. The marker was absent in both searches.

The historical loss counts in the December 7 experiment above describe that build.
The latest-window recorder reports the state of the selected interval and omits the historical loss fields.

A separate microbenchmark on an Apple M4 Pro measured queue admission with the same synthetic DNS
row in six alternating runs per revision. Against `df7f9facd0`, accepted admission took 23.01 vs
25.05 ns per row at `1f7021c852` (p = 0.065). Rejecting a row when full took 11.52 vs 14.71 ns
(p = 0.002). The recorder invalidates the current window as soon as it rejects a row. Both paths
used zero allocations per row in both revisions.

### DNS-over-TCP replay with reordering and incomplete handshakes

We replayed the saved Debian capture through the DNS packet decoder from `49d2640da4` in #25234. The original 150 packets covered ten distinct TCP connections. The client and server had confirmed 26 replies, including six segmented replies and six small follow-ups on the same connection. All ten opening handshakes were present, and payloads arrived contiguously in each direction.

| Offline replay of the captured traffic | Packets fed to the decoder | Expected replies observed |
| --- | ---: | ---: |
| Original capture | 150 | 26 / 26 |
| For each of the six large replies, reorder two segments and duplicate the middle segment | 156 | 26 / 26 |
| Start observing each new connection at its SYN-ACK | 140 | 26 / 26 |

Every replay reported each reply once with NOERROR. Each connection in the capture used a different client port, so the trace contained no reconnect using the same address and port pair at both ends.

Two controlled offline cases covered behavior missing from that trace.

- **Reordered, overlapping data.** Two queued segments with different starting offsets partially overlapped. The decoder reported one successful 3,437-byte reply. This first exercise used two of the 64 queue slots. The later queue-depth comparison below repeated the check near capacity.
- **Connection reuse.** When the decoder retained closed state for an earlier connection using the same addresses and ports, observing the new connection from its SYN-ACK yielded **no row for the new query**, even after the five-second timeout. The query and reply were both supplied to the decoder. The new row appeared with either a fully observed handshake or an empty tracker. This reproduced a reader-state error in the packet path. Its frequency in live traffic is unknown. [DNS stream reader](internal/dns/tcp.go) · [DNS packet regressions](internal/dns/tcp_packet_test.go)

#### Replay after the connection reuse fix

On `49c013e117`, the same reconnect with a missed opening SYN produced one successful row for the new query. Its latency was 10 µs, measured from the new request. The empty-tracker and fully observed handshake controls also produced the new row once. The packet-level regression covers both closed streams and streams with an incomplete DNS message when the addresses and ports are reused. It also checks that a matching SYN-ACK preserves client data sent on the opening SYN and that a duplicate SYN-ACK preserves a partially received query. [Reader fix and regressions](https://github.com/netdata/netdata/commit/49c013e117e9b46e92ab35f024730417ce6541f5)

All three variants of the saved Debian capture again produced 26/26 successful replies exactly once, including all six large replies and their six same-connection follow-ups. There were no false timeouts. The two-segment overlap control still produced one complete reply. These were offline runs with the same capture, endpoint records and replay inputs on both revisions.

#### Repeating an unanswered question on a new TCP connection

The offline control issued the same DNS transaction ID, name and type on two connections that reused both IP addresses, the client source port and the server port. The first request arrived at 1.0 s, the retry at 2.0 s and the only reply at 2.1 s. The first request's five-second deadline was 6.0 s. We ran each revision with the full second handshake and with the opening SYN omitted.

| Reader revision | Reply latency in both handshake variants | Old request at 6.0 s |
| --- | ---: | --- |
| `49c013e117` | 1.1 s from the original request | No timeout row |
| `5ab0c7a820` | 100 ms from the retry | One timeout at the original deadline |

The earlier reader at `49d2640da4` also showed the 1.1 s latency with a fully captured handshake. The fixed reader returned one successful row before the deadline and both rows at the deadline. Subsequent snapshots contained the same two rows. A packet-level regression also checked the case where capture missed the new question itself. The reply on the new connection left the old request to time out. [DNS packet regressions](internal/dns/tcp_packet_test.go)

The original, reordered/duplicated and opening-SYN-omitted variants of the saved Debian capture each retained all 26 endpoint-confirmed replies exactly once with zero false timeouts. All six segmented replies and their six same-connection follow-ups succeeded in every variant. The capture uses ten different client ports. The timing comparison above comes from the controlled same-port reconnect.

At the TCP direction limit, packet-level tests also checked a query carried on the opening SYN and an ordinary query followed by a duplicate SYN-ACK. Both received the expected successful replies. When stream slots reopened, duplicate handshakes preserved pending questions and the sequence position of a partially observed connection. When capture starts later in a stream, earlier traffic can advance both sequence numbers and leave the opening handshake ambiguous. [TCP admission tests](internal/dns/tcp_limits_test.go)

In five interleaved local runs per revision, the median persistent-connection benchmark took 275.6 ns per query/reply pair on the parent and 288.1 ns on the fix, a difference of 12.5 ns. Both used 48 bytes and two allocations per pair. The benchmark used in-memory packets and `GOMAXPROCS=1`. [TCP correlation benchmark](internal/dns/tcp_bench_test.go)

#### Successive queries when all TCP direction slots are active

On `a432432829`, completing the first packet-aligned query released the connection's last reference. During the second query on that same connection, the reader no longer recognized its original opening handshake.

On `a4e96c2eab`, the packet test filled all 1,024 direction slots. Two successive queries on one additional connection both returned OK exactly once, with latencies of 5 µs and 7 µs measured from their respective requests. The reader recognized a duplicate opening SYN-ACK during the second exchange. The snapshot after the timeout deadline contained both successful rows and no false timeout. [Direction-limit regression](internal/dns/tcp_limits_test.go)

The reader remembers up to 512 recently answered connections for five seconds after their last matched reply. In a separate capacity test, a new completed exchange displaced the oldest retained entry while that connection had another query pending. The pending query still received its reply. All retained entries expired after the last five-second window. Each unchanged Debian capture again returned 26/26 successful replies with no missing, duplicate or timed-out rows. The direction-limit results come from the packet tests.

A separate control completed one query, then observed a reconnect on the same addresses and ports from its first query. A later SYN-ACK confirmed the new handshake. The new query received one OK at 10 µs when the connection stayed open and one timeout when it reset before the reply. Both outcomes held with all direction slots occupied and with a slot available for the new query.

Across ten alternating pairs of local benchmark runs, the median within-pair change was +2.75 ns per persistent TCP exchange. Both revisions allocated 48 bytes in two allocations per exchange. For UDP the paired changes were +0.95 ns with a lowercase name and −0.05 ns with a mixed-case name. Allocation counts were unchanged in both UDP cases. [TCP benchmark](internal/dns/tcp_bench_test.go) · [UDP benchmark](internal/dns/packet_test.go)

#### Reset ownership after a same-port DNS reconnect

On `6321fc0aee` (#25234), the reset handler treats a reset matching the addresses and ports as belonging to the current connection and clears that association. If an old reset is processed while the retry is outstanding, the code and component results predict two timeout rows. The old query expires once as expected. The new query also expires, losing its successful reply and latency. [TCP reader](internal/dns/tcp.go) · [DNS tracker](internal/dns/tracker.go)

In the same-port reconnect control, both requests used the same DNS ID and question. The old request arrived at 0.1 s, the retry at 1.1 s and the reply at 1.2 s. The packet-level control passed with the opening SYN captured or missed. Separate tests of the transaction tracker measured the effect of losing the retry's connection identity.

| Connection identity supplied with the reply | Old query | New query |
| --- | --- | --- |
| Retry’s identity | 1 timeout at 5.1 s | 1 OK at 1.2 s, 100 ms from the retry |
| Different or unavailable identity | 1 timeout at 5.1 s | 1 timeout at 6.1 s, 0 OK |

Repeated snapshots after both deadlines showed exactly two rows in each case. A separate current-connection reset control verified that clearing the lookup leaves the pending question on its original deadline, both with TCP reassembly and with packet-aligned DNS decoding. Each saved Debian capture contained 26 endpoint-confirmed responses on ten distinct connections, with zero resets or tuple reopens. The pre-fix result for a delayed reset was inferred from these component checks and the source. [Reconnect and partial-reply controls](internal/dns/tcp_packet_test.go)

On the corrected reader (`a432432829`), a packet-level regression used two connections with identical addresses and ports, DNS ID and question. It delivered the reset while the retry was outstanding. Full TCP reassembly and packet-aligned decoding at the direction limit returned the same rows.

| Origin of reset | Old query | Retry |
| --- | --- | --- |
| Previous connection | 1 timeout at 5.1 s | 1 OK at 1.2 s, 100 ms from the retry |
| Current connection | 1 timeout at 5.1 s | 1 timeout at 6.1 s |

The retry also succeeded when the two server sequence numbers matched and the acknowledgment identified the old reset. Snapshots at both deadlines and one second later showed no duplicates. Separate controls verified opening refusal, a half-close across sequence wrap and a valid current reset after a packet-aligned query acquired a reassembly slot on a retransmission. Both saved Debian captures also replayed unchanged on the fixed reader, with 26/26 successful rows each. The reconnect and delayed reset were exercised in the in-memory packet regression. A passive reader can distinguish connection generations only when their captured sequence or acknowledgment information differs. [Reset ownership regressions](internal/dns/tcp_reset_test.go)

The persistent-connection benchmark used prebuilt binaries, `GOMAXPROCS=1` and 12 paired samples with alternating run order. The median time per query/reply was 268.7 ns on `6321fc0aee` and 274.6 ns on the fix. The median within-pair increase was 4.25 ns (1.59%). Both readers allocated 48 bytes in two allocations per exchange. [DNS correlation benchmark](internal/dns/tcp_bench_test.go)

#### Large DNS replies with a nearly full out-of-order queue

On `5ab0c7a820` in #25234, the reader returned all six large replies and their six same-connection follow-ups exactly once at measured depths of 63 and 64 queued ranges. The Debian endpoint records supplied the expected outcomes. All 26 captured response payloads matched the SHA-256 digests recorded by the client.

| Offline comparison | Peak queued ranges in one direction | Successful rows | Missing rows | False timeouts |
| --- | ---: | ---: | ---: | ---: |
| Original capture | 0 | 26/26 | 0 | 0 |
| Disjoint ranges, full queue | 64 | 26/26 | 0 | 0 |
| Partially overlapping ranges, one slot free | 63 | 26/26 | 0 | 0 |
| Partially overlapping ranges, full queue | 64 | 26/26 | 0 | 0 |

For each of the six 3,437-byte replies, the offline comparison placed disjoint pieces of the captured payload in the production queue, then passed the last out-of-order piece and the missing in-sequence data through the TCP reader. In the overlap cases, two adjacent pieces shared eight bytes. Every queued piece contributed new bytes. The other exchanges used their original packets. We sampled through the five-second timeout deadline and checked each row's question, client port, response code and timeout status. There were no duplicate rows or pending questions at the end of any run.

Both saved Debian captures also ran unchanged against this reader. Each returned 26/26 successful replies with a peak queue depth of zero. In the controlled depth-64 test, the next in-sequence bytes drained the queue.

#### Another out-of-order range arrives at capacity

On the same revision (`5ab0c7a820`), a unit check offered the TCP reader an out-of-order range with a new start position. With 63 occupied slots, the reader retained it in the last slot. With all 64 occupied, the reader discarded it and kept every existing entry. [TCP reader](internal/dns/tcp.go) · [Overlap review thread](https://github.com/netdata/netdata/pull/25234#discussion_r4805234950)

A separate offline replay measured what happens when the collector lacks bytes from a large reply. Both saved Debian captures gave the same counts below. The client had verified all 26 responses in each capture, including each small reply on the same connection as its preceding large reply.

| Bytes available to the reader | Large replies | Same-connection follow-ups | Other replies | Missing rows after deadline |
| --- | ---: | ---: | ---: | ---: |
| Original capture | 6 OK | 6 OK | 14 OK | 0 |
| Gap persisted through both deadlines | 6 timed out | 6 timed out | 14 OK | 0 |
| Gap filled after the follow-up reply arrived, before either deadline | 6 OK | 6 OK | 14 OK | 0 |

With the gap still open, the reader could not decode either reply. Each question first appeared as a timeout row exactly five seconds after its own request. All 12 were false timeouts against the client records. Filling the gap in time let the reader decode both replies exactly once. No run produced duplicate rows or left questions pending. Queue occupancy was controlled in the unit check. The replay used the saved traffic to measure the effect of missing or recovered bytes. [DNS tracker](internal/dns/tracker.go)

#### Overlapping ranges share a slot at capacity

The corrected reader (`6321fc0aee`) merged new bytes into an overlapping range with all 64 slots occupied. The queue held 64 ranges before and after admission. In a separate regression, an input that bridged two ranges reduced them to one and fit exactly within the shared 2 MiB limit. That budget includes spare capacity reserved to grow queued ranges. A disjoint range still required a free slot.

Both saved Debian captures gave the same results. The full-queue replay presented each large reply's decoded bytes to the production queue and replayed the original follow-up on the same connection. The reconstructed reply matched the client’s SHA-256 digest in all 12 full-queue cases across the two captures.

| Replay per capture | Peak queued ranges | Large replies | Same-connection follow-ups | Other replies | Missing, duplicate or timed-out rows |
| --- | ---: | ---: | ---: | ---: | ---: |
| Original capture | 0 | 6 OK | 6 OK | 14 OK | 0 |
| Overlap at full capacity | 64 | 6 OK | 6 OK | 14 OK | 0 |

All 26 rows in each full-queue replay matched that capture’s original rows, including timestamps and latency. Each queue drained and the reader had zero pending requests after the five-second deadlines.

## Earlier kernel checks that changed the implementation

These tests used disposable guests during the port. The linked coverage guide gives the commands and names the kernels tested, including older kernels where startup reports an unsupported hook.

- **FD and dcstat probe selection.** The shipped fd base object missed all four failed open calls in an amd64 Linux 7.3.4 control. On arm64 Linux 7.0.14 it reported four opens and zero errors when two calls returned `ENOENT`. The shipped buffer object counted the errors in the amd64 control. For dcstat, 1,024 guaranteed negative `d_lookup` returns on Debian yielded zero host misses with PID monitoring disabled in the released base object and 1,024 with the buffer object. These controls distinguish a probe returning the wrong value from a PID record lost in transit. [FD workload](https://github.com/netdata/netdata/pull/25109) · [dcstat workload](https://github.com/netdata/netdata/pull/25104)
- **Concurrent mount failures.** In a four-vCPU Debian 6.12 amd64 guest, 64 mounts blocked while one more mount failed. All 65 ultimately returned `ENOENT`. The kretprobe counted 65 entries and 10 errors. The fexit probe counted all 65 entries and all 65 errors. This is the workload behind the choice of fexit for mount error accounting. [Mount workload](tests/kernelcoverage/README.md#check-mount-and-sync-syscall-accounting)
- **Socket completion and retransmits.** On a two-vCPU Debian 6.12 guest, two blocked TCP reads yielded 256/256 bytes in the original dev PID path. With 32 blocked reads it reported only 1,280/4,096 bytes. The socket completion tracepoint observed all 32. The corrected collector passed exact 32-way read and splice checks on amd64 and arm64. Kernel TLS, zero-copy reads and error results have dedicated controls. In a separate induced-loss test with a descriptor held by another process, `TCP_INFO` and the host counter each recorded a retransmit. A shared descriptor does not identify a unique process owner. The [outbound observer](#outbound-tcp-retransmissions) retains the original connecting cgroup instead. [Socket workload](tests/kernelcoverage/README.md#check-per-process-socket-accounting) · [Concurrent receive fix](https://github.com/netdata/netdata/pull/25176)
- **DNS queue pressure.** The shipped parser reported a timeout after 712 µs in a 513-query burst with a five-second timeout. The native bounded tracker test reported 512 genuine expirations in its 513-query case. The segmented-response workload above tests a different source of false timeouts. [DNS collector tests](https://github.com/netdata/netdata/pull/25178)
- **Process lifecycle.** In Debian 6.12 amd64 and arm64 guests, two exiting tasks with delayed group-leader cleanup triggered one `release_task` entry and two `sched_process_free` events. A separate io_uring worker generated a `sched_wakeup_new` event and no `sched_process_fork` event. These observations informed the native task-creation and release hooks. [Process workload](tests/kernelcoverage/README.md#process-lifecycle)
- **Swap, System V shared memory and VFS.** With reclaim driven by another cgroup, all 3,072 refaulted swap reads kept their original memory charge after worker migration on amd64 and arm64. System V calls from a process that migrated into a new cgroup followed the issuer. Three bursts integrated within 1% of the expected per-issuer counts in installed charts. For VFS, the Debian 6.12 worker verified returned byte counts, short I/O, EOF, failures and cgroup migration during a blocked read. A scoped VFS run on tmpfs measured 2,308 ns per `pwrite` with VFS and process scopes enabled and 1,883 ns before attachment. Debian 7.4-rc4 inlined the VFS wrappers and only partial `msync` reached the range hook. The native job checks coverage before publishing the fsync dimension. [Swap workload](tests/kernelcoverage/README.md#swap-requests-and-workload-ownership) · [SHM workload](tests/kernelcoverage/README.md#system-v-shared-memory-calls) · [VFS workload](tests/kernelcoverage/README.md#completed-vfs-operations)
- **Disk and filesystem latency.** In a 64 KiB direct read through request-based multipath, the disk collector closed the sample when all bytes were accounted for, before the final completion event. The corrected measurement was 75.236927 ms against 75.237 ms traced at final completion. A post-fix run of 81,920 synthetic 4 KiB SCSI reads recorded 684 ns at issue, 773 ns at completion and zero calls to the stacked-request probe. Wall-time medians were 11.64 and 11.82 µs with probes off and 13.19 µs with probes on. An earlier run measured 11.14 and 13.00 µs off and 13.91 µs on. The drifting guest baselines limit conclusions about end-to-end overhead on physical storage. For filesystem latency, the native task-storage pairing captured 40/40 of each ext4 method and 32/32 sleeping calls per target with CPU migration in Debian 6.12 on both architectures. Seven samples of 50,000 warm 4 KiB ext4 reads had median wall time of 1.14 µs before tracing, 1.64 µs enabled and 1.20 µs after shutdown. A tested Ubuntu 6.17 ZFS module lacked BTF and produced no histogram. [Disk workload](tests/kernelcoverage/README.md#disk-request-latency) · [Filesystem workload](tests/kernelcoverage/README.md#filesystem-method-latency)
- **MD flush and interrupt cost.** With kernel BPF accounting enabled, two KVM trials measured 299–398 ns of MD probe execution per ordinary read. The driver map has a 4,096-array limit. On amd64 shared IRQ 21, the dev timing was 33.769 ms and independent ftrace measured 33.773 ms across 796 primary actions. On emulated arm64 NET_RX the corresponding totals were 73.274 and 59.611 ms across 1,024 entries. High-IOPS physical arrays and physical arm64 interrupts under concurrent PMU and device activity remain open checks. [MD workload](tests/kernelcoverage/README.md#check-md-array-flush-requests) · [IRQ workload](tests/kernelcoverage/README.md#interrupt-handler-timing)
- **OOM publication gaps.** The original two-zero workaround retained all eight marks across the short RAM and long DBENGINE gaps. With a single activation zero, the pre-fix Agent stored eight host marks and four app marks. After the Agent reset fix, a Debian DBENGINE replay stored four marks per burst on both charts, matching all eight kernel victim marks. The app chart was silent for 136 seconds and emitted `0, 4, 4` on both activations. [OOM collector fix](https://github.com/netdata/netdata/pull/25211) · [Agent reset issue](https://github.com/netdata/netdata/issues/25215) · [Agent reset fix](https://github.com/netdata/netdata/pull/25235)
