# High availability plugin internals

`ha.plugin` coordinates high availability groups on a Netdata Agent: the members of a group find each other, detect
failure and agree on which member holds the active role. It is experimental. Source builds include it only with
`ENABLE_PLUGIN_HA` (installer: `--enable-plugin-ha`); default builds and packages do not ship it, and it has no
integration page.

A group without a `listen` address has one member, the local Agent, and opens no socket. A group with one runs a
peer listener (UDP and TCP on one port) over `hashicorp/memberlist`, encrypted and authenticated with the group's
key. The decision core (`internal/decision`, see its `ARCHITECTURE.md`) decides the role from what the member sees.

**Path convention.** Code paths are relative to `src/go/plugin/ha/`, except paths starting with `cmd/`, which are
relative to `src/go/`.

## Process layout

| Part | Owns |
|---|---|
| `cmd/haplugin` | The process: resolves the state directory, this Agent's identity, and runs the shared Go plugin framework |
| `ha.go` | Composition: the process registries shared by the `group` module and the Functions |
| `collector/group` | The `group` module: one job is one group; its runtime, state file, options and charts |
| `internal/decision` | The policy: role, takeover epoch and unit ownership from what a member sees |
| `internal/peer` | Peer membership over memberlist: wire codec, failure detection, joins and rejoins |
| `internal/status` | The status registry: what each running group publishes, and its promotion hook |
| `statusfunc` | The `ha-status` process Function |
| `takeoverfunc` | The `ha-takeover` process Function |
| `config/` | Stock `config/ha.conf` (module toggles) and `config/ha/group.conf` (no group by default) |

`ha.New` creates three registries once per process and hands them to every group job:

- The status registry, also read by both Functions. A job publishes its rows while its runtime runs and withdraws
  them when it stops. A replacement runtime publishes under a new token, so its predecessor's late update or
  withdrawal cannot touch the replacement's rows.
- The listener registry: which group holds which port. Two groups never share a port, on any address.
- The hand-off registry: the decision state a stopped runtime leaves for the next runtime of the same group
  (carry-over, below).

The Functions are process Function providers, so the plugin runs, and answers them, with no group configured.

## Identity

- Member ID: the Agent's machine GUID (`registry/netdata.public.unique.id` under the library directory), read
  through `pluginconfig.RegistryUniqueID`. It is the member's memberlist node name. A missing ID fails group
  configuration permanently, because a member without an identity cannot take part in a group. Two Agents with one
  ID (a cloned machine) are logged as a conflict; only one of them is admitted.
- Member name: `NETDATA_HOSTNAME`, which the Agent exports to its plugins; the system host name when the plugin runs
  outside the Agent. The name is display only.
- Group name: the job name, limited to lowercase letters, digits, `_` and `-`, starting with a letter or digit, at
  most 64 characters, and not a Windows device name (`con`, `nul`, `com1`, ...), because it also names the group's
  state file. Lowercase keeps two groups from sharing a file on case-insensitive file systems. It is part of every
  peer message (below), so members of different groups never mix.

## Group lifecycle

- `Init` and `Check` validate configuration only: names, options, key format, timing bounds, and whether another
  group holds the listen port. They run for DynCfg `test` and for a replacement candidate while the incumbent runtime
  is live, so they never open a socket or touch the state directory.
- `Run` claims the port, reads the group's state file, and starts the decision core: resumed from the hand-off
  registry when the previous runtime of the group stopped within the carry-over lifetime, `pending` otherwise. A
  group without a listener promotes itself at once. `Run` makes the first decision, persisting a new epoch first,
  publishes the group, opens the listener, publishes again with the listener's status and advertised address, and
  only then signals readiness.
- `Run` then evaluates the core on every view change, at the core's next deadline and on a takeover request; a new
  takeover epoch is written durably before it is advertised or reported.
- A listener that cannot be opened (for example the port is taken by another process) does not end `Run`: the
  member decides alone, its status shows the error, and it retries once per failure timeout. `Run` returns early only
  when the state cannot be trusted or written; the framework reports the job as failed and retries per
  `autodetection_retry`.
- On stop (stop, disable, update, restart, removal, plugin shutdown), `Run` leaves the core's state in the hand-off
  registry, sends the group a leaving notice and leaves it (bounded to one second), closes the listener and releases
  the port.
- `Collect` reports what the running runtime holds; before its first decision and after `Run` returns it fails, so
  no sample is written.

### Carry-over across a replacement

A configuration update, a DynCfg restart, a disable then enable or a rotated secret replaces the runtime in the same
process. Without carry-over the active member would start `pending` and stop its units for a hold-down.

- The stopping runtime first withdraws the group from `ha-status` and `ha-takeover`, then leaves a snapshot of its
  decision state (state, epochs, claims, leases) and the time it took its role, keyed by group and member ID. The
  next runtime of that group takes it, if its epoch is the persisted one.
- Within the carry-over lifetime, half the shorter of the two runtimes' hold-downs after the stop, the new runtime
  resumes: an active member stays active with the same epoch, and `Time In Role` continues; a `pending` member waits
  a full hold-down again, as it has not seen any peer yet. Later it starts `pending`, with its epochs.
- Margin: peers start their hold-down no earlier than they see the member leave, so with equal hold-downs a resumed
  member has at least half a hold-down to rejoin and advertise before any peer can take over. Members of a group
  SHOULD use the same `hold_down`. A replacement that takes longer starts `pending` and turns `standby` under the
  member that took over; it does not fight it.
- A process start (plugin restart, Agent restart) finds the registry empty and always starts `pending`.

## Takeover epoch and state

- File: `<state directory>/ha/<group>.json`, where the state directory is `pluginconfig.StateDir()` (the Agent's
  library directory). Content: `{"takeover_epoch":N}` and a newline: the epoch of the member's latest takeover.
- Rule: the decision core takes over with one more than the highest epoch it has seen, its own and every peer's; a
  missing file counts as zero. The written epoch only grows: an epoch that does not, for example one that wrapped past
  the maximum, fails the runtime instead of being written.
- Durability: the file is replaced atomically and its directory synced (`pkg/safefile`) before the epoch is
  advertised or reported; every write also syncs the state directory's parent, so its entry is durable too. On
  Windows `safefile` neither syncs directories nor guarantees an atomic rename, so a crash there can lose the latest
  takeover.
- Trust: a symbolic link as the file or as its directory, or content other than exactly what the plugin writes (a
  positive epoch in the form above; even valid JSON with a duplicate or case-variant key is refused) fails the
  runtime. Nothing is written through a link.
- Removing a group keeps its file, so a group re-added later continues its epoch.

## Peer networking

### Transport and wire

- One memberlist instance per group, bound to `listen` (UDP for probes and gossip, TCP for state exchange and joins).
  memberlist is `hashicorp/memberlist` v0.7.0 (MPL-2.0).
- Host firewall: every member needs its `listen` port open inbound, UDP and TCP, to the other members. A member
  whose port is closed may not be reached; with the port closed on every member, no member joins another, each shows
  its configured peers as failed, and each takes the active role. The Windows installer adds no firewall rule, so on
  Windows the port has to be opened by hand.
- Metadata, gossiped with every alive message (at most 278 bytes, under memberlist's 512): format version, state,
  takeover epoch, size and digest of the unit list, and the host name.
- Unit list, sent by state exchange (on join and push/pull every 30 s) and by a reliable message when it changes or a
  member becomes alive: member ID and, per unit, its ID (1 to 255 bytes) and a collecting bit. A list holds at most
  10,000 units, the design target of units per group, so decoding and evaluating a peer's list stays proportional to
  it; the longest such list takes about 2.6 MB, under memberlist's 20 MB limit. Units stay empty until the ownership
  service exists.
- Leaving notice, sent best effort right before a graceful leave. memberlist reports a leave and a failure alike, so
  this notice is what shows the member as `left`; if it is lost, peers show it `failed`.
- Decoding is strict: another version or kind, an unknown state or flag, a malformed or oversized string, units out
  of order or repeated, a count the message cannot hold (checked before allocating) and trailing bytes are refused.
  A member whose ID or metadata does not decode is not admitted. The decoders are fuzzed (`FuzzDecodeMeta`,
  `FuzzDecodeUnitList`).

### Security

- The key is the base64 encoding of 32 bytes (AES-256-GCM, memberlist's keyring). Every packet and stream is
  encrypted and authenticated, and memberlist is set to verify both directions.
- The label `netdata-ha:<group>` is authenticated with every message (GCM additional data), so traffic of another
  group or another key fails authentication and is discarded.
- Trust boundary: holding the key under the group's label. A key holder not in a member's `peers` list can still join
  through another member; the status shows every member.
- A key holder is trusted with the group's role. It can advertise any state and epoch, and messages are not bound to
  their sender, so it can also replace another member's unit list or mark it as leaving. One consequence outlives
  it: by advertising an epoch at or one below the maximum it makes the next takeover exhaust the epoch, and the group
  job of every member that would take over fails with "takeover epoch is exhausted". Recovery: stop the group on
  every member, remove its state files (`ha/<group>.json`), rotate the key, and start the group again.
- The key never appears in logs, errors or Function output. A secret reference in `key` (`${store:...}`,
  `${file:...}`, `${env:...}`) is resolved by the framework before `Init`; DynCfg `get` returns the reference, not
  the key. A key typed literally is stored and returned as typed, so the docs recommend a reference.
- memberlist's own log lines go through the plugin logger: warnings and errors rate limited to one per message kind
  per minute, everything else at debug.
- With a secret reference anywhere in a group's configuration, the framework replaces every line the group logs with
  "collector lifecycle failed; resolved configuration details redacted". Only the role-change line ("group <name>:
  member <member> is <role> with takeover epoch <n>") carries a public message and stays as written: the group name is
  the job name, which cannot hold a reference (`:` is rejected), the member name is the Agent's host name, and the role
  and epoch are code values. Lines with addresses or raw errors, such as "listening on", stay redacted; the listener
  status and every member's state are in `ha-status`.
- No listener without `listen`, and no default port.

### Timing

For a group of n configured members (`peers` plus this member, at least 2), `failure_timeout` is a real bound: this
member declares a silent member failed within it, for every group size.

- memberlist probes one other member per probe interval, in rounds over a shuffled list, so it starts probing a
  member that fell silent within w probe intervals: w = 2n-3, and 2n-2 in groups of two and three. A probe attempt
  gives up after n checks, counting the reshuffle and each skip of this member's own entry; in groups that small
  they can all fall in one interval, which then probes nobody. The probe fails within one more.
- The suspicion lasts 4 x max(1, log10 n) probe intervals, with no extension (maximum suspicion multiplier 1) and no
  slowdown of a degraded member (maximum awareness multiplier 1).
- Probe interval = `failure_timeout` / (w + 1 + 4 x max(1, log10 n)); probe timeout = half of it; gossip interval =
  a quarter of it, at most 200 ms. With the defaults: 714 ms for two members, 556 ms for three, 500 ms for four.
- Members that join without being listed in `peers` make the group larger than configured, and the bound longer.
- A member shows `alive` until it is declared failed: memberlist has no suspect event, and reading its internal node
  state is a data race, so there is no intermediate state.
- Rejoin: every configured peer that is not an alive member is joined at start and then once per failure timeout,
  so a partition heals within about one failure timeout after the network does. A host name is looked up with a
  timeout of one failure timeout, and every address it resolves to, other than this member's own and alive members',
  is joined at once, so one name may list the whole group and a round lasts at most three failure timeouts (lookup,
  connection, state exchange). Entries that name one address in any spelling (any form of
  an IP literal, a host name in any letter case) are one peer.
- Failover bound: a failed active member is replaced within `failure_timeout + hold_down` plus one exchange of
  advertisements and the write of the new takeover epoch (15 s and a little with the defaults); a graceful stop within
  `hold_down` plus that write.
- The epoch write is durable: a member that takes over reports itself active only after the state file is written and
  synced. On Windows Server with real-time antivirus scanning, a program repeating the plugin's state-file write
  measured 380 writes at 4 to 551 ms, with medians of 11 to 19 ms per host and run; in 14 timed takeovers the write and
  the decision step added 12 to 191 ms.

## Operator surface

| Option | Default | Bounds | Meaning |
|---|---|---|---|
| `listen` | empty | IP literal and port (decimal, no leading zero) | The group's listener, UDP and TCP. Empty: no network, a group of one. |
| `advertise` | empty | IP literal and port | The address peers use to reach this member, when it differs from `listen`. A wildcard `listen` with no `advertise` advertises one of the host's private addresses (memberlist accepts any forwardable RFC 6890 special-purpose address, such as RFC 1918 and 100.64.0.0/10); on a host with only public addresses the listener fails ("no private IP address found") until `advertise` is set. |
| `peers` | empty | `host` or `host:port`; port defaults to the `listen` port | Members to join and rejoin. This member's own address is skipped, so every member can carry one list. Each entry names the address the member advertises, as the `Address` column of that member's own `ha-status` row shows it (its `advertise`; else its `listen` address or, with a wildcard `listen`, the address memberlist chose); an entry that resolves only to another address of a running member matches no known member, so it is shown as an extra `failed` row and joined again every `failure_timeout`. Requires `listen`. |
| `key` | empty | base64 of 32 bytes | The group key. Required with `listen`. |
| `hold_down` | 10 s | 2 s to 10 min | How long no active member must be visible before this member takes over; while a higher-ranked member also waits to take over, up to twice as long. |
| `failure_timeout` | 5 s | 2 s to 60 s | Bound on declaring a silent member failed. |

The framework's `update_every` and `autodetection_retry` apply as for any module; the job name is the group name.

| Chart context | Dimensions | Units | Meaning |
|---|---|---|---|
| `ha.role` | `active`, `pending`, `standby` | state | The local member's role; exactly one dimension is 1 |
| `ha.takeover_epoch` | `epoch` | epoch | The epoch of the local member's latest takeover |
| `ha.members` | `alive`, `failed`, `left` | members | Members as this member sees them, itself included; configured peers that match no known member count as `failed` |
| `ha.active_members` | `active` | members | Active members this member sees, itself included: 0 none, 1 normal, 2 or more a split |

`ha-status` returns one row per member of every running group as the local member sees it: itself, every peer
memberlist knows, and every configured peer that matches no known member (never reached, forgotten after it
departed, or named by an address the member does not advertise). memberlist keeps a member that failed or left for 30 s; at the first rejoin round after that (at most three
`failure_timeout`s later), a configured peer is shown by its address as `failed` and
any other member is dropped, so `ha.members` stops counting a
decommissioned member that nobody configured. Columns: `Key` (hidden: `<group>/<member ID>`, or
`<group>/<address>` for a configured peer that matches no known member), `Group`, `Member`, `Member ID` (hidden), `Address` (for the local
member, the address it advertises: with a wildcard `listen` and no `advertise`, the address memberlist chose),
`Local`,
`Membership` (`alive`, `failed`, `left`), `Role` (as advertised; empty unless alive), `Takeover Epoch`,
`Time In Role`, `Role Since` (hidden) and `Status` (local row: `no listener`, `listening` or the listener error). A
split shows as two `active` rows. A group whose runtime is not running is not listed.

`ha-takeover group:<name>` makes this Agent's member the active member of a running group (handover): it takes over
with an epoch above every epoch it has seen, and the previous active member steps down when it sees it; both collect
until then. It requires the admin access mask (`0x7b`, permission to edit the Agent's configuration). An info request
or a call without `group` changes nothing and lists the running groups; a non-admin call, an empty or unknown group
changes nothing and fails.

## Cost

Measured with the framework's runtime charts on, as under the Agent, for groups without a listener:

- No group: about 20 MB RSS and 0.03 s of CPU per minute; the process emits only the framework's 25 process-level
  runtime charts.
- One group under an Agent: about 25 MB RSS and 0.24 s of CPU per minute. Per group the plugin adds its four charts
  plus the framework's per-job collection status, duration and chart-engine charts, one state file read per start and
  one durable write per takeover.

A group with a listener adds memberlist: per member one probe per probe interval and gossip to up to three members
per gossip interval, small UDP packets, plus a TCP push/pull every 30 s. Measured under Agents in separate containers,
one member each, in a group of five with the default timings (probe interval about 417 ms): about 24 to 26 MB RSS and
0.4 s of CPU per minute per member.

## Tests

- `internal/peer`: codec round trips, rejections, the largest unit list and the unit limit, fuzz targets; loopback groups of 2 to 4 with
  a fault-injecting transport (`peertest`): formation, advertisement exchange, failure within the timeout, graceful
  leave and rejoin, a member of four isolated (both sides checked against the bound) and healed, another key or group
  refused with the key absent from logs; departed members forgotten after the retention.
- `collector/group`: options and their validation, takeover and epoch persistence, untrusted state, cancellation,
  collection, carry-over within and after its lifetime; loopback groups of 2 and 3 electing one active member,
  failover and heal without flapping, graceful hand-over, a replacement keeping the role and an expired one not
  fighting, a takeover.
- `internal/status`: registry ordering, replacement tokens, row copies, updates and promotions.
- `cmd/haplugin`: the whole plugin over the plugins.d wire, as the Agent drives it: DynCfg add, enable, update,
  restart, disable, remove and test with groups from files and DynCfg side by side; epochs across a plugin restart;
  the plugin staying up with no group; a key given as a secret reference staying a reference in DynCfg `get` and
  never reaching the wire; role changes logged as written with the key as a reference or literal, and the key in
  neither the log nor the wire; every `ha-takeover` refusal; both Functions checked against
  `src/plugins.d/FUNCTION_UI_SCHEMA.json`.
