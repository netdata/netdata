# eBPF development plugin

`ebpf-dev.plugin` collects host-wide Linux page-cache activity through the shared Go Agent.
Its singleton `cachestat` job uses the base CO-RE probes and publishes four contexts.

| Context | Dimension | Unit |
| --- | --- | --- |
| `mem.cachestat_ratio` | `ratio` | `%` |
| `mem.cachestat_dirties` | `dirty` | `page/s` |
| `mem.cachestat_hits` | `hit` | `hits/s` |
| `mem.cachestat_misses` | `miss` | `misses/s` |

## Install and enable on a development Agent

Use a 64-bit Linux development host with kernel BTF at `/sys/kernel/btf/vmlinux`,
kprobe support, the libelf development files and `setcap`. From the source checkout, run

```sh
sudo ./netdata-installer.sh --enable-plugin-ebpf-dev
```

The installer grants `CAP_BPF` and `CAP_PERFMON` to the root-owned, service-group-executable
`ebpf-dev.plugin`. The process reads configuration and writes state as the service user.
The unit generated for this development build includes `CAP_BPF` in the service's capability
bounding set. A custom unit or container must also permit both capabilities. With a custom
installation prefix, prepend that prefix to the paths below.

If startup reports `attach kprobe ... permission denied`, check
`sysctl kernel.perf_event_paranoid` on the host. On Debian 6.12 kernels with the
distribution's perf restriction, a value above 2 requires `CAP_SYS_ADMIN` for the
perf event used to attach each probe. Use a development kernel whose policy permits
those events with the two installed capabilities.
[Debian kernel patch](https://sources.debian.org/patches/linux/6.12.111-1/features/all/security-perf-allow-further-restriction-of-perf_event_open.patch/)

The stock `/usr/lib/netdata/conf.d/ebpf-dev.conf` keeps probes disabled. On the test Agent,
enable the collector in `/etc/netdata/ebpf-dev.conf` and restart the Agent.

```yaml
default_run: no
modules:
  cachestat: yes
```

The default job collects every 10 seconds. Use Dynamic Configuration to change
`update_every`, disable the job to detach its probes, or enable it to attach a fresh set.
The configuration test checks job settings. Kernel attachment is checked when the job starts.
For comparisons with the shipped eBPF plugin, use separate test Agents or select one
cachestat producer at a time so context queries have a single source.

To inspect the installed binary at the default prefix, run

```sh
getcap /usr/libexec/netdata/plugins.d/ebpf-dev.plugin
sudo -u netdata /usr/libexec/netdata/plugins.d/ebpf-dev.plugin --version
```

Use the development option again when reinstalling. The source installer resets plugin
permissions during updates. If the binary remains in a reused prefix, set `ebpf-dev = no`
under `[plugins]` in `netdata.conf` to prevent the Agent from starting it.
