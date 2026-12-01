# eBPF development plugin

`ebpf-dev.plugin` collects Linux page-cache activity (`cachestat`) and directory-cache
activity (`dcstat`) through the shared Go Agent. Each collector runs as a singleton
job with its own update interval.

| Context | Dimensions | Unit |
| --- | --- | --- |
| `mem.cachestat_ratio` | `ratio` | `%` |
| `mem.cachestat_dirties` | `dirty` | `page/s` |
| `mem.cachestat_hits` | `hit` | `hits/s` |
| `mem.cachestat_misses` | `miss` | `misses/s` |
| `filesystem.dc_hit_ratio` | `ratio` | `%` |
| `filesystem.dc_reference` | `reference`, `slow`, `miss` | `files` |

The directory-cache hit ratio covers all lookups since the job attached its probes.
The three lookup counts cover activity since the previous successful sample.
This job collects host counts on Linux amd64 with kernel BPF ring-buffer support.
The released return probe reads the x86-64 return register. The page-cache job
uses the base CO-RE probes and has its own kernel requirements.

## Install and enable on a development Agent

Use a 64-bit Linux development host with kernel BTF at `/sys/kernel/btf/vmlinux`,
kprobe support, the libelf development files and `setcap`. From the source checkout, run

```sh
sudo ./netdata-installer.sh --enable-plugin-ebpf-dev
```

The root installer sets `ebpf-dev.plugin` to mode `0750`, owned by root and the
Netdata service group, with the file capability `cap_sys_admin=ep`. The plugin
runs as the service user. The whole eBPF Go process, including its configuration
handlers, holds this broad capability. Stock Debian 13 requires it to attach
these kprobes at its default `kernel.perf_event_paranoid=3`.
[Debian kernel patch](https://sources.debian.org/patches/linux/6.12.111-1/features/all/security-perf-allow-further-restriction-of-perf_event_open.patch/)

The stock Netdata systemd unit already permits `CAP_SYS_ADMIN` in its capability
bounding set. A custom unit or container must also permit it. With a custom
installation prefix, prepend that prefix to the paths below.

The stock `/usr/lib/netdata/conf.d/ebpf-dev.conf` keeps probes disabled. On the test Agent,
enable the desired collectors in `/etc/netdata/ebpf-dev.conf` and restart the Agent.

```yaml
default_run: no
modules:
  cachestat: yes
  dcstat: yes
```

Both jobs default to 10 seconds. Use Dynamic Configuration to change a job's
`update_every`, disable it to detach its probes, or enable it to attach a fresh set.
The configuration test checks job settings. Kernel attachment is checked when the job starts.
For comparisons with the shipped eBPF plugin, use separate test Agents or select one
producer per context so queries have a single source.

### Per-process activity

Set `collect_pids: true` in the cachestat **job** to make its PID snapshots
available to the installed apps and cgroups collectors. The default is false.
Enabling it allocates a per-CPU map with up to 32,768 thread entries and creates
the v6 shared-memory segment on the first successful PID sample. Collection
checks live task identities in `/proc` at each job interval and folds thread
activity into process totals. If a failed publication leaves pending activity,
the next sample reserves space for those still-live processes first. The writer
reports when the 32,768-process snapshot is full.

Run the developer plugin as the only PID publisher in the test VM. The shipped
Go eBPF plugin uses the same shared-memory and semaphore names. Disable its PID
publisher before starting a development run. If it leaves a semaphore behind,
the developer plugin reports the conflict and continues collecting host data.
A fresh VM provides clean shared-memory objects and isolates the reader charts
when comparing implementations.

Disabling PID collection withdraws the snapshot. The host charts continue with
the job enabled. Newly observed and replaced tasks start with a fresh counter
baseline. Both v6 readers use a numeric PID to look up a row. If the PID is
reused after the producer checks the task in procfs and before the reader
looks it up, the old row can be attributed to the replacement process. Activity
from a worker that exits between scans cannot be reliably attributed. The
current cgroups reader can also count a published delta again if the process
leaves its cgroup and returns before the next publication.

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
