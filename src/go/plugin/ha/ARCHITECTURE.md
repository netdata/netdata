# High availability plugin internals

`ha.plugin` coordinates high availability groups on a Netdata Agent: each group decides which of its members holds
the active role. It is experimental. Source builds include it only with `ENABLE_PLUGIN_HA` (installer:
`--enable-plugin-ha`); default builds and packages do not ship it, and it has no integration page.

Today a group has one member, the local Agent, which takes the active role whenever the group starts. There is no
peer networking: the plugin opens no listener and makes no network connection.

**Path convention.** Code paths are relative to `src/go/plugin/ha/`, except paths starting with `cmd/`, which are
relative to `src/go/`.

## Process layout

| Part | Owns |
|---|---|
| `cmd/haplugin` | The process: resolves the state directory, this Agent's identity, and runs the shared Go plugin framework |
| `ha.go` | Composition: one status registry shared by the `group` module and the status Function |
| `collector/group` | The `group` module: one job is one group; its runtime, state file and charts |
| `internal/status` | The status registry: what each running group publishes for the Function |
| `statusfunc` | The `ha-status` process Function |
| `config/` | Stock `config/ha.conf` (module toggles) and `config/ha/group.conf` (no group by default) |

The registry belongs to the process, not to a job: `ha.New` creates it once and hands it to every group job and to
the Function. A job publishes its rows while its runtime runs and withdraws them when the runtime stops. A
replacement runtime publishes under a new token, so its predecessor's late withdrawal cannot remove the
replacement's rows.

The status Function is a process Function provider, so the plugin runs, and answers it, with no group configured.

## Identity

- Member ID: the Agent's machine GUID (`registry/netdata.public.unique.id` under the library directory), read
  through `pluginconfig.RegistryUniqueID`. A missing ID fails group configuration permanently, because a member
  without an identity cannot take part in a group.
- Member name: `NETDATA_HOSTNAME`, which the Agent exports to its plugins; the system host name when the plugin runs
  outside the Agent. The name is display only.
- Group name: the job name, limited to lowercase letters, digits, `_` and `-`, starting with a letter or digit, at
  most 64 characters, and not a Windows device name (`con`, `nul`, `com1`, ...), because it also names the group's
  state file. Lowercase keeps two groups from sharing a file on case-insensitive file systems.

## Group lifecycle

- `Init` and `Check` validate configuration only. They run for DynCfg `test` and for a replacement candidate while
  the incumbent runtime is live, so they never read or write the state directory.
- `Run` takes over: it reads the group's state file, increments the takeover epoch, writes it durably, and only then
  publishes the active role and signals readiness. Any state failure returns before readiness; the framework reports
  the job as failed and retries per `autodetection_retry`.
- `Run` then waits for cancellation and returns nil. Stop, disable, update, restart and removal all cancel it.
- `Collect` reports the role and epoch held by the running runtime; before the runtime holds a role, and after `Run`
  returns, it fails, so no sample is written.

A configuration update or restart replaces the runtime: the old one stops, then the new one takes over with the next
epoch. Under an Agent the gap between the old runtime's stop and the new takeover was about 100 ms.

## Takeover epoch and state

- File: `<state directory>/ha/<group>.json`, where the state directory is `pluginconfig.StateDir()` (the Agent's
  library directory). Content: `{"takeover_epoch":N}` and a newline.
- Rule: a takeover's epoch is the highest epoch seen plus one; a missing file counts as zero. The epoch only grows,
  across plugin restarts, configuration updates and re-adding a removed group, so it orders takeovers in time.
- Durability: the file is replaced atomically and its directory synced (`pkg/safefile`) before the group signals
  readiness; every takeover also syncs the state directory's parent, so its entry is durable too. On Windows
  `safefile` neither syncs directories nor guarantees an atomic rename, so a crash there can lose the latest takeover.
- Trust: a symbolic link as the file or as its directory, content other than exactly what the plugin writes (a
  positive epoch in the form above; even valid JSON with a duplicate or case-variant key is refused), or an epoch at
  its maximum fails the takeover. Nothing is written through a link.
- Removing a group keeps its file, so a group re-added later continues its epoch.

## Operator surface

Options: only the framework's `update_every` and `autodetection_retry`; the job name is the group name.

| Chart context | Dimensions | Units | Meaning |
|---|---|---|---|
| `ha.role` | `active`, `pending`, `standby` | state | The local member's role; exactly one dimension is 1 |
| `ha.takeover_epoch` | `epoch` | epoch | The epoch of the local member's latest takeover |

`ha-status` returns one row per member of every running group: `Group`, `Member`, `Member ID` (hidden), `Role`,
`Takeover Epoch`, `Time In Role` and `Role Since` (hidden), keyed by `Key` (`<group>/<member ID>`, hidden). A group
whose runtime is not running is not listed.

## Cost

Measured with the framework's runtime charts on, as under the Agent:

- No group: about 20 MB RSS and 0.03 s of CPU per minute; the process emits only the framework's 25 process-level
  runtime charts.
- One group under an Agent: about 25 MB RSS and 0.24 s of CPU per minute. Per group the plugin adds its two charts
  plus the framework's per-job collection status, duration and chart-engine charts (about 50 in all), one state file
  read and one durable write per takeover, and a mutex-guarded read of the held role per collection.

## Tests

- `collector/group`: configuration, takeover and epoch persistence, untrusted state, cancellation, collection.
- `internal/status`: registry ordering, replacement tokens and row copies.
- `cmd/haplugin`: the whole plugin over the plugins.d wire, as the Agent drives it: DynCfg add, enable, update,
  restart, disable, remove and test with groups from files and DynCfg side by side; epochs across a plugin restart;
  the plugin staying up with no group; the Function response checked against `src/plugins.d/FUNCTION_UI_SCHEMA.json`.
