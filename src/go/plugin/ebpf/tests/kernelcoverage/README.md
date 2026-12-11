# Test development eBPF readers on Linux

The native probe tests require kernel BTF at `/sys/kernel/btf/vmlinux`.
Linux `proc.plugin` provides the host protocol table independently of these probes.
The file workload exercises cachestat, dcstat and fd with PID collection off and on. A worker
writes and reads 128 files on ext4, looks up missing names, and issues invalid
closes. Each reader must observe the expected activity on the host. A PID-enabled
reader must also attribute it to the worker.

## Verified guests

The host socket checks in this table exercised the earlier BPF probes. The
[host protocol replay](../../validation-findings.md#host-tcp-and-udp-protocol-counters)
covers the current procfs implementation.

| Kernel | Architecture | Result |
| --- | --- | --- |
| Debian 6.1.0-57 | amd64 | All six file workloads passed. |
| Debian 6.12.111 | amd64 | Disk request latency passed on SCSI retries, NVMe batches and writes followed by cache flushes. MD flush counts passed on concurrent RAID1 arrays, a partition, plain RAID5 and journaled RAID5. Hardware and software IRQ timing, including a shared device IRQ and the local timer, passed. Mount and sync syscall accounting, host UDP, per-process socket activity, concurrent reads and splice, receive result handling, kernel TLS, retransmission and TCP zero-copy receive passed. |
| Debian 6.12.117+deb13-cloud | arm64 | Disk request latency passed on two virtio disks. MD flush counts for separate arrays and a partition passed. Hardware and software IRQ timing passed. Mount and sync syscall accounting, the six file workloads, host UDP, per-process socket activity, concurrent reads and splice, receive result handling and TCP zero-copy receive passed. |
| Fedora 6.3.12-200.fc38 | amd64 | Disk startup identified the missing flush-sequence flag in BTF. Socket PID startup identified the legacy `kernel_sendpage` path. Host socket collection passed. |
| Fedora 5.6.6-300.fc32 | amd64 | Mount and sync syscall accounting passed. The six file workloads passed using process maps on this ringless kernel. Host socket collection passed. Socket PID startup identified the missing completion tracepoints. |
| Ubuntu 5.4.0-216 | arm64 | Disk startup identified the missing kernel disk sequence number. MD flush counts passed using the built-in MD driver. Mount reported the fexit requirement. All six synchronization syscalls were counted. Host socket collection passed. Socket PID startup identified the missing completion tracepoints. |
| Ubuntu 4.15.0-20 | amd64 | All three readers reported the missing kernel BTF. |
| Ubuntu 4.15.0-213 | arm64 | All three readers reported the missing kernel BTF. |

## Repeat the check

Use a quiet BTF-enabled amd64 or arm64 development VM with ext4 scratch space and privileges
to attach kernel probes. From `src/go`, set `build` to the absolute path of a
completed development plugin build for that architecture.

```sh
libdir=lib
[ "$(go env GOARCH)" = amd64 ] && libdir=lib64
libbpf="$build/libbpf/usr/$libdir/libbpf.a"
export CGO_ENABLED=1
export CGO_CFLAGS="'-I$build/ebpf-dev-probes' '-I$build/libbpf/usr/include' '-I$build/libbpf/include'"
CGO_LDFLAGS="'$libbpf' -lelf -lz" go test -a -c -tags netdata_ebpf_libbpf \
    -o "$build/coverage.test" ./plugin/ebpf/tests/kernelcoverage
```

On the guest, set `TMPDIR` to the ext4 mount and run the test binary.

```sh
sudo env TMPDIR=/mnt/ext4 NETDATA_EBPF_TEST_KERNEL_COVERAGE=1 \
    ./coverage.test -test.v -test.run '^TestKernelCoverage$'
```

The six subtests report host deltas and, in PID mode, counts for the workload's
TGID. Each worker counter must reach its minimum and fit within the host delta.
Each freshly written file needs at least one cache insertion and one dirty page
or folio. The access and dirty-buffer probes count kernel calls whose frequency
depends on the filesystem and kernel, so the check requires activity from each.
For fd, both opens and closes must include at least 256 successes and 128 errors.
The reader samples call and error totals separately. The test takes two matching
host snapshots at each boundary before subtracting the errors from the totals.
Ring tests stop reading once they have observed enough events. The dcstat PID
ring exports failed reservations in `ebpf.dcstat_pid_ring_drops`. To verify its
cumulative count after drain, use the [independent ring loss check](../../dcstat-ring-loss.md).

## Process lifecycle

Compile the workload for the guest architecture from `src/go`. Run it with
the coverage binary on a quiet, disposable BTF-enabled amd64 or arm64 guest.
The test compares exact host-wide counters before and after each operation.

```sh
cc -O2 -pthread plugin/ebpf/tests/kernelcoverage/testdata/process/workload.c -o process-workload
sudo env NETDATA_EBPF_TEST_PROCESS=1 NETDATA_EBPF_TEST_PROCESS_WORKER="$PWD/process-workload" \
    ./coverage.test -test.v -test.run '^TestProcessLifecycle$'
```

The worker forks, replaces a child with exec, leaves it as a zombie until a
later sample, and starts and joins a thread. Both modes also exercise failed
fork-family calls and a denial before syscall-handler entry.

The scoped tests use a writable unified cgroup hierarchy and create a nested PID
namespace. Run them in a disposable guest. Build the `internal/process` test
binary with the same generated headers and pinned libbpf flags as `coverage.test`.

```sh
cc -O2 -pthread plugin/ebpf/internal/process/testdata/scoped-workload.c -o scoped-process-workload
CGO_LDFLAGS="'$libbpf' -lelf -lz" go test -c -tags netdata_ebpf_libbpf \
    -o scoped-process.test ./plugin/ebpf/internal/process
sudo env NETDATA_EBPF_TEST_SCOPED_PROCESS_WORKER="$PWD/scoped-process-workload" \
    ./scoped-process.test -test.v -test.run '^TestScopedNative'
```

The tests cover direct creation in a cgroup, migration, delayed release after
cgroup removal, app identity in a nested proc mount, PID reuse and ring overflow.

## System V shared-memory calls

Use a quiet, privileged disposable amd64 or arm64 guest with kernel BTF,
IPC namespaces and a writable unified cgroup hierarchy. Compile the native
workload for the guest architecture from `src/go`.

```sh
cc -O2 -Wall -Wextra -Werror plugin/ebpf/tests/kernelcoverage/testdata/shm/workload.c -o shm-workload
sudo env NETDATA_EBPF_TEST_SHM=1 NETDATA_EBPF_TEST_SHM_WORKER="$PWD/shm-workload" \
    ./coverage.test -test.v -test.run '^TestSHM$'
```

Two workers issue `shmget`, `shmat`, `shmdt` and `shmctl` on the same segment in
a private IPC namespace. The second worker verifies the shared contents and
issues calls after moving to another cgroup. The test also issues rejected
calls with distinct counts per operation. It checks exact host deltas in
both modes and checks each scoped event against the issuer's proc witness
and its cgroup at entry.

To check compatibility ABIs, build the additional worker from `src/go` using
either the x32 toolchain or an ARM EABI cross toolchain.

```sh
fixture=plugin/ebpf/tests/kernelcoverage/testdata/shm/compat.S
# x32, on an amd64 kernel with x32 enabled
cc -mx32 -nostdlib -static "$fixture" -o shm-compat
# AArch32, on an arm64 kernel and CPU with 32-bit EL0 support
arm-linux-gnueabi-gcc -march=armv7-a -nostdlib -static "$fixture" -o shm-compat
```

On a Debian amd64 guest with x32 compiled in and disabled by default, boot
with `syscall.x32=y`. Run the test with both workers. Both compatibility
calls must return `EINVAL` while leaving the SHM counters and event stream idle.

```sh
sudo env NETDATA_EBPF_TEST_SHM=1 NETDATA_EBPF_TEST_SHM_WORKER="$PWD/shm-workload" \
    NETDATA_EBPF_TEST_SHM_COMPAT_WORKER="$PWD/shm-compat" ./coverage.test -test.v -test.run '^TestSHM$'
```

## OOM victims

Boot a disposable VM with `netdata_oom_fixture=1` on its kernel command line
and a writable unified cgroup v2 memory controller. The workload triggers OOM
inside a dedicated, swap-disabled 32 MiB cgroup. Run as root inside the guest.

```sh
cc -O2 -Wall -Wextra -Werror plugin/ebpf/tests/kernelcoverage/testdata/oomkill/workload.c -o oom-workload
sudo env NETDATA_EBPF_TEST_OOMKILL=1 NETDATA_EBPF_TEST_OOMKILL_WORKER="$PWD/oom-workload" \
    ./coverage.test -test.v -test.run '^TestOOMKill$'
```

The test puts victims and allocators in separate cgroups. It reaps two
victims before reading the scoped events, then checks the victim identities,
their event-time cgroups and the host count. On a kernel with the PID-only
tracepoint, use `NETDATA_EBPF_TEST_OOMKILL=pid-only` to check the host counts
and the scoped startup diagnostic.

Debian 6.12 amd64 and arm64 each reported both marks and retained each victim's
identity and cgroup after reaping. Fedora 6.3 amd64 reported both host marks
and returned the PID-only diagnostic when workload collection was requested.

## Completed VFS operations

Use a quiet, privileged disposable amd64 or arm64 guest with kernel BTF,
fexit support, a writable unified cgroup hierarchy and access to the workload's
kernel stack through procfs. Use a writable temporary filesystem that supports
regular files and FIFOs. Compile the worker for the guest architecture from
`src/go`.

```sh
cc -O2 -Wall -Wextra -Werror plugin/ebpf/tests/kernelcoverage/testdata/vfs/workload.c -o vfs-workload
sudo env NETDATA_EBPF_TEST_VFS=1 NETDATA_EBPF_TEST_VFS_WORKER="$PWD/vfs-workload" \
    ./coverage.test -test.v -test.run '^TestVFS$'
```

The worker checks results from scalar and vectored reads and writes, including
short transfers, EOF and errors. It opens regular files and FIFOs, covers
both ordinary and path-only opens, uses `mknod` with `S_IFREG` to exercise
`vfs_create`, and issues successful and failed calls for each measured
operation. It syncs a whole file with `fsync` and
`fdatasync`, syncs part of a mapped file with `msync(MS_SYNC)`, and tries to
sync a FIFO. The test compares the exact calls, errors and byte totals across
both host modes, the process-image map and the cgroup map. Two proc reads
bracket the workload and supply identity witnesses with counter snapshots.
The test moves a worker blocked inside `vfs_read` to a second cgroup. The
counters stay fixed while the read is pending, then the destination cgroup
gains one read and the three bytes returned.

On a guest where the reader cannot verify full-file sync coverage, such as
Debian 7.4-rc4 amd64, add `NETDATA_EBPF_TEST_VFS_NO_FSYNC=1` to the test command.
The same worker exercises full-file and partial syncs. The test requires an
fsync startup diagnostic from each reader, zero sync calls and errors, and
zero sync completions in each scoped map. It also checks the other five operations and
completion-time cgroup attribution.

The lifetime check keeps a thread doing I/O after its leader exits, replaces a
process image through a nonleader exec, and removes a cgroup after its last I/O.
It checks that live counters survive a deletion attempt and that each terminal
row remains readable until acknowledged. Run it in the same disposable guest.

```sh
cc -O2 -Wall -Wextra -Werror -pthread plugin/ebpf/tests/kernelcoverage/testdata/vfs/lifetime.c -o vfs-lifetime
sudo env NETDATA_EBPF_TEST_VFS_LIFETIME=1 NETDATA_EBPF_TEST_VFS_LIFETIME_WORKER="$PWD/vfs-lifetime" \
    ./coverage.test -test.v -test.run '^TestVFSImageLifetime$'
```

## Swap requests and workload ownership

Use a quiet disposable guest with one idle swap device, a writable unified
cgroup hierarchy, a kernel BTF layout supported for folio ownership, and the
memory controller enabled for its children. The
default workload exercises backing-store I/O and zero pages with zswap disabled.
Compile the helper for the guest architecture from `src/go`.

```sh
cc -O2 -Wall -Wextra -Werror plugin/ebpf/tests/kernelcoverage/testdata/swap/workload.c -o swap-workload
sudo env NETDATA_EBPF_TEST_SWAP=1 NETDATA_EBPF_TEST_SWAP_WORKER="$PWD/swap-workload" \
    ./coverage.test -test.v -test.run '^TestSwap$'
```

For compressed swap, repeat in a guest with zswap enabled and set
`NETDATA_EBPF_TEST_SWAP_ZSWAP=1`. The test allocates memory in one group,
triggers reclaim from a second group and moves the worker to a third before
faulting the pages back in. It compares both native readers with the guest's
`/proc/vmstat` counters and checks each event's caller and charged memory group.
Backing-store and zero-page cases passed on Debian 6.12 amd64 and arm64,
Ubuntu 6.17 amd64 and Debian 7.3 amd64. Debian 6.12 amd64 also passed with zswap.

## Filesystem method latency

On a quiet, disposable BTF-enabled amd64 or arm64 guest, mount a writable
scratch filesystem and select its type. The test starts the native job,
runs four concurrent workers on an isolated temporary file, and checks the
change in each operation's histogram. Repeat with ext4, XFS, Btrfs, NFS
and ZFS on guests that expose traceable BTF for the driver methods. For NFS,
both protocol versions use `NETDATA_EBPF_TEST_FILESYSTEM=nfs`. The workload
forces an attribute refresh and reopens the existing file. Use an NFSv4 fixture
where those reopens reach its file-open method so the test exercises that
histogram too.
On a guest whose loaded filesystem module lacks BTF, add
`NETDATA_EBPF_TEST_FILESYSTEM_NO_MODULE_BTF=1` to check that the workload
succeeds and the unavailable methods produce no histograms.

```sh
sudo env NETDATA_EBPF_TEST_FILESYSTEM=ext4 \
    NETDATA_EBPF_TEST_FILESYSTEM_DIR=/mnt/fixture \
    ./coverage.test -test.v -test.run '^TestFilesystemLatency$'
```

## Disk request latency

On a quiet disposable BTF-enabled amd64 or arm64 guest with disk sequence
numbers, set `NETDATA_EBPF_TEST_DISK=1` and pass two idle whole scratch disks in
`NETDATA_EBPF_TEST_DISK_DEVICES` (colon-separated paths). The test runs direct
64 KiB reads. Each disk, including the optional NVMe disk, must accept an aligned
64 KiB read as one request before any injected short transfer. The test
compares the histogram to block tracepoints and checks idle devices and
re-enrollment. Mount tracefs at `/sys/kernel/tracing`.

To exercise a partial completion and retry, create two scratch SCSI disks with
`scsi_debug add_host=2 dev_size_mb=16 ndelay=75000000 statistics=1`. An
additional QEMU NVMe scratch disk exercises batched completion.

```sh
sudo env NETDATA_EBPF_TEST_DISK=1 \
    NETDATA_EBPF_TEST_DISK_DEVICES=/dev/sda:/dev/sdb \
    NETDATA_EBPF_TEST_DISK_SHORT_TRANSFER=1 \
    NETDATA_EBPF_TEST_DISK_BATCH=/dev/nvme0n1 \
    ./coverage.test -test.v -test.run '^TestDiskLatency$'
```

On an older BTF-enabled guest without disk sequence numbers, run the same test
with `NETDATA_EBPF_TEST_DISK=no-diskseq` to check the startup diagnostic.
Use `NETDATA_EBPF_TEST_DISK=no-flush-flag` when disk sequence numbers are
present and BTF lacks `__RQF_FLUSH_SEQ`.

For the flush-sequence test, configure a memory-backed configfs `null_blk`
device named `null-validation` with a write-back cache (`cache_size=1`),
`fua=0`, timer completions and a 50 ms completion delay. The test writes one
page to that scratch device and compares the histogram with independent traces
of the write and each zero-length flush.

```sh
sudo env NETDATA_EBPF_TEST_DISK_FLUSH=1 ./coverage.test -test.v -test.run '^TestDiskFlushSequence$'
```

To check a request-based device-mapper multipath target, supply its whole
device and sole backing disk in that order. Both queues must accept a single
64 KiB request. The fixture must separate the all-bytes and final completions
by more than 200 µs so their 100 µs timing windows are disjoint. The test checks
both disks' counts, drops and latency against tracefs on each run. It reports
a skip if the two timing windows overlap.

The test-only return probe delays completion of cloned bios in the disposable
guest by up to 1 ms. Build it on the Linux builder from `src/go` and copy the
object alongside `coverage.test`.

```sh
clang -target bpfel -O2 -g -I"$build/libbpf/usr/include" \
    -I"/usr/include/$(gcc -print-multiarch)" \
    -c plugin/ebpf/tests/kernelcoverage/testdata/multipath_delay.bpf.c \
    -o "$build/multipath_delay.bpf.o"
```

With bpffs mounted in the guest, attach the fixture for the duration of the
test. It requires the kernel `bpf_loop` helper and the `end_clone_bio` symbol.

```sh
(
    set -e
    pin=/sys/fs/bpf/netdata-disk-multipath-test
    sudo bpftool prog load ./multipath_delay.bpf.o "$pin" autoattach
    trap 'sudo unlink "$pin"' EXIT
    sudo env NETDATA_EBPF_TEST_DISK_MULTIPATH=/dev/dm-0:/dev/sda \
        ./coverage.test -test.v -test.run '^TestDiskMultipath$'
)
```

## Check DNS capture

On amd64 or arm64, boot a guest with only the loopback interface
and UDP port 53 free. Run `sudo env NETDATA_EBPF_TEST_DNS=1 ./coverage.test -test.v -test.run '^TestDNS'`.
The loopback test checks the live IPv4 and IPv6 rows and the cumulative NXDOMAIN count.
The accounting test pauses reads for 26 seconds to verify an unanswered query still counts
after its live row expires. It then fills the packet socket while receiving every datagram
at a local resolver and compares that count with decoded queries plus kernel-reported drops.

## Check MD array flush requests

Use a quiet disposable guest with kernel BTF and tracefs, and two initialized,
write-back MD arrays. Pass their whole-device paths. Optionally add a partition
of one array to check parent attribution. The test opens the devices read-only,
issues a known number of `fsync()` calls, and compares each array’s counter with
preflush events captured in a private ftrace instance.

```sh
sudo env NETDATA_EBPF_TEST_MDFLUSH=1 \
    NETDATA_EBPF_TEST_MDFLUSH_ARRAYS=/dev/md27:/dev/md_d27 \
    NETDATA_EBPF_TEST_MDFLUSH_PARTITION=/dev/md_d27p1 \
    ./coverage.test -test.v -test.run '^TestMDFlush$'
```

Repeat with a plain and a journaled RAID5 array in the device list. On a
BTF-enabled guest with the MD module unloaded, set
`NETDATA_EBPF_TEST_MDFLUSH=absent-target` to check the driver diagnostic.

## Check mount and sync syscall accounting

Use a quiet, privileged amd64 or arm64 guest with kernel BTF, procfs and mount namespaces.
The mount worker creates a private mount namespace, then mounts and unmounts
tmpfs and checks one rejected call of each kind. The expected mount count also
includes the successful call that makes propagation private. The sync worker
issues all six syscalls on a temporary file or its filesystem, including the
guest-wide `sync()` call. Run this only in a disposable guest that supports all
six syscalls. The reader must record one call per syscall.

```sh
sudo env NETDATA_EBPF_TEST_MOUNT_SYNC=1 \
    ./coverage.test -test.v -test.run '^TestMountSync$'
```

On a BTF-enabled guest without mount fexit, set `NETDATA_EBPF_TEST_MOUNT_SYNC=no-fexit`
for the same command. Mount must report its fexit requirement and both sync workloads must pass.

A separate concurrency check on a four-CPU Debian 6.12 guest held 64 mount calls
in FUSE path lookup, then issued one more failing mount. All 65 calls returned
`ENOENT`. The fexit probe counted the additional error while the first 64 calls
were blocked and all 65 errors after they returned.

To generate a workload against an installed Agent, run `^TestSyscallWorkload$`
with `NETDATA_EBPF_TEST_SYSCALL_WORKLOAD=mount` or `sync`.

## Check the missing-BTF diagnostic

On a disposable Linux amd64 or arm64 guest without exported kernel BTF, run
the same test binary. Each reader must report the missing BTF path before
attempting to attach probes.

```sh
sudo env NETDATA_EBPF_TEST_NO_BTF=1 ./coverage.test -test.v -test.run '^TestNoKernelBTF$'
```

## Check TCP accept queue overflows

Use a quiet, disposable Linux guest with kernel BTF, IPv4 and IPv6 loopback,
and privileges to attach the probes. Keep unrelated inbound traffic idle.
This check binds each listener before tracing starts and reads its socket
cookie only after a burst. It checks IPv4, native IPv6 and IPv4-mapped IPv6,
listener identity after close, interval rotation and cumulative counters.

```sh
sudo env NETDATA_EBPF_TEST_TCP_ACCEPT_OVERFLOWS=1 \
    ./coverage.test -test.v -test.run '^TestTCPAcceptOverflows$'
```

To verify workload labels, run the test in a cgroup v2 leaf with a 63-byte
name and set `NETDATA_EBPF_TEST_TCP_WORKLOAD` to that name. Repeat with a
64-byte leaf and set the variable to an empty string.

For a live comparison, baseline each receiving namespace's
`TcpExt.ListenOverflows` and leave tracing active through listener close.
Bracket the final map sample with stable kernel readings. A socket's drop
counter includes other events and cannot establish an overflow split
between co-bound listeners. See the [attribution checks](../../validation-findings.md#tcp-accept-queue-overflows).

## Check outbound TCP retransmissions

Use a quiet, disposable Linux VM with kernel BTF, loopback IPv4 and IPv6
and privileges to attach the probes. The test filters packets on its own
receiving sockets. It compares retries with the sender's `TCP_INFO` before
and after reconnecting the same descriptor to a new destination. It also
checks reverse traffic, mapped IPv6, retries after a write-side shutdown,
idle polls and cumulative chart inputs.

```sh
sudo env NETDATA_EBPF_TEST_TCP_RETRANSMISSIONS=1 \
    ./coverage.test -test.v -test.run '^TestTCPRetransmissions$'
```

Both this test and `TestTCPOutcomes` can check the connecting cgroup name.
Run the test process in a cgroup v2 leaf of 62 or 63 bytes and set
`NETDATA_EBPF_TEST_TCP_WORKLOAD` to the exact leaf name. Repeat with a
64-byte or longer leaf and set the variable to an empty string to verify
that neither probe reports a truncated name. Leaving the variable unset
skips the name check.

The capacity check holds 32,768 active opens in the handshake. It needs a
high file descriptor limit and enough guest memory for the pending sockets.
Verify that two more attempts produce two untracked opens, including one
that establishes and retransmits. After a slot is freed, a new connection
must report exactly its own segments.

```sh
sudo sh -c 'ulimit -n 65536 && exec env NETDATA_EBPF_TEST_TCP_RETRANSMISSION_CAPACITY=1 \
    ./coverage.test -test.v -test.run "^TestTCPRetransmissionCapacity$"'
```

See [the installed Agent comparison](../../validation-findings.md#outbound-tcp-retransmissions)
for group pressure, timing and cost.

## Check outbound TCP outcomes

Use a quiet Linux amd64 guest with BTF, IPv4 and IPv6 loopback and client
TCP Fast Open enabled. Install `ip`, `nft` and `unshare` for the private namespace
tests. Run with privileges for tracing, TCP repair and creating network namespaces.
The observer sees all network namespaces. Use a local console and keep other
TCP clients idle for exact comparisons.

Allow 8,192 file descriptors in the test process. The capacity test needs
4,098 sockets in addition to the reader's maps, programs and links. Set the
limit inside the privileged shell so that `sudo` cannot reset it.

```sh
sudo sh -c 'ulimit -n 8192 && exec env NETDATA_EBPF_TEST_TCP_OUTCOMES=1 \
    ./coverage.test -test.v -test.run "^TestTCPOutcome"'
```

The test attaches the reader directly. It needs no PID writer or change to
the socket job configuration. It checks native and IPv4-mapped connections,
refusals, a transport error before a SYN and a reset after establishment.
Restoring a socket with `TCP_REPAIR` must leave starts and outcomes unchanged.

The capacity test drops SYNs on its own listener and holds 4,096 connects
open. One additional attempt must increment the unknown counter once. Cancel
and retry on the same descriptor, then close and replace a socket without
draining the others. On kernels with `IP_LOCAL_PORT_RANGE`, the test forces
a local allocation failure on the retry before reading the old socket error.
The simultaneous-open test closes one side in `SYN_RECV`. Both attempts
must count as closed while pending.

The Fast Open test closes a deferred connection without writing data. After
shutdown and retry, an unread reset from the first attempt makes the second
outcome unknown, including when the application reads it during the retry.
A fresh socket and a retry that cleared the reset beforehand must both
count as closed while pending. The first-write control retries after an
unread refusal and sends a byte. Both refusals must count because the
second attempt sent its own SYN.

The inherited-error test uses a private network namespace. It cancels a
connect after ICMP host unreachable and retries against a silent destination
on the same socket. It checks both reading `SO_ERROR` while pending and
waiting for TCP to give up first. On the Debian test kernel the old error
survives in both cases. Each pair must produce one pending close and one
unknown outcome. Assigning the old error to the new destination would
misidentify the failing peer.

The reader tests also verify that parallel refusals to the same endpoint
aggregate into one row, repeated reads preserve counts, pending overflow is
distinct from missing detail, and an invalid destination counts as omitted.
Successful connections must never appear in the table. On kernels with time
namespaces, the test repeats the parallel refusal case with a 3,700-second
boot clock offset. Current keys must remain visible.

For the installed-Agent replay, use the ordinary development build and
[enable TCP outcomes](../../README.md#outbound-tcp-connection-outcomes)
without PID collection. Compare client errors and completed attempts with
the three charts and the sensitive `network-connection-failures` Function.
Repeat at one and ten seconds. Check that `tcp_failure_coverage` reports
`from <= scan_start <= scan_end == through < expires` in Unix microseconds.
Record the time when the clients have finished and the kernel pending map
is empty. Compare each row with the clients on the first successful scan
whose `scan_start` follows that time. A scan that started earlier can show
a count and completion times from different updates. Keep all attempts
inside the retained window and reconcile row counts plus omissions with
classified unsuccessful completions.
See [the Debian results](../../validation-findings.md#outbound-tcp-connection-outcomes).

## Check per-process socket accounting

Run the same test binary in a privileged BTF-enabled amd64 or arm64 guest with
socket completion hooks, both loopback families up and a writable temporary directory for
sendfile. Each sender and receiver runs in a separate process and issues its
socket calls on a non-leader thread. The test checks the issuing TGIDs and
verifies that the parent process has no row.

TCP covers IPv4 and native IPv6, a rejected send, a failed receive, and two
reads with a short second read. It checks successful byte totals separately
from send and receive cleanup call counts. The TCP splice case transfers bytes
through sendfile and pipe-to-socket splice, then receives them through
socket-to-pipe splice. UDP covers unconnected IPv4, native IPv6 and IPv4-mapped
destinations, plus a connected sendfile case. Each UDP transfer must increment
one call for the sender and one for the receiver, with TCP byte fields at zero.
The test enumerates the real PID rows and
verifies that retired rows can be removed.

```sh
sudo env NETDATA_EBPF_TEST_SOCKET_PIDS=1 \
    ./coverage.test -test.v -test.run '^TestSocketPIDs$'
```

### Concurrent TCP transfers and receive results

Use a two-vCPU guest with procfs mounted. The worker starts 32 reads on separate
TCP sockets. The test verifies that all 32 threads are blocked before it sends
128 bytes on each connection. The worker must receive all 4,096 bytes and its
PID row must credit exactly that amount. The same test runs with socket-to-pipe
splice. A second workload checks batched receives, repeated reads with
`MSG_PEEK`, socket error-queue reads and raw sockets using the TCP protocol number.

```sh
sudo env NETDATA_EBPF_TEST_SOCKET_COMPLETION=1 \
    ./coverage.test -test.v -test.run '^TestSocket(ConcurrentReceive|ReceiveResults)$'
```

On a BTF-enabled guest without the socket length tracepoints, run the following
check instead. PID startup must name the missing hook.

```sh
sudo env NETDATA_EBPF_TEST_SOCKET_NO_COMPLETION=1 \
    ./coverage.test -test.v -test.run '^TestSocketNoCompletionHooks$'
```

On a kernel that has the length tracepoints and still provides `kernel_sendpage`, set
`NETDATA_EBPF_TEST_SOCKET_NO_COMPLETION=sendpage` for the same test. In a separate
manual workload on Fedora 6.3, a Kernel Connection Multiplexor (KCM) send delivered
137 bytes over its TCP socket.
The kernel emitted only the outer KCM length event. On Debian 6.12, the same transfer
also emitted the TCP event and the sender's PID row credited exactly 137 bytes.

### Interrupt handler timing

Use a quiet disposable guest with CPUs 0 and 1 online, writable tracefs at
`/sys/kernel/tracing`, and a separate, idle scratch disk. Find the disk's IRQ
handler name in `/proc/interrupts`. For example, the following command checks a
virtio disk whose completion handler is named `virtio0-req.0`.

```sh
sudo env NETDATA_EBPF_TEST_IRQ=1 NETDATA_EBPF_TEST_IRQ_DISK=/dev/vda \
    NETDATA_EBPF_TEST_IRQ_NAME=virtio0-req.0 ./coverage.test -test.v -test.run '^TestIRQTiming$'
```

The test sends loopback UDP packets on both CPUs and issues direct reads on the
scratch disk. It compares the probe totals with entry and exit timestamps from
a private ftrace instance for `NET_RX`, the device IRQ, and the x86 local timer
when available. It also checks that removing a device counter allows subsequent
interrupts to recreate it. Run the same traffic against an installed Agent with
`NETDATA_EBPF_TEST_IRQ_WORKLOAD=1`, the disk setting above and
`-test.run '^TestIRQWorkload$'`.

The arm64 guest exercises ordinary device IRQs. Production validation on arm64
hardware with pseudo-NMIs enabled should also compare timings during simultaneous
PMU and device interrupts and inspect the entry and exit programs' `recursion_misses`.
A missed exit followed by a missed entry for the same IRQ on the same CPU can
make the next measured duration include the gap.

### Kernel TLS and retransmission workloads

The kernel TLS test needs IPv4 loopback, kernel TLS with AES-GCM support, and
a writable temporary directory. If TLS is modular, load `tls` and its
dependencies on the guest first. The test installs matching test keys on its
TCP sockets and checks the plaintext byte totals after sending and reading
through kernel TLS, including sendfile and splice in both directions.

```sh
sudo env NETDATA_EBPF_TEST_SOCKET_TLS=1 \
    ./coverage.test -test.v -test.run '^TestSocketTLS$'
```

The retransmission test needs a disposable guest with network namespaces,
`sch_netem` available, and iproute2's `tc` on the test process's `PATH`. It
drops packets on loopback in a new network namespace and waits for TCP_INFO to
record a retransmission while a second process holds the connected descriptor.
The test disables tail-loss probes in that namespace to exercise the kernel's
retransmission timer directly.
The only PID contribution must be the original send. The test restores packet delivery and verifies the
receiver gets the payload.

```sh
sudo env NETDATA_EBPF_TEST_SOCKET_RETRANSMITS=1 \
    ./coverage.test -test.v -test.run '^TestSocketRetransmits$'
```

### TCP zero-copy receive workload

On a guest with `TCP_ZEROCOPY_RECEIVE` and its copy-buffer support, the test
receives a short loopback payload exclusively through that socket option. It
checks the received bytes, the empty socket queue and the receiver's byte
counter. When copying the option result back to userspace fails, the syscall
must contribute zero bytes even though the payload was already consumed. Run
the optional mapped-page cases on a guest where loopback preserves a page
fragment sent by splicing a pipe into the TCP socket.

```sh
sudo env NETDATA_EBPF_TEST_SOCKET_ZEROCOPY=1 \
    ./coverage.test -test.v -test.run '^TestSocketZeroCopyReceive$'
# Also exercise the mapped-page receive path on a compatible guest.
sudo env NETDATA_EBPF_TEST_SOCKET_ZEROCOPY=1 NETDATA_EBPF_TEST_SOCKET_ZEROCOPY_MMAP=1 \
    ./coverage.test -test.v -test.run '^TestSocketZeroCopyReceive$'
```

To exercise applications using the original 16-byte option structure on a
supported kernel, select the legacy mapped-page success and copyout-failure cases.

```sh
sudo env NETDATA_EBPF_TEST_SOCKET_ZEROCOPY=1 NETDATA_EBPF_TEST_SOCKET_ZEROCOPY_MMAP=1 \
    ./coverage.test -test.v -test.run '^TestSocketZeroCopyReceive$/^mapped-page-legacy'
```
