# Kernel coverage for cachestat, dcstat and fd

The shipped fd collector on Ubuntu 4.15 counts opens at `do_sys_open` and
closes at `sys_close`. The development reader now uses the same close entry on
kernels that predate architecture-specific syscall wrappers. The shipped
loader results below were collected with its pinned `v1.8.0.3` objects.
[Tested shipped loader revision](https://github.com/netdata/netdata/tree/0ed369b70e3090199460454700eea5dc1f5cbb11)

## Measured on amd64

Each run used a disposable guest with a distribution kernel and ext4 scratch
space. Each module ran separately with PID collection off and on. The workload
created 128 fresh 64 KiB files, read each one back, checked its metadata, opened
a different missing name and attempted an invalid close for each file.

| Guest kernel | Development reader results | Shipped Go loader results |
| --- | --- | --- |
| CentOS 7.9, `3.10.0-1160.119.1.el7.x86_64` | All six checks passed. PID readers used TGID maps. fd used `sys_close`. | libbpf rejected the legacy map definitions in all three `3.10.rhf` base objects. The archive had no unsuffixed fallback. |
| Debian `4.9.0-19-amd64` (4.9.320-2) | All six checks passed. PID readers used TGID maps. fd used `sys_close`. | Below the shipped generic 4.11 minimum. |
| Ubuntu `4.15.0-20-generic` (4.15.0-20.21) | All six checks passed. PID readers used TGID maps. fd used `sys_close`. | All three loaded their `4.16` base objects. Cachestat and fd measured host and worker activity. The fd worker recorded 389 opens, 389 closes and 128 of each error. Dcstat had the base-object defects described below. |
| Debian `4.19.0-27-amd64` (4.19.316-1) | All six checks passed. PID readers used TGID maps. | All three loaded `5.4` base objects. Cachestat and fd measured host and worker activity. Dcstat had the same base-object defects. |
| Debian `6.1.0-57-amd64` (6.1.192-3) | All six checks passed. Cachestat used a TGID map. Dcstat and fd used rings. | All three measured host and worker activity with the default embedded CO-RE buffer probes and with explicitly selected `5.16` buffer files. Explicit base selection loaded cachestat `5.16`, dcstat `5.4` and fd `5.11`. The dcstat base showed both defects below. |

On the shipped dcstat `4.16` and `5.4` base objects, host references and slow
lookups increased, but host misses stayed at zero with PID collection disabled.
Enabling PID collection counted host misses and exposed a separate process-row
layout mismatch. The objects store three 32-bit counters starting at byte 36.
The shipped reader expects three 64-bit counters starting at byte 40. On Ubuntu
it reported 1,224,065,679,649 references and zero slow lookups and misses for
the worker. The low and high halves of that reference value were the object's
289 slow lookups and 285 misses.
[Shipped dcstat reader](../../../../../collectors/ebpf.plugin/ebpfgo.plugin/libbpfloader/dcstat_libbpf.c)

## Native and 32-bit close counts

On Ubuntu 4.15 amd64, a 32-bit worker made 256 successful closes and 256
invalid closes. The development fd reader counted each call once in both
the host counters and the worker's TGID map through the shared `sys_close`.
The same workload on Debian 6.1 produced identical counts with separate
native and 32-bit close wrappers and a PID ring.

On Ubuntu `4.15.0-213-generic` arm64 without kernel BTF, all six kernel
coverage checks passed. AArch64 and AArch32 workers each made 64 successful
closes and 64 invalid closes. Each worker's PID row recorded exactly those
counts through the single `sys_close` attachment.

## Shipped file selection

The table gives the filename version selected for each generic kernel range in
the pinned `v1.8.0.3` static archive. These are selector and archive checks.
The guest table above identifies the files exercised with a workload. File
stems are `pnetdata_ebpf_cachestat`, `pnetdata_ebpf_dc` and `rnetdata_ebpf_fd`.
For example, Debian 6.1 can load `rnetdata_ebpf_fd_buffer.5.16.o` or
`rnetdata_ebpf_fd.5.11.o`.
[Shipped selector](../../../../../collectors/ebpf.plugin/ebpfgo.plugin/loader.go) ·
[Pinned archive](../../../../../../packaging/cmake/Modules/NetdataEBPFLegacy.cmake)

| Generic kernel | Buffer file, all three | Base files (cachestat / dcstat / fd) |
| --- | --- | --- |
| 4.11–4.14 | Base only | 4.14 / 4.14 / 4.14 |
| 4.15–4.16 | Base only | 4.16 / 4.16 / 4.16 |
| 4.17–5.9 | Base only | 5.4 / 5.4 / 5.4 |
| 5.10 | 5.10 | 5.4 / 5.4 / 5.4 |
| 5.11–5.14 | 5.11 | 5.4 / 5.4 / 5.11 |
| 5.15 | 5.15 | 5.15 / 5.4 / 5.11 |
| 5.16–6.7 | 5.16 | 5.16 / 5.4 / 5.11 |
| 6.8–6.11 | 6.8 | 5.16 / 5.4 / 5.11 |
| 6.12–6.x | 6.12 (6.16.2 uses 6.16.2) | 6.12 / 6.12 / 6.12 |
| 7.0+ | 7.0 | 7.0 / 7.0 / 7.0 |

A shipped build with embedded CO-RE probes and kernel BTF normally tries those
probes first. For fd, an explicit `--legacy` request or a build without FD CO-RE
support selects the base file directly.

Recognized Red Hat-family kernels use separate selectors. The inspected base
families were `3.10.rhf` on Enterprise Linux 7, `4.18.rhf` on Enterprise
Linux 8, and `5.4.rhf` on Oracle UEK6. Enterprise Linux 9 on 5.14 and
Enterprise Linux 10 on 6.12 selected both buffer and base files from their
respective `5.14.rhf` and `6.12.rhf` families. The only enterprise kernel
tested live in this comparison was CentOS 7.9.

## Repeat the check

Use a quiet amd64 or arm64 development VM with ext4 scratch space and privileges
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

For one binary to copy into older guests, link it statically. The amd64 guest
runs used `libelf.a` from Debian 12's `libelf-dev` 0.188-2.1 and static zlib.
Debian 13's `libelf-dev` 0.192-4 archive has unresolved `eu_search_tree_init`
and `eu_search_tree_fini` symbols even with its static pkg-config flags. Set
`libelf` to the absolute path of the Debian 12 archive for the target architecture
and run this command in the same shell.

```sh
CGO_LDFLAGS="'$libbpf' '$libelf' -lz" go test -a -c -tags netdata_ebpf_libbpf \
    -ldflags '-linkmode=external -extldflags=-static' \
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
Ring tests stop reading once they have observed enough events. Use the separate
[ring loss check](../../dcstat-ring-loss.md) to measure delivery loss.

To repeat the Ubuntu **host-chart** check in a standalone guest, run the shipped
`ebpf-go.plugin --fd --return` in the foreground with probe privileges. Keep
stdin open and wait for its first chart update. Run the workload below in a
second shell and compare the next updates of `filesystem.file_descriptor` and
`filesystem.file_error`. Enter `QUIT` on the plugin's stdin when finished.
The worker counts in the Ubuntu row came from the shipped loader's per-PID
snapshot with apps collection enabled and the workload's TGID selected.
The same workload can drive a running cachestat or dcstat collector.

```sh
env TMPDIR=/mnt/ext4 NETDATA_EBPF_TEST_FILE_WORKER=1 \
    ./coverage.test -test.v -test.run '^TestFileWorkload$'
```
