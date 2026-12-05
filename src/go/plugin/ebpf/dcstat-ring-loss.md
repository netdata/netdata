# Measure dcstat PID ring loss

With `collect_pids: true` and an active dcstat ring, `ebpf-dev.plugin` reports
failed reservations on the `ebpf.dcstat_pid_ring_drops` chart. Its `dropped`
dimension shows events/s across all processes. The underlying cumulative counter
sums failures on every possible CPU since this attachment. A fresh chart sample
requires the collector to run.

Use the following independent check on a quiet amd64 or arm64 development VM.
It derives the cumulative loss from attempted lookups and accepted ring records.
Compare the change in `lost` across two drained boundaries with the change in
the raw collected `dropped` counter from the same attachment. Use the Agent's
`/api/v1/allmetrics?format=prometheus&source=as-collected&timestamps=yes`
export and read `netdata_ebpf_dcstat_pid_ring_drops_total` with `dimension="dropped"`
when using the default Prometheus prefix.

A poll that reports no stable sample gives no loss estimate. Keep the last
successful baseline and retry on the same maps. See the
[continuous-load experiment](validation-findings.md#detecting-dcstat-loss-during-continuous-load)
for measurements during collector throttling and recovery.

1. Run `sudo bpftool prog show` and `sudo bpftool map show`. Find the
   `dcstat_global` per-CPU array and `dc_events` ring buffer in the map IDs
   of the same probe owned by the `ebpf-dev.plugin` process. Set `global_id` and
   `ring_id` in your shell to those numeric IDs. A job using the PID map backend
   has no ring to check.
2. Before starting the workload, run the snippet below and record `lost`.
   Wait for a raw Agent sample with a collection timestamp after that reading,
   record `dropped`, then run the snippet again. Use this pair of counter values
   only if both drained readings report the same `lost`. If loss advances or a
   reading is unstable, repeat this step. The snippet requires Python 3 and the
   libbpf shared library (`libbpf.so.1`).
3. Run the workload, let the ring drain and repeat step 2 with the same map IDs.
   Compare the increase in `lost` with the increase in `dropped` between the
   two boundaries. If the job restarts, start over with the new maps.

```sh
sudo python3 - "$global_id" "$ring_id" <<'PY'
import ctypes as C
import mmap
import os
import struct
import sys
import time

bpf = C.CDLL("libbpf.so.1", use_errno=True)
u32 = C.c_uint32

def checked(result):
    if result < 0:
        err = C.get_errno()
        raise OSError(err, os.strerror(err))
    return result

def open_map(map_id, expected):
    fd = checked(bpf.bpf_map_get_fd_by_id(u32(int(map_id))))
    # First five fields of bpf_map_info: type, id, key size, value size, capacity.
    info = (u32 * 5)()
    size = u32(C.sizeof(info))
    checked(bpf.bpf_obj_get_info_by_fd(fd, C.byref(info), C.byref(size)))
    if (info[0], info[2], info[3]) != expected:
        sys.exit(f"Unexpected map type or layout for map {map_id}")
    return fd

global_fd = open_map(sys.argv[1], (6, 4, 8))  # BPF_MAP_TYPE_PERCPU_ARRAY
ring_fd = open_map(sys.argv[2], (27, 0, 0))   # BPF_MAP_TYPE_RINGBUF
values = (C.c_uint64 * checked(bpf.libbpf_num_possible_cpus()))()
page = mmap.PAGESIZE
consumer = mmap.mmap(ring_fd, page, prot=mmap.PROT_READ)
producer = mmap.mmap(ring_fd, page, prot=mmap.PROT_READ, offset=page)

def position(view):
    return struct.unpack_from("=Q", view)[0]

def snapshot():
    start = position(producer)
    attempted = 0
    for key in (0, 1):  # reference, slow
        checked(bpf.bpf_map_lookup_elem(global_fd, C.byref(u32(key)), values))
        attempted += sum(values)
    if start == position(consumer) == position(producer):
        return attempted, start

previous = None
for _ in range(20):
    current = snapshot()
    if current is not None and current == previous:
        attempted, cursor = current
        accepted, remainder = divmod(cursor, 24)
        if not remainder and attempted >= accepted:
            print(f"attempted={attempted} accepted={accepted} lost={attempted - accepted}")
            break
    previous = current
    time.sleep(0.01)
else:
    sys.exit("No stable, drained sample. Retry after the workload settles.")
PY
```

Each reference or slow lookup attempts one reservation. A slow miss is already
included in the slow count. The producer position advances by 24 bytes for each
accepted record (16 bytes of payload and an 8-byte kernel header). The consumer
position catches up as the job drains records. The snippet reads both positions
without consuming events and waits for matching samples because the host counters
and ring positions are read separately. [Linux BPF ring buffer](https://docs.kernel.org/bpf/ringbuf.html)

For example, on a four-vCPU Debian 6.12 guest, four workers issued 480,000
cached lookups while the plugin had a CPU quota of 10 ms per 100 ms. The host
counted all 480,000. The ring accepted 282,221, so 197,779 records were lost.
The four workers' published PID counts also summed to 282,221. When checking
PID attribution separately, establish a baseline for each worker before the
workload and keep it alive through the next publication.
