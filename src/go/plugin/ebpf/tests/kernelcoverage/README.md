# Test development eBPF readers on Linux

The development plugin requires kernel BTF at `/sys/kernel/btf/vmlinux`.
The file workload exercises cachestat, dcstat and fd with PID collection off and on. A worker
writes and reads 128 files on ext4, looks up missing names, and issues invalid
closes. Each reader must observe the expected activity on the host. A PID-enabled
reader must also attribute it to the worker.

## Verified guests

| Kernel | Architecture | Result |
| --- | --- | --- |
| Debian 6.1.0-57 | amd64 | All six host and PID cases passed. |
| Debian 6.12.111 | amd64 | All three UDP address cases passed. |
| Debian 6.12.117+deb13-cloud | arm64 | All six file workloads and three UDP address cases passed. |
| Fedora 5.6.6-300.fc32 | amd64 | All six file workloads and three UDP address cases passed. The file readers used process maps on this ringless kernel. |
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
Ring tests stop reading once they have observed enough events. Use the separate
[ring loss check](../../dcstat-ring-loss.md) to measure delivery loss.

## Check the missing-BTF diagnostic

On a disposable Linux amd64 or arm64 guest without exported kernel BTF, run
the same test binary. Each reader must report the missing BTF path before
attempting to attach probes.

```sh
sudo env NETDATA_EBPF_TEST_NO_BTF=1 ./coverage.test -test.v -test.run '^TestNoKernelBTF$'
```

## Check UDP socket accounting

Use a disposable amd64 or arm64 guest with kernel BTF and both loopback families
enabled. The test compares exact host counts, so the guest must be free of other
UDP traffic. A single datagram sent over IPv4, native IPv6 or an IPv4-mapped
IPv6 destination must increment both the sent and received counters once.
The IPv4 sendfile case checks the kernel’s direct UDP sendpage path on Fedora
5.6 and its splice-to-socket path on Debian 6.12.

```sh
sudo env NETDATA_EBPF_TEST_SOCKET_UDP=1 ./coverage.test -test.v -test.run '^TestSocketUDP$'
```
