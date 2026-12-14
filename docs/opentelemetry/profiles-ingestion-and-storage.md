# Profiles Ingestion and Storage

The Netdata Agent receives OpenTelemetry profiles over OTLP, stores them on its own disk, indexed, and serves them to
the Profiles view of the dashboard. This page covers the endpoints, how samples are stored, how long they are kept,
offloading to object storage, and sizing.

:::note

Continuous profiling is a preview. The OpenTelemetry profiles signal is itself in Alpha (`v1development`), so its wire
format can change, and the stored data, the options and the dashboard of this feature can change between Netdata
versions. See [Limitations](#limitations).

:::

## Where profiles come from

| Sender | Notes |
|:-------|:------|
| `ebpf-profiler.plugin` of the same Agent | Profiles every process of the host with no change to the applications. See [Whole-Host Profiling with eBPF](/docs/opentelemetry/whole-host-profiling.md). |
| Any other sender of OTLP profiles | It must use the `v1development` version of the OTLP profiles protocol. Senders other than `ebpf-profiler.plugin` have not been tested. |

## Endpoints

Profiles use the same two OTLP listeners as metrics, logs and traces. Nothing has to be enabled for profiles.

| Transport | Default address | Default state | Profiles endpoint |
|:----------|:----------------|:--------------|:------------------|
| OTLP/gRPC | `127.0.0.1:4317` | on | The service `opentelemetry.proto.collector.profiles.v1development.ProfilesService` |
| OTLP/HTTP | `127.0.0.1:4318` | off | `POST /v1/profiles`, with a protobuf (`application/x-protobuf`) or JSON (`application/json`) body |

- The listeners, their TLS settings and the `auth` section of `otel.yaml` apply to profiles as they apply to logs and
  traces. To turn on the OTLP/HTTP listener or to accept senders from other hosts, see
  [OTLP Ingestion](/docs/opentelemetry/otlp-ingestion.md) and
  [Securing the OTLP Endpoint](/docs/opentelemetry/securing-the-otlp-endpoint.md).
- A request can be compressed with gzip. A request larger than 4 MiB is rejected as a whole.
- With `auth.enabled: true`, each sender must set the `X-Scope-OrgID` header to its tenant name, and the plugin rejects
  profiles without it. `ebpf-profiler.plugin` sends no such header, so it works only with `auth.enabled: false`.

The plugin answers a request after it wrote the samples to disk. It rejects a sample, and keeps the rest of the
request, when:

- the timestamp of the sample is more than 24 hours in the past or more than 10 minutes in the future;
- the sample has a value of zero: no values and no timestamps;
- the sample refers to a call stack that the request does not define.

The answer then carries the number of rejected samples in the message of its `partial_success` field.

## How samples are stored

Profiles are stored under `base_dir` (default `/var/log/netdata/otel/v2` on package installs), in its `profiles/`
directory. Incoming samples are appended to one write-ahead log. When it reaches
`profiles.rotation.default.max_file_size` (25MB) or `profiles.rotation.default.max_entries` (50000 samples), or about
15 minutes after its first sample, it is sealed into an indexed file and the write-ahead log is deleted. Queries also
read the write-ahead log, so new samples are visible before they are sealed.

One sample of a request becomes one stored row:

| Part of the row | Content |
|:----------------|:--------|
| Timestamp | The earliest timestamp of the sample, or the time of its profile. A sample without any time gets its arrival time. |
| Value | The sum of the values of the sample. For a sample without values, the number of its timestamps: one observation each. |
| Call stack | A reference to the stack, which is stored one time in each file. |
| Trace ID and span ID | Present only when the sender links the sample to a span. |
| Indexed fields | `profile.type`, `profile.unit`, the resource attributes (`resource.attributes.*`), the scope (`scope.*`), and the attributes of the profile and of the sample (`attributes.*`). |

Every indexed field can be used as a filter and as a group-by field in the
[Profiles view](/docs/opentelemetry/profiles-view.md) and in the
[`otel-profiles` Function](/docs/opentelemetry/otel-profiles-function.md).

A frame of a stack is stored as a function name, a kind, and a source file when the sender names one. The kind is
the runtime of the frame (`native`, `kernel`, `jvm`, and so on, from the `profile.frame.type` attribute). The receiver
does not resolve names:

- A frame that the sender did not name is stored as `file+0xaddress`, as `0xaddress` when the sender gave no file, or
  as `[unknown]`.
- The source file is the file name of the function in the request, a path or a bare file name, stored as sent.
  `ebpf-profiler.plugin` sends one for Go and for interpreted and managed runtimes, and none for native and kernel
  frames. A function is identified by its name, its kind and its source file, so two functions with one name in two
  files stay apart.
- Line numbers are not stored.
- The source file is not an indexed field: it cannot be used as a filter or as a group-by field.
- A stack keeps at most 512 frames. A deeper stack keeps the frames nearest its leaf and gets `[truncated]` as its
  root.

## Retention

Retention applies to sealed indexed files, oldest first, when any of three limits is exceeded:

| Option | Default | Meaning |
|:-------|:--------|:--------|
| `profiles.retention.default.max_files` | 100000 | Maximum number of indexed files kept |
| `profiles.retention.default.max_total_size` | 1GB | Maximum total size of indexed files kept |
| `profiles.retention.default.max_age` | 7 days | Maximum age of an indexed file |

Profiles have their own settings, separate from `logs` and `traces`, with the same options and the same defaults. The
three signals share `base_dir`, the `auth` setting and the `remote_storage` settings. `max_total_size` is not a cap on
the disk use of the plugin: the active write-ahead log, catalogs, and the download cache for offloaded data are
additional.

Set the limits under `profiles.retention.default`; a user `otel.yaml` needs only the fields that change:

```yaml
profiles:
  retention:
    default:
      max_total_size: "5GB"
      max_age: "14 days"
```

Edit `otel.yaml` with [`edit-config`](/docs/netdata-agent/configuration/README.md#edit-configuration-files) and restart
the Agent. An environment variable overrides the file: the variable name is the option path in upper case after
`NETDATA_OTEL_CFG_`, for example `NETDATA_OTEL_CFG_PROFILES_RETENTION_MAX_AGE`. Per-tenant entries work as for logs
and traces. The full option list is in the [OpenTelemetry plugin reference](/src/crates/otel-plugin/README.md).

Profiles are stored at full detail for the whole retention. There are no lower-resolution tiers for older data, so a
long retention needs disk space in proportion to its length.

## Sizing

Whole-host profiling of one development machine (16 CPUs, a desktop workload and containers, 20 samples per second for
each CPU) stored about 100 MB per day while the machine was busy. The default 1GB then holds about one week. The volume
depends on the number of CPUs that are busy, the sampling frequency and the variety of the call stacks, so measure
your own nodes: run the sender for a day, measure `du -sh` on `<base_dir>/profiles/index/`, and set `max_total_size`
for the retention you want.

## Offloading to object storage

Profiles use the same `remote_storage` settings as logs and traces: one object storage backend, and one download cache
at `<base_dir>/remote-read`, bounded by `remote_storage.read_cache_max_size` and shared by the three signals. Setup,
credentials and the download cache are described in
[Log Storage and Retention](/docs/logs/log-storage-and-retention.md#offloading-to-object-storage).

Reading profiles back from object storage has these limits:

- A query that needs more offloaded data than the download cache holds fails with a message to narrow the time range
  or raise `remote_storage.read_cache_max_size`.
- The list of stored profile types and the filter suggestions do not download offloaded files. They report each
  offloaded file they select as `remote_unavailable`.

Offloading of profiles is wired like the offloading of traces. It has not been validated in a real run yet.

## Monitor ingestion

| What to watch | Chart | What it means |
|:--------------|:------|:--------------|
| Samples received | `netdata.otel.profile_samples`, dimension `accepted` | The samples that the plugin stores |
| Samples rejected | `netdata.otel.profile_samples`, dimension `rejected` | See the rejection rules above. Check the clock of the sender. |
| Samples not stored | `netdata.otel.profile_samples`, dimension `failed` | The disk is full, or a write to it failed |
| Disk use | `netdata.otel.index_size` and `netdata.otel.index_files`, dimension `profiles` | The indexed files that the retention limits count |

## Viewing profiles and where the data goes

Stored profiles are explored in the [Profiles view](/docs/opentelemetry/profiles-view.md), which queries the
`otel-profiles` Function of the Agent. As with traces, viewing profiles requires a signed-in Netdata Cloud user of the
Agent's Space with permission to view sensitive data, and a paid plan or an active trial. The Agent receives and stores
profiles on all plans.

Profile data is not stored in Netdata Cloud. It leaves the node only as the answer to a query of a permitted user,
through Netdata Cloud to the browser, and to the object storage that you configure. The plugin does not forward
profiles to another Agent: a Netdata Parent holds profiles only when senders send to its own OTLP endpoint.

## Limitations

- A query reads the profiles of one node. Profiles of several nodes are not merged.
- Profiles have no lower-resolution tiers for long retention.
- Function names come from the sender. The receiver has no symbol files and resolves nothing.
- Line numbers are not stored. Source files are stored only when the sender names them.
- Samples stored before the node stored source files have none. For a function with a source file, the older and
  the newer samples count as two functions in one view.
- A filter on a trace ID or a span ID compares every sample of the time range, because the files have no index of
  these IDs. It finds samples only when the sender links samples to spans. `ebpf-profiler.plugin` does this only for
  processes whose instrumentation exposes its trace context to the profiler; this was tested with synthetic data only.
- A negative filter (`!=`, `!~`) matches only the samples that have the field.
- Retention and offloading of profiles, hosts with many CPUs, several tenants, and senders other than
  `ebpf-profiler.plugin` have not been validated yet.

## Where to next

- [Whole-Host Profiling with eBPF](/docs/opentelemetry/whole-host-profiling.md) — the built-in sender.
- [Profiles View](/docs/opentelemetry/profiles-view.md) — flame graph, top functions, comparison.
- [`otel-profiles` Function Reference](/docs/opentelemetry/otel-profiles-function.md) — query profiles through the API.
- [OpenTelemetry plugin reference](/src/crates/otel-plugin/README.md) — every `otel.yaml` option.
