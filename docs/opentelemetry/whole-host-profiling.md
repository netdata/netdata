# Whole-Host Profiling with eBPF

`ebpf-profiler.plugin` profiles every process of a Linux host, continuously, with no change to the applications: no
agent to load, no restart, no instrumentation. It embeds the
[OpenTelemetry eBPF profiler](https://github.com/open-telemetry/opentelemetry-ebpf-profiler) and sends its profiles to
the OpenTelemetry plugin of the same Agent, which stores them on the node. You explore them in the
[Profiles view](/docs/opentelemetry/profiles-view.md).

:::note

Continuous profiling is a preview. No default install includes the plugin: it is a separate native package, and an
opt-in build flag for static builds, Docker images and source installs. It was run on x86-64 only; arm64 and large
hosts have not been validated. Options and stored data can change between versions. See [Limitations](#limitations).

:::

## What it collects

| Profile | Default | Profile type and unit | Shows |
|:--------|:--------|:----------------------|:------|
| On-CPU | on, 20 samples per second for each CPU | `samples`, `count` | Which functions use the CPU |
| Off-CPU | off | `off_cpu`, `nanoseconds` | Where threads wait: locks, disk, network, sleep |

A sample is one call stack: kernel frames, native frames and the frames of the language runtime, in one stack. The
plugin does not collect memory allocation, lock or heap profiles, and it creates no charts.

Each sample carries these fields, which you can filter and group by:

| Field | Content |
|:------|:--------|
| `resource.attributes.process.executable.name` | The name of the executable |
| `resource.attributes.process.executable.path` | The path of the executable |
| `resource.attributes.process.pid` | The process ID |
| `resource.attributes.container.id` | The container ID, for a process in a container |
| `resource.attributes.container.name` | The name of the container. In a Kubernetes pod, the name of the container in the pod. |
| `resource.attributes.k8s.namespace.name` | The Kubernetes namespace of the pod |
| `resource.attributes.k8s.pod.name` | The Kubernetes pod |
| `resource.attributes.k8s.container.name` | The name of the container in the pod |
| `resource.attributes.k8s.replicaset.name`, `k8s.daemonset.name`, `k8s.statefulset.name` or `k8s.job.name` | The object that controls the pod, when it is one of these four kinds |
| `resource.attributes.systemd.unit` | The systemd service of a process outside containers |
| `resource.attributes.service.name` | The service name, only for a process whose APM agent reports it to the profiler |
| `attributes.thread.name` | The name of the thread |

The container and Kubernetes names come from `cgroups.plugin` of the same Agent. See [Containers](#containers).

## Requirements

| Requirement | Detail |
|:------------|:-------|
| Operating system | Linux, kernel 5.10 or later. On an older kernel the plugin disables itself. |
| Architecture | x86-64 or arm64 |
| Netdata | Installed with the plugin and with the OpenTelemetry plugin: see [Enable it](#enable-it) |
| Build toolchain | Go 1.27 or later, for static builds, Docker images and source installs |
| Privileges | The plugin file is setuid root, and `netdata.service` has `CAP_SYSLOG` in its capability bounding set |
| Container and pod names | `cgroups.plugin` enabled in the same Agent (it is by default). Without it the plugin profiles the host and stores no container or pod names. |
| OpenTelemetry plugin | Its OTLP/gRPC listener on a loopback address, without TLS, and `auth.enabled: false` |
| Viewing | A signed-in Netdata Cloud user of the Space of the node, on a paid plan or an active trial |

### Supported runtimes

The embedded profiler is version `v0.0.202636`. It unwinds these runtimes without any configuration:

| Runtime | Versions |
|:--------|:---------|
| Native code (C, C++, Rust, Zig), with or without frame pointers | Any; 64-bit executables |
| Go | 1.13 to 1.27 |
| Java and other HotSpot JVM languages | JDK 7 and later |
| Python | 3.6 to 3.14 |
| Node.js (V8) | V8 8.1 and later (Node.js 14 and later; Node.js 16 and later on arm64) |
| Ruby | 2.5 to 4.0 |
| PHP | 7.3 to 8.5 |
| Perl | 5.28 to 5.42 |
| .NET | 6 to 10 |
| Erlang and Elixir (BEAM) | OTP 27 and 28 |
| LuaJIT | Builds with 64-bit garbage-collector references (`LJ_GC64`) |

The runtimes name their own functions. For native code, the plugin reads the function names from the symbol table of
each executable, on the node. An executable without a symbol table shows as `file+0xaddress`: most programs from
distribution packages are stripped. On the development machine, about 45% of the native self time had no function
name for this reason. The plugin does not download debug symbols and does not upload executables or symbols anywhere.

For Go and for the interpreted and managed runtimes, a function also has its source file, as the runtime names it: a
path or a file name. Native and kernel functions have no source file. Line numbers are not stored for any runtime.

## Enable it

1. Install the plugin. Choose the row of your install type:

   | Install type | How | What it sets up |
   |:-------------|:----|:----------------|
   | Native DEB or RPM package, x86-64 | Install `netdata-plugin-ebpf-profiler` | Plugin privileges and the `CAP_SYSLOG` drop-in. It restarts the Agent once. |
   | Static build | Build the archive with `EXTRA_INSTALL_FLAGS=--enable-plugin-ebpf-profiler` | The static installer sets both |
   | Source install | `./netdata-installer.sh --enable-plugin-otel --enable-plugin-ebpf-profiler` | The installer sets both |
   | Docker | Build the image with `--build-arg EXTRA_INSTALL_OPTS=--enable-plugin-ebpf-profiler` | See [Netdata in a Docker container](#netdata-in-a-docker-container) |
   | CMake directly | `-DENABLE_PLUGIN_OTEL=On -DENABLE_PLUGIN_EBPF_PROFILER=On` | Nothing: do steps 2 and 3 by hand |

   The package is not built for arm64, for Enterprise Linux 7 or for Amazon Linux 2. The `netdata` package suggests
   it and never installs it by itself:

   ```bash
   sudo apt install netdata-plugin-ebpf-profiler    # Debian, Ubuntu
   sudo dnf install netdata-plugin-ebpf-profiler    # Fedora, Enterprise Linux
   sudo zypper install netdata-plugin-ebpf-profiler # openSUSE
   ```

   A static build from the Netdata source tree:

   ```bash
   EXTRA_INSTALL_FLAGS=--enable-plugin-ebpf-profiler ./packaging/makeself/build-static.sh x86_64
   ```

2. Check the privileges of the plugin. After a CMake install, set them as root:

   ```bash
   chown root:netdata /usr/libexec/netdata/plugins.d/ebpf-profiler.plugin
   chmod 4750 /usr/libexec/netdata/plugins.d/ebpf-profiler.plugin
   ```

3. Check the `CAP_SYSLOG` drop-in on a host with systemd. `systemctl show -p DropInPaths netdata.service` lists
   `netdata.service.d/ebpf-profiler.conf` when it is installed. To add it by hand, create
   `/etc/systemd/system/netdata.service.d/ebpf-profiler.conf`:

   ```ini
   [Service]
   CapabilityBoundingSet=CAP_SYSLOG
   ```

   Then run `systemctl daemon-reload`.

4. Restart the Agent, unless the package did. It starts the plugin, and the plugin profiles the host with the default
   configuration.

5. Verify. The Agent journal has a line like this one:

   ```text
   ebpf-profiler.plugin: profiling at 20 Hz, off-CPU off, exporting to 127.0.0.1:4317
   ```

   The chart `netdata.otel.profile_samples` of the node then shows the samples that the OpenTelemetry plugin stores,
   on its `accepted` dimension.

In this preview, each install type was run once: the DEB on Debian 12, the RPM on Fedora 45, the static archive and the
Docker image on a Debian 11 host with kernel 5.10. Package upgrades were not tested.

To stop profiling, set `enabled: no` in `ebpf-profiler.conf`, or set `ebpf-profiler = no` in the `[plugins]` section
of `netdata.conf`, and restart the Agent. Removing the package, or running the uninstaller, removes the plugin and
the drop-in.

## Configuration

The plugin needs no configuration. To change an option, edit `ebpf-profiler.conf` with
[`edit-config`](/docs/netdata-agent/configuration/README.md#edit-configuration-files) and restart the Agent. The file
is YAML. An option that the file leaves out keeps its default. With a value that is out of range, the plugin logs the
error and disables itself.

| Option | Default | Description |
|:-------|:--------|:------------|
| `enabled` | `yes` | Turns profiling on or off. With `no`, the plugin exits when it starts. |
| `endpoint` | `127.0.0.1:4317` | The OTLP/gRPC address of the OpenTelemetry plugin of this Agent. Set it when `otel.yaml` moves the listener. |
| `cpu.samples_per_second` | `20` | How many times per second the plugin samples each CPU, from 1 to 1000. A higher value gives more detail and uses more CPU and disk. |
| `off_cpu.enabled` | `no` | Adds off-CPU profiling. It runs on every context switch of the host, so its cost increases with the context-switch rate. |
| `off_cpu.threshold` | `0.01` | The fraction of context switches that the plugin records, greater than 0 and at most 1. `0.01` is 1%. |
| `log.level` | `error` | The lowest level of the profiler engine's messages that the plugin logs: `debug`, `info`, `warn`, `error` or `none`. Above `debug`, the plugin logs each kind of message once per hour and leaves out errors that are known to be harmless. |
| `memory.limit_mib` | `192` | The memory target of the plugin, in MiB: at least 64, or 0 for no target. It is not a hard cap. Near this value the plugin frees memory more often, which uses more CPU. |
| `memory.symbols_mib` | `32` | The memory for the symbol tables that name native frames, in MiB, from 1 to 4096. When it is reached, the plugin drops the tables it used least recently, and some native frames show as `file+0xaddress`. |
| `debug.pprof_address` | empty | For developers. A loopback IP address and port, for example `127.0.0.1:6060`, that serves the Go runtime profiles of the plugin at `/debug/pprof/` and its counters at `/debug/vars`. Empty means no listener. |

Example: sample less often, and add off-CPU profiling.

```yaml
cpu:
  samples_per_second: 10

off_cpu:
  enabled: yes
  threshold: 0.01
```

How long the profiles are kept is a setting of the OpenTelemetry plugin: see
[Profiles Ingestion and Storage](/docs/opentelemetry/profiles-ingestion-and-storage.md#retention).

## Containers

The plugin runs on the host and profiles the processes of all containers, because it samples every CPU of the host.
The containers need no flag, no capability and no volume.

Every sample of a process in a container has `container.id`, which the profiler reads from the cgroup of the process.
The names come from `cgroups.plugin`: the plugin asks the `cgroups-lookup` service of the Agent that started it, over
a local socket in the run directory of the Agent, for the name of each cgroup that has profiled processes. They are
the names and labels that `cgroups.plugin` resolves for the container charts of the Agent. The plugin does not talk to
a container runtime, to the kubelet or to the Kubernetes API.

| Workload | Fields | Checked |
|:---------|:-------|:--------|
| Docker container | `container.name` | On a live host |
| Kubernetes pod | `k8s.namespace.name`, `k8s.pod.name`, `k8s.container.name`, the field of the controller, and `container.name` with the name of the container in the pod | On a live host, with one k3s pod |
| Podman, LXC, systemd-nspawn container, libvirt virtual machine | `container.name` | With test fixtures only |
| systemd service outside containers | `systemd.unit` | On a live host |

- **Requirements of the names.** `cgroups.plugin` must be enabled (`cgroups = yes` in the `[plugins]` section of
  `netdata.conf`, the default) and must itself be able to name the container. Its requirements apply unchanged:
  access to Docker or Podman, and for pods access to the kubelet and the Kubernetes API with the
  service-account token of the Netdata pod. See
  [Enabled cgroups](/src/collectors/cgroups.plugin/README.md#enabled-cgroups),
  [Podman container names](/src/collectors/cgroups.plugin/README.md#note-on-podman-container-names) and
  [Kubernetes API access](/src/collectors/cgroups.plugin/README.md#note-on-kubernetes-api-access).
- **Without `cgroups.plugin`.** The plugin keeps profiling. Samples have `container.id` and `systemd.unit`, and no
  container or pod name. The plugin tries the service again every 30 seconds, and names appear when it answers.
- **A container without a name.** When `cgroups.plugin` cannot name a container, the sample has the container ID
  only.
- **New containers.** `cgroups.plugin` names a container some seconds after it starts. The plugin asks again, at
  most one minute apart, until the name is known, so the first samples of a new container can have no name. It asks
  again for known names every 5 minutes.
- **systemd units.** The plugin reads `systemd.unit` from the cgroup path of the process, without the service.
  Instances of a template unit share one name (`name@.service`), and transient units (`run-*.service`) get no unit.
  The processes of a named container, and of a cgroup whose path has a container ID, get no `systemd.unit`.
- **Limit.** The plugin remembers at most 4,096 cgroups with profiled processes, and forgets a cgroup 10 minutes
  after its last sample. Beyond the limit, the processes of other cgroups get no container or pod name.

### Netdata in a Docker container

The published Netdata images do not include the plugin. Build an image with it from the Netdata source tree:

```bash
docker build --target regular --build-arg EXTRA_INSTALL_OPTS=--enable-plugin-ebpf-profiler \
  -f packaging/docker/Dockerfile -t netdata-profiler .
```

Then add these flags to the documented [Docker install](/packaging/docker/README.md#recommended-way). The plugin
profiles the whole host from inside the container.

| Flag | Why | Without it the plugin logs |
|:-----|:----|:---------------------------|
| `--pid=host` (in the documented command) | The plugin reads `/proc` of every process of the host | `not in the PID namespace of the host: in a container, share it (docker run --pid=host)` |
| `--cap-add SYS_ADMIN` (in the documented command) | Loading eBPF programs | `CAP_SYS_ADMIN is missing, which loading eBPF programs needs: ...` |
| `--cap-add SYSLOG` | Kernel function names | `the kernel hides its symbol addresses from this process: CAP_SYSLOG is missing ...`, or `unable to read kallsyms addresses - check capabilities` |
| `--cap-add SYS_RESOURCE` | The profiler raises its locked-memory limit to create eBPF maps | `failed to adjust rlimit: failed to set temporary rlimit: operation not permitted` |
| `--cap-add IPC_LOCK` | The profiler watches for kernel modules that load later | It keeps profiling. With `log.level: warn`: `Failed to start kallsyms monitor: mmap: operation not permitted` |
| `-v /sys/kernel/tracing:/sys/kernel/tracing:ro` | Attaching to kernel tracepoints. `/sys/kernel/debug` works too. | `neither debugfs nor tracefs are mounted` |

When a requirement is missing, the plugin logs one line, disables itself and the Agent keeps running.

The profiles have the names of the containers of the host only when `cgroups.plugin` in the Netdata container can
name them. The documented command has what that needs. In the test, these three mounts together were necessary:

| Mount | Without it |
|:------|:-----------|
| `-v /sys:/host/sys:ro` | `cgroups.plugin` finds no containers |
| `-v /proc:/host/proc:ro` | `cgroups.plugin` finds no containers |
| `-v /var/run/docker.sock:/var/run/docker.sock:ro` | Containers have their 12-character ID as name |

To verify, look at the cgroup charts of the Agent: they must show container names, not IDs. The profiler has the
same names, because it takes them from `cgroups.plugin`.

Off-CPU profiling (`off_cpu.enabled: yes`) needed one more flag on the test host, which has kernel 5.10:
`--ulimit memlock=-1:-1`. Without it the plugin logs `creating sched_times map: creating map: map create: operation
not permitted (MEMLOCK may be too low ...)` and disables itself. Kernel 5.10 counts the memory of eBPF maps against
the locked-memory limit of the process. Kernels from 5.11 do not, and were not tested.

The complete command:

```bash
docker run -d --name=netdata \
  --pid=host \
  --network=host \
  -v netdataconfig:/etc/netdata \
  -v netdatalib:/var/lib/netdata \
  -v netdatacache:/var/cache/netdata \
  -v netdatalog:/var/log/netdata \
  -v /:/host/root:ro,rslave \
  -v /etc/passwd:/host/etc/passwd:ro \
  -v /etc/group:/host/etc/group:ro \
  -v /etc/localtime:/etc/localtime:ro \
  -v /proc:/host/proc:ro \
  -v /sys:/host/sys:ro \
  -v /etc/os-release:/host/etc/os-release:ro \
  -v /var/log:/host/var/log:ro \
  -v /var/run/docker.sock:/var/run/docker.sock:ro \
  -v /run/dbus:/run/dbus:ro \
  -v /sys/kernel/tracing:/sys/kernel/tracing:ro \
  --restart unless-stopped \
  --cap-add SYS_PTRACE \
  --cap-add SYS_ADMIN \
  --cap-add SYSLOG \
  --cap-add SYS_RESOURCE \
  --cap-add IPC_LOCK \
  --security-opt apparmor=unconfined \
  netdata-profiler
```

The `netdatalog` volume keeps the stored profiles when you recreate the container: the OpenTelemetry plugin stores
them under `/var/log/netdata/otel`.

These flags were established on one host: Docker 20.10, kernel 5.10, cgroup v2, AppArmor enabled. There the plugin
also started without `SYS_PTRACE` and without `apparmor=unconfined`. `--privileged` alone is not enough: the plugin
still needs `--pid=host` and the tracefs mount. Not tested: `CAP_BPF` with `CAP_PERFMON` in place of `SYS_ADMIN`,
Podman, rootless Docker and Kubernetes.

## Cost

The plugin uses CPU and memory all the time. These numbers are from one development machine (16 CPUs, kernel 7.0, a
desktop workload and containers) with the default configuration. They are not a guarantee for other hosts.

| Resource | Measured |
|:---------|:---------|
| CPU of the plugin | 1.4% to 1.9% of one core in steady state; 1.8% on average over 46 minutes under the installed Agent. More during the first minute, while the profiler reads the unwind information of the running programs. |
| Memory of the plugin | 249 MB resident at the peak during start, 84 MB after 7 minutes, 118 MB after 16 minutes, 127 MB after 46 minutes. 18 MB of the 32 MiB symbol budget was in use. |
| Disk, in the OpenTelemetry plugin | About 106,000 samples in 58 minutes while the machine ran builds and tests: in the order of 100 MB per day. The default 1GB retention holds about one week. |
| Installation size | About 30 MB |

To lower the cost:

- Lower `cpu.samples_per_second`. This lowers the CPU use of the plugin and the disk use of the profiles.
- Leave `off_cpu.enabled` off on hosts with a high context-switch rate. Its cost was measured once, for 30 minutes
  on a quiet host (8 CPUs, kernel 5.10, about 4,500 context switches per second, default `off_cpu.threshold`), next
  to an Agent with on-CPU profiling only. The plugin used 0.9% of one core in place of 0.6%, about the same memory,
  and the stored profiles grew by 1.9 MB per hour in place of 1.2 MB per hour. A busy host was not measured.
- Lower `memory.symbols_mib` to use less memory, at the price of more native frames without a name.

To see the cost on your node, use the Agent's application charts (`app.cpu_utilization`, `app.mem_usage`) and
`netdata.otel.index_size`, dimension `profiles`.

## Security considerations

Read this before you enable the plugin on a host that runs workloads of several teams or tenants.

- **The plugin runs as root.** The file is setuid root (mode `4750`, group `netdata`), so only root and the `netdata`
  group can execute it. It keeps root for as long as it runs: it loads eBPF programs into the kernel and reads the
  memory and the executable files of every process of the host. A flaw in the plugin or in the embedded profiler is
  a flaw in a root process.
- **`CAP_SYSLOG` is added to the Netdata service.** The drop-in adds it to the capability bounding set of
  `netdata.service`. The `netdata` user does not get it; only setuid-root plugins of the service can use it. With it,
  the plugin reads kernel symbol addresses, which `kernel.kptr_restrict=1` hides from other processes.
- **The plugin does not talk to a container runtime.** It does not open the Docker socket, and it does not call
  the kubelet or the Kubernetes API. It asks the `cgroups-lookup` service of the Agent that started it, over a local
  socket in the run directory of the Agent, with the token of that Agent. It sends cgroup paths and receives names.
  The cgroup paths are not stored in the profiles.
- **Profiles describe what runs on the host.** They hold executable names and paths, process IDs, thread names,
  container, pod, namespace and systemd unit names, the function names of every program, including kernel functions,
  and source file paths for the runtimes that report them. They do not hold source code, line numbers, function
  arguments, variable values, memory contents, command lines or environment variables.
- **Who can read them.** The stored files are under the OpenTelemetry plugin's `base_dir`, readable by the `netdata`
  user and root. Through the dashboard and the API, profiles are marked as sensitive data: a query requires a
  signed-in Netdata Cloud user of the Space of the node with permission to view sensitive data.
- **The link to the OpenTelemetry plugin has no TLS and no authentication.** It is a loopback connection. Any local
  process can send profiles to the same listener, as it can send logs and traces: see
  [Securing the OTLP Endpoint](/docs/opentelemetry/securing-the-otlp-endpoint.md).
- **The debug listener is off by default.** `debug.pprof_address` accepts only a loopback IP address. Any local user
  can read it while it is on, and it shows the internals of a root process. Do not turn it on in production.

### What data leaves the host

By default, none. The plugin sends profiles only to the OpenTelemetry plugin of the same Agent, and that plugin
stores them on the local disk. The plugin does not contact symbol servers, and it uploads no executables or symbols.

Profile data leaves the host in these cases only:

- A permitted user queries it. The answer goes through Netdata Cloud to the browser, encrypted, and is not stored in
  Netdata Cloud.
- You enable `remote_storage` in `otel.yaml`. The stored profile files are then also uploaded to your object storage,
  together with logs and traces.
- You set `endpoint` to an address that is not on this host. The plugin does not check that the address is a loopback
  address, and the connection has no TLS. Do not do this.

## Limitations

- On-CPU profiles only by default. Off-CPU profiling is opt-in. In a Docker container on kernel 5.10 it needs a higher
  locked-memory limit: see [Netdata in a Docker container](#netdata-in-a-docker-container).
- No line numbers. A source file only for Go and for interpreted and managed runtimes; none for native and kernel
  functions.
- Function names for native code only from the symbol table of the executable: no debug-symbol packages, no
  debuginfod, no build-ID lookup. 32-bit executables are not named.
- Container and pod names only where `cgroups.plugin` has them. They were checked on a live host for Docker and for
  one k3s pod; Podman, LXC, systemd-nspawn and libvirt only with test fixtures. Not checked: a cluster with the
  systemd cgroup driver, and an Agent that runs as a pod.
- Trace and span IDs are on a sample only when the instrumentation of the process exposes its trace context to the
  profiler. This was tested with synthetic data only.
- The thread ID and the CPU number of a sample are not stored, so there is no per-CPU or per-thread-ID view.
- The profiles of one node are queried at a time.
- Not in any default install. The native package is x86-64 only; the published static builds and Docker images do
  not include the plugin. Not validated on arm64 or on hosts with many CPUs.

## Troubleshooting

The plugin logs to the Agent journal with the prefix `ebpf-profiler.plugin:`.

| Message or symptom | Cause | What to do |
|:-------------------|:------|:-----------|
| `the kernel hides its symbol addresses from this process: CAP_SYSLOG is missing ...; disabling the plugin`, or `the eBPF profiler failed to start: ... unable to read kallsyms addresses - check capabilities; disabling the plugin` | `netdata.service`, or the container, does not have `CAP_SYSLOG` | Add the drop-in of step 3 and restart the Agent. In Docker, add `--cap-add SYSLOG`. |
| `not running as root: the plugin file must be owned by root with the setuid bit (mode 4750); disabling the plugin` | The plugin file lost its owner or mode | Do step 2 |
| `not in the PID namespace of the host: in a container, share it (docker run --pid=host); disabling the plugin` | The Agent runs in a container with its own PID namespace | See [Netdata in a Docker container](#netdata-in-a-docker-container) |
| `CAP_SYS_ADMIN is missing, which loading eBPF programs needs: ...; disabling the plugin` | The service or the container does not grant the capability | In Docker, add `--cap-add SYS_ADMIN` |
| `the eBPF profiler failed to start: ... failed to adjust rlimit ...` or `... neither debugfs nor tracefs are mounted; disabling the plugin` | A container without `SYS_RESOURCE` or without tracefs | See [Netdata in a Docker container](#netdata-in-a-docker-container) |
| `kernel ... is older than 5.10; disabling the plugin` | The kernel is too old | Use a host with kernel 5.10 or later |
| `export failed: ...` | The OpenTelemetry plugin does not run, listens on another address, requires TLS, or has `auth.enabled: true`. The plugin logs the first three failures of a series, and `export works again` afterwards. The batches that fail are lost. | Make `endpoint` match `receivers.otlp.protocols.grpc.endpoint` of `otel.yaml` |
| `the symbol table budget of 32 MiB is full; some native frames stay unnamed (memory.symbols_mib)` | The host runs more native programs than the budget holds | Raise `memory.symbols_mib`, and `memory.limit_mib` by the same amount |
| `more than 4096 cgroups with profiled processes; the processes of other cgroups get no container or pod name until some end` | The limit of cgroups that the plugin remembers | Nothing to set. Names return when cgroups end: a cgroup is forgotten 10 minutes after its last sample. |
| `the cgroups-lookup service of the Agent is not available (...): container and pod names appear when it is` | `cgroups.plugin` is disabled or has not started yet. The plugin logs this at most once in 10 minutes, and `connected to the cgroups-lookup service of the Agent` afterwards. | Set `cgroups = yes` in the `[plugins]` section of `netdata.conf` |
| `the cgroups-lookup service of the Agent does not accept the plugin (...): no container or pod names` | The service refused the token or the protocol of the plugin. The plugin does not try again. | Check that the plugin and the Agent are of the same build, and restart the Agent |
| `not started by a Netdata Agent (no invocation ID): no container or pod names` | The plugin was started by hand | Let the Agent start the plugin |
| Samples have a container ID and no container or pod name | `cgroups.plugin` has no name for the container | Check the name of the container on its Agent charts, and the requirements in [Containers](#containers) |
| Native frames show as `file+0xaddress` | The executable is stripped | Keep the symbol table in your own programs |
| The Profiles view has no data | The plugin does not run, or the viewer has no access | Check the journal and `netdata.otel.profile_samples`; check the sign-in and the plan |

## Where to next

- [Profiles View](/docs/opentelemetry/profiles-view.md) — explore the profiles.
- [Profiles Ingestion and Storage](/docs/opentelemetry/profiles-ingestion-and-storage.md) — retention, offloading and
  sizing.
- [`otel-profiles` Function Reference](/docs/opentelemetry/otel-profiles-function.md) — query profiles through the API.
