# High availability plugin internals

`ha.plugin` coordinates high availability groups on a Netdata Agent: the members of a group find each other, detect
failure and agree on which member holds the active role. It is experimental. Source builds include it only with
`ENABLE_PLUGIN_HA` (installer: `--enable-plugin-ha`); default builds and packages do not ship it, and it has no
integration page.

A group without a `listen` address has one member, the local Agent, and opens no socket. A group with one runs a
peer listener (UDP and TCP on one port) over `hashicorp/memberlist`, encrypted and authenticated with the group's
key. The decision core (`internal/decision`, see its `ARCHITECTURE.md`) decides the role and the owner of every unit
from what the member sees. The ownership service (`internal/ownersvc`) serves the collection-ownership contract
(`pkg/ownership`, see its `ARCHITECTURE.md`) to the Agent's collection plugins: it holds their leases on units and
answers each unit with its group's decision.

**Path convention.** Code paths are relative to `src/go/plugin/ha/`, except paths starting with `cmd/`, which are
relative to `src/go/`.

## Contents

**Orientation**: [Short version](#short-version) | [The big picture](#the-big-picture)

**Journeys**: [A group starts and stops](#a-group-starts-and-stops) | [A runtime is replaced](#a-runtime-is-replaced) |
[A plugin asks who collects a unit](#a-plugin-asks-who-collects-a-unit) | [An operator
intervenes](#an-operator-intervenes)

**State and layout**: [Takeover epoch and state](#takeover-epoch-and-state) | [Package map](#package-map)

**Contracts**: [Identity](#identity) | [Peer networking](#peer-networking) | [Size limit](#size-limit) |
[Configuration and outputs](#configuration-and-outputs)

**Reference**: [Cost](#cost) | [Tests](#tests)

## Short version

- One job of the `group` module is one group. Its runtime connects this Agent's member to its peers, asks the
  decision core for its role and for the owner of every unit, and publishes the result.
- Collection plugins ask the ownership service whether to collect each unit they coordinate; the service holds their
  leases and answers from the decision of the unit's group.
- A member takes over with a takeover epoch above every epoch it has seen, written durably before anyone hears of it.
- Operators see every group in `ha-status` and steer this Agent's member with `ha-takeover`, `ha-standby` and
  `ha-resume`.

## The big picture

```mermaid
flowchart LR
    Consumers("Collection plugins<br/>ownership consumers")
    Endpoint("collection-ownership<br/>endpoint")
    Service("internal/ownersvc<br/>leases, routing, answers")
    Runtime("collector/group<br/>one runtime per group")
    Core("internal/decision<br/>role, epoch, owners")
    Peers("internal/peer<br/>memberlist, other members")
    StateFile("ha/&lt;group&gt;.json<br/>takeover epoch, hold")
    Registry("internal/status<br/>rows, control hook")
    Functions("statusfunc, controlfunc<br/>ha-status, operator Functions")
    Charts("charts and alerts")

    Consumers --> Endpoint --> Service
    Service -- "units" --> Runtime
    Runtime -- "answers" --> Service
    Runtime <--> Core
    Runtime <--> Peers
    Runtime --> StateFile
    Runtime --> Registry --> Functions
    Functions -- "operator requests" --> Registry
    Registry -- "control hook" --> Runtime
    Runtime --> Charts

    classDef input fill:#dbeafe,stroke:#2563eb,color:#0b1021;
    classDef core fill:#fef3c7,stroke:#d97706,color:#0b1021;
    classDef store fill:#dcfce7,stroke:#16a34a,color:#0b1021;
    classDef reader fill:#f3e8ff,stroke:#9333ea,color:#0b1021;
    class Consumers,Endpoint,Peers input;
    class Service,Runtime,Core core;
    class StateFile,Registry store;
    class Functions,Charts reader;
```

- Every evaluation runs in the group's runtime, one at a time: it reads the units, asks the core, persists the epoch
  when it changed, advertises to the peers, answers the consumers, then publishes the status rows and the charts'
  report.
- Operator requests reach the runtime through the status registry's control hook and are served between evaluations.

## Journeys

### A group starts and stops

- `Init` validates configuration only: names, options, key format, timing bounds, and whether another group holds the
  listen port. `Check` detects nothing, as a group has no remote source. Both run for DynCfg `test` and for a
  replacement candidate while the incumbent runtime is live, so they never open a socket or touch the state directory.
- `Run` claims the port, reads the group's state file, and starts the decision core: continued from the carry-over
  registry when the previous runtime of the group stopped within the carry-over lifetime, `pending` otherwise. The state
  file's forced standby is applied before the first decision, whatever the previous runtime left. A group without a
  listener promotes itself at once, unless it is held. `Run` registers with the ownership service, makes the first
  decision from the units the service holds, persisting a new epoch first, opens the listener, publishes again with the
  listener's status and advertised address, and only then signals readiness.
- `Run` then evaluates the core on every view change, at the core's next deadline, on an operator request, when the
  local unit list changes and when a local lease ends; a new takeover epoch is written durably before it is
  advertised, reported or answered. Operator requests are served one at a time between evaluations.
- A listener that cannot be opened (for example the port is taken by another process) does not end `Run`: the member
  decides alone, its status shows the error, and it retries once per failure timeout. `Run` returns early only on a
  setup failure (the listen port is used by another group of the plugin, or listen or peer settings that do not
  validate), when the state cannot be trusted or when a takeover cannot be written; the framework reports the job as
  failed and retries per `autodetection_retry`.
- On stop (stop, disable, update, restart, removal, plugin shutdown), `Run` first withdraws its registration from the
  ownership service, so the group's local consumers keep their state, then leaves the core's state in the carry-over
  registry, sends the group a leaving notice and leaves it (bounded to one second), closes the listener and releases
  the port.
- `Collect` reports what the running runtime holds; before its first decision and after `Run` returns it fails, so
  no sample is written.

### A runtime is replaced

A configuration update, a DynCfg restart, a disable then enable or a rotated secret replaces the runtime in the same
process. Without carry-over the active member would start `pending` and stop its units for a hold-down.

- The stopping runtime first withdraws its ownership registration, so the group's local consumers keep their state, then
  withdraws the group from `ha-status` and the operator Functions, then leaves a snapshot of its decision state (role,
  epochs, claims) and the time it took its role, keyed by group and member ID. The next runtime of that group takes it,
  if its epoch is the persisted one.
- Within the carry-over lifetime, half the shorter of the two runtimes' hold-downs after the stop, the new runtime
  continues: an active member stays active with the same epoch, and `Time In Role` continues; a `pending` member waits
  a full hold-down again, as it has not seen any peer yet. Later it starts `pending`, with its epochs. In both cases
  the state file decides the forced standby.
- Margin: peers start their hold-down no earlier than they see the member leave, so with equal hold-downs a carried-over
  member has at least half a hold-down to rejoin and advertise before any peer can take over. Members of a group
  SHOULD use the same `hold_down`. A replacement that takes longer starts `pending` and turns `standby` under the
  member that took over; it does not fight it.
- A process start (plugin restart, Agent restart) finds the registry empty and always starts `pending`.

### A plugin asks who collects a unit

A collection plugin reports every coordinated target as a unit (`pkg/ownership`): an identifier, the group, its job
and the node its jobs report into. This member's answer for a unit decides whether the plugin collects it here.

Only jobs follow ownership. A member whose shared jobs wait in `standby` sends nothing to their targets from those
jobs, but two other paths keep running on every member:

- Service discovery: every member runs its pipelines, including SNMP subnet probes at start and at every rescan
  (one probe per address without a cached device). The discovered jobs are shared through `ha` in the pipeline's
  template ([discovered jobs](../framework/ownershipunit/README.md#the-ha-option)) and wait in `standby` like any
  shared job, so a takeover does not wait for a scan.
- Identity acquisition of a shared SNMP-mode vnode ([vnodes](../framework/vnodes/README.md#high-availability)).

#### Endpoint

- One `collection-ownership` endpoint (netipc, `COLLECTION_OWNERSHIP`) per process, in the Agent's run directory: a
  Unix socket, a named pipe on Windows. The run directory is `NETDATA_RUN_DIR` taken verbatim, since Windows pipe
  names hash its string, so plugins and this process name the same pipe. The auth token is derived from the Agent's
  invocation ID; without one the endpoint is not served and plugins collect by their no-answer rule.
- The endpoint opens when the first group runtime registers and stays open until the process exits, so a plugin
  with no group opens nothing, and a removed group's consumers are told so instead of losing their provider. An
  endpoint that cannot be opened is retried every 5 s; the process keeps running.

#### Leases and routing

- A lease is held per consumer, group as spelled, and unit: 30 s, renewed every 5 s, ended at once by a release.
  Leases belong to the service, not to a group's runtime, so a runtime replacement keeps them.
- Routing: an explicit group goes to that group; the empty group to the only running group, or, while none runs, to
  the only one that stopped in the last 30 s. The empty group and the explicit name of the only group are therefore
  one unit, with one lease per spelling.
- The empty group is routed as soon as exactly one group runs, also within the start window, so the usual host with
  one group answers its units at once; answering `PENDING` for the whole window instead would leave every empty-group
  unit uncollected for 30 s at each start. The consequence with several groups configured: until a second group runs,
  a unit sent with an empty group is routed to the first group that started and gets that group's answer; once a
  second group runs it gets `NO_GROUP`, and its consumer collects it and logs an error. The measured replay (below)
  runs 50 groups within about 0.4 s, so this lasts well under one renewal, and the consumer's next renewal gets the
  corrected answer. More than one running group answers `NO_GROUP` at once, also within the window.
- A group that cannot be routed is answered `PENDING` within the start window, 30 s from the process start, and
  `NO_GROUP` after (the consumer then collects and logs an error). A group whose runtime stopped is answered `PENDING`
  for 30 s and keeps its leases, so a configuration change does not turn its consumers to collect; then it is
  `NO_GROUP` and its leases end. Both waits are shorter than the consumer's 60 s no-answer grace.
- The start window stands in for a signal that does not exist: neither the framework nor the Agent says when the
  initial configuration is applied. The Agent replays every saved Dynamic Configuration group as soon as the plugin
  registers the group template (`src/daemon/dyncfg/dyncfg.c`, `dyncfg_send_updates`). Measured with the plugin
  harness (`TestReplayedGroupsStartWithinTheStartWindow`): the template is registered within a few milliseconds of the
  plugin's start, and 5 replayed groups run within about 60 ms, 50 within about 0.4 s. The 30 s leave room for a loaded
  host. Its two failure directions:
  - Too short: a unit of a group that is still loading is answered `NO_GROUP`, so its consumer collects and logs an
    error until the group runs, which can collect it twice meanwhile.
  - Too long: a unit of a group that is not configured on this host is answered `PENDING` for the whole window, so a
    new unit stays uncollected that long (`PENDING` turns off the consumer's 60 s rule); then `NO_GROUP` collects it.
- The units of a group on this member are the units with at least one live lease routed to it. A unit's node is the
  latest one a renewal reported.
- A unit is answered `INVALID_UNIT` and not held when its identifier breaks the contract's grammar or length
  (`ownership.ValidUnitID`; a conforming consumer never sends one) or is not valid UTF-8, and when it is a new unit of
  a group that already holds 10,000 units with live leases. The last two are what the member's peer unit list cannot
  carry, so the member's advertisement always encodes. Its consumer collects the unit and logs an error, as for any
  unit coordination does not cover; for the limit the service also logs a warning naming the group, at most once a
  minute.

#### Decision and answers

- Before every evaluation the runtime reads its units, expiring ended leases, and gives their identifiers to the
  decision core. It advertises them to its peers with their nodes, then publishes its answers to the service.
- Answers per unit, the same for every local consumer: `OWNED` when this member owns the unit, `STANDBY` when
  another member does, `PENDING` when no owner is decided. On a member that is not held, no owner happens only while
  no active member is visible.
- A member in forced standby answers `STANDBY` for every local unit, a new one and one only it has included, so its
  consumers stop at their next renewal. Its peers do not see its units; a unit only it has has no owner.
- The runtime keeps in memory since when each unit has had no owner in its decisions: from the first decision that
  leaves it without one until a decision gives it an owner or no longer lists it. A new runtime (a job restart, a
  plugin or Agent restart) does not take these times over, even when it continues the role of the runtime it replaces:
  it counts from its own first decision.
  - A unit counts as without an owner past a normal election (`ha.unit_issues`, `no_owner_overdue`) once that time
    exceeds twice `hold_down` plus `failure_timeout`, 25 s at the defaults; the count is taken at each collection.
    The bound assumes every member of the group uses the same `hold_down` and `failure_timeout`.
  - A member that is not held and sees no active member takes over by its own timer within twice the hold-down, and
    from then on every unit it or a visible peer has gets an owner, except a unit only held members have.
  - A held member waits for its peers' election instead. A peer can declare a failed active member failed later
    than this member, by less than the failure timeout, then takes over by its own timer within twice the hold-down,
    and its takeover reaches this member after the epoch write and one exchange of advertisements. Twice the
    hold-down covers the peer's election; the failure timeout covers its later detection, the write and the exchange.
- A hold takes effect only while the group's runtime runs: a coordinator that is down leaves its consumers on their
  last answer, and a group that is disabled or removed is answered `PENDING` for 30 s after it stops, then `NO_GROUP`,
  so its consumers collect. Nothing fences a member.
- Start-up rule: a member that starts tells its consumers to keep their state for units nobody owns yet, instead of
  telling them to stop, and starts nothing new until it sees an active member or takes over. From then its units are
  decided as on any member: a unit only it has, which the active member lacks, is its own. A quick restart of the active
  member's coordinator therefore stops nothing: it takes the role back after the hold-down and answers `OWNED` again.
  After a restart long enough for a peer to take over, its consumers stand by as soon as it sees the active peer.
  - Until then both members collect the unit: the peer takes over once no active member has been visible for the
    hold-down, and the consumers of the stopped coordinator keep their last decision ([without an
    answer](../../pkg/ownership/ARCHITECTURE.md#without-an-answer)). A coordinator back before a peer takes over causes
    no takeover.
- The collecting flag a consumer reports is not used: a member claims only units its own decisions gave it, so a
  restarted coordinator claims nothing its consumers collect.
- A renewal that adds or removes a unit, or changes its node, wakes the runtime and waits up to 1 s for its
  decision, so a new unit is answered at once. Other renewals get the latest published answers without waiting; a
  change of owner reaches a consumer at its next renewal.
- A unit added on several members at once, for example by one configuration pushed to all of them, can be owned by
  two of them until each has seen the other's list (decision core, "A unit is added to two members at different
  times"). A member that decides before the active member's list reaches it answers `OWNED`, and its consumer keeps
  collecting until its next renewal, so the unit can be collected twice for up to one renewal interval (5 s) plus the
  list's delivery.
- Units that report into a node another unit also reports into, by the local consumers or any alive peer's list,
  are most likely one target configured under two identities and collected twice. They are counted in
  `ha.unit_issues` and logged once per change. A held member advertises no units and so no nodes: it still reports
  its own units in the count, and its peers stop counting them.
  - Only nodes known from configuration are reported ([ownership
    units](../framework/ownershipunit/README.md#resolution)), so a target configured twice whose node is known only once
    its job collects, for example a WMI host under two addresses, is not detected.

### An operator intervenes

Three operator Functions change this Agent's member of a running group. The group is a required single-select parameter,
`group`: the dashboard draws it as a dropdown named `Target group` (so it is not confused with the `Group` column's
filter) of `None`, the default, followed by the running groups, and sends the choice as `selections.group`; an API
caller names the group directly with `group:<name>` (or a top-level `group` field). Every table response offers the
groups running then, so the list follows groups that start and stop; an error response carries no list.

The dashboard re-sends a table Function's request on every refresh while its time window is live, so a choice is made
to apply once:

- A group's choice ID is the group name, `:` and a token: a MAC, under a key drawn at random when the plugin starts, of
  the Function, the group, the role, epoch, membership and role start time of this Agent's member in the group, and the
  minute it was listed in. It shows nothing about the group and never names one directly.
- Only this member is signed: every request changes only this member, and everything that makes a listed request out
  of date changes it too (an applied request, a step-down after another member's takeover, a hold or resume through
  another request). Peers joining, failing or returning, frequent during the link trouble in which an operator holds a
  member, leave a choice valid.
- A choice applies only while its token matches this member now, in the clock minute it was listed in or the next.
- Re-sent after it applied, a choice changes nothing and answers what it did and when, then how to repeat it:
  `<result>, applied at <UTC time>; choose <group> again to repeat it`. The dashboard re-sends at once, so this is
  usually the first answer an operator reads.
- A chosen request that ended before the group answered (canceled, 499, or timed out, 504) may still have applied.
  Re-sent while the group runs, once its choice no longer matches, it answers `outcome unknown: the request ended at
  <UTC time> before the group answered, so it may have applied; the role shown is current; check ha-status, or choose
  <group> again to repeat it`. While its choice still matches, the request did not change this member, so the re-sent
  request applies it.
- For these answers the handler keeps, in memory, two outcomes per Function and group: the choice ID of the last chosen
  request that the group says changed this member (with its result and time), and that of the last one that ended
  before the group answered (outcome unknown). They are kept apart, so an earlier choice whose request times out after
  a later choice applied does not hide the later one. The group's reply says whether the request changed the member;
  a request that changed nothing records nothing, an outcome is never replaced by a later request of the same choice,
  and a request of a choice kept as applied that ends unknown is not kept. Only the last applied choice is kept: once a
  later choice applies, an earlier one that applied is answered `outcome unknown` if it is also kept as unknown, else
  out of date.
- Every other choice that no longer matches is answered `not applied: this choice is out of date` and asks to choose
  the group again: one listed before this member changed for another reason, before a plugin restart (new key, and the
  applied choices are forgotten), or in a clock minute before the previous one, as when a saved dashboard address
  restores it.
- Both answers show the member's role and epoch now, so a page left open never shows a role that is no longer true.
  The answer of the request that applied shows the role and epoch it left; the runtime publishes them before it
  replies, so `ha-status` shows the same at once.
- The dashboard keeps the chosen ID selected and draws it by the name the answer's group list gives it, or as the raw ID
  when the list lacks it. The answer to a chosen request therefore lists that ID: as the group's entry while it is the
  group's current choice, otherwise as `<group> (applied)`, `<group> (outcome unknown)` or `<group> (out of date)` next
  to the group's fresh entry, so repeating the request is one click on `<group>`. An info request and an API caller's
  answer list the fresh entries only.
- A request that changed nothing (`already ...`, `not in forced standby`) leaves the member as it was, so its choice
  keeps answering the same until the member changes or the choice's window ends (the minute it was listed in and the
  next); after that it is out of date.
- The admin check comes before a choice is read, and an admin can name a group directly anyway: a choice limits the
  dashboard's requests, it grants nothing. An info request, which lists the groups by design, and a request already
  canceled return before the check.
- The group can still change between the check and the request reaching it; the next re-sent request then changes
  nothing.

| Function | Effect | Result |
|---|---|---|
| `ha-takeover` | Handover: the member takes over with an epoch above every epoch it has seen, and the previous active member steps down when it sees it; both collect until then. It ends a forced standby in the same write. | `active` (with `forced standby ended` when it was held); `already active` changes nothing |
| `ha-standby` | Forced standby: the member gives up the active role and every unit, takes no part in the election and is never a unit's candidate, until `ha-resume` or `ha-takeover`. The hold survives restarts. | `forced standby`; `already in forced standby` changes nothing |
| `ha-resume` | Ends a forced standby: the member is `standby` when it sees an active member, otherwise `pending`, waiting the hold-down from now. It never takes the active role at once, and it can win an election under way by its epoch. | `resumed: <role>`; `not in forced standby` changes nothing |

- Each answers once the runtime has saved and made the decision that follows; its table shows the named group's role
  and epoch then, and the other groups' current role. Collection plugins learn the new answer at their next renewal,
  within 5 s by default.
- Access and refusals: the admin access mask (`0x7b`, permission to edit the Agent's configuration) is required. An
  info request, a call without `group` and the `None` choice (ID `:none`, which no job name can be) change nothing
  and list the running groups, so opening a Function in the dashboard changes nothing. The dashboard's own filters in
  the payload, the search term (`query`) and column filters (`selections.<Column>`), are applied by the dashboard and
  ignored here. A non-admin call (403), a `key:value` argument other than `group` (400), another payload field or
  selection (400, the Cloud table's request fields aside), a group name selected without a choice (400), an empty
  group (400) or a group that does not run here (404) changes nothing. A save of `ha-standby` or
  `ha-resume` that fails before the file is replaced answers 500 and changes nothing; one whose directory sync fails
  after it applies and answers that it is not confirmed durable (state file, below). A failed takeover write answers
  500 and ends the group's runtime, the reply saying that a forced standby may have ended. A group that stops first
  answers 503, and a request whose caller gives up first answers 504 or 499, in which case it may still apply (check
  `ha-status`).

#### Partition and operator intervention

- In a partition each side without an active member elects its own, and both collect the units both have (availability
  first). Each side raises `ha_peer_unreachable` for each configured peer it no longer reaches; after the heal,
  `ha.active_members` shows 2 until the advertisements converge, and `ha-status` shows two `active` rows meanwhile.
- To stop one side collecting, run `ha-standby` on its members: they stand by and stay held through the heal and
  through restarts, until `ha-resume` or `ha-takeover`; each of them raises `ha_forced_standby` while held. Holding
  one standby member does not delay a takeover by the others: a held member is never waited for.
- A planned handover runs `ha-takeover` on the target member first. Holding the active member instead leaves the group
  without a collector for the hold-down, until a peer takes over.
- The Functions need admin access through the Agent's Cloud sign-in; a member reachable only over SSH cannot be held,
  resumed or promoted from there.

## Takeover epoch and state

- File: `<state directory>/ha/<group>.json`, where the state directory is `pluginconfig.StateDir()` (the Agent's
  library directory). Content: `{"takeover_epoch":N}` and a newline: the epoch of the member's latest takeover, zero
  when it never took over; while the member is held, `{"takeover_epoch":N,"forced_standby":true}` and a newline.
- Rule: the decision core takes over with one more than the highest epoch it has seen, its own and every peer's; a
  missing file counts as zero. The epoch only grows: a takeover epoch that does not, for example one that wrapped past
  the maximum, fails the runtime instead of being written.
- Writes and their order:
  - Takeover, automatic or `ha-takeover`: the new epoch is written, with no hold, before it is advertised. A takeover
    ends a hold in the same write. A failed write ends the runtime.
  - `ha-standby` and `ha-resume`: the hold or its end is written first, then applied. A failed write that left the file
    as it was changes nothing, and the Function reports the error. A failed directory sync after the file was replaced
    leaves the new state in force, as the file holds it, and the Function reports it as saved but not confirmed
    durable. The member's hold always equals the file's.
- Durability: the file is replaced atomically and its directory synced (`pkg/safefile`) before the epoch is
  advertised or reported; every write also syncs the state directory's parent, so its entry is durable too. On
  Windows `safefile` neither syncs directories nor guarantees an atomic rename, so a crash there can lose the latest
  takeover.
- Trust: a symbolic link as the file or as its directory, or content other than exactly what the plugin writes (the
  forms above; even valid JSON with a duplicate or case-variant key, another key order or `"forced_standby":false` is
  refused) fails the runtime. Nothing is written through a link.
- Removing a group keeps its file, so a group re-added later continues its epoch. The hold is kept too: a group removed
  while held starts held when it is added again, and `ha-resume` then ends the hold.

## Package map

| Part | Owns |
|---|---|
| `cmd/haplugin` | The process: resolves the state directory, this Agent's identity, the run directory and the auth token of the ownership endpoint, and runs the shared Go plugin framework |
| `ha.go` | Composition: the status registry shared by the `group` module and the Functions, and the ownership service |
| `collector/group` | The `group` module: one job is one group; its runtime, state file, options and charts |
| `internal/decision` | The policy: role, takeover epoch and unit ownership from what a member sees |
| `internal/peer` | Peer membership over memberlist: wire codec, failure detection, joins and rejoins |
| `internal/ownersvc` | The ownership service: the local endpoint, the consumers' leases, routing to groups, the published answers |
| `internal/status` | The status registry: what each running group publishes, and its control hook |
| `statusfunc` | The `ha-status` process Function |
| `controlfunc` | The operator Functions `ha-takeover`, `ha-standby` and `ha-resume` |
| `config/` | Stock `config/ha.conf` (module toggles), `config/ha/group.conf` (no group by default) and the stock alerts `config/health.d/ha.conf` |

Once per process, `ha.New` creates the status registry and the ownership service, and the `group` module's `Creator`
creates the listener and carry-over registries. Every group job shares them:

- The status registry, also read by the Functions. A job publishes its rows while its runtime runs and withdraws
  them when it stops. A replacement runtime publishes under a new token, so its predecessor's late update or
  withdrawal cannot touch the replacement's rows.
- The listener registry: which group holds which port. Two groups never share a port, on any address.
- The carry-over registry: the decision state a stopped runtime leaves for the next runtime of the same group
  (carry-over, above).
- The ownership service, also run by the framework as a process service (collection ownership, above). A group's
  runtime registers with it while it runs.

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

## Peer networking

### Transport and wire

- One memberlist instance per group, bound to `listen` (UDP for probes and gossip, TCP for state exchange and joins).
  memberlist is `hashicorp/memberlist` v0.7.0 (MPL-2.0).
- Host firewall: every member needs its `listen` port open inbound, UDP and TCP, to the other members. A member
  whose port is closed may not be reached; with the port closed on every member, no member joins another, each shows
  its configured peers as failed, and each takes the active role. The Windows installer adds no firewall rule, so on
  Windows the port has to be opened by hand.
- Metadata, gossiped with every alive message (at most 266 bytes, under memberlist's 512): format version, role
  (`pending`, `standby`, `active` or `forced_standby`), takeover epoch and the host name. It says nothing about the
  unit list, so a change of units alone sends no alive message.
- Unit list, sent by state exchange (on join and push/pull every 30 s) and by a reliable message when it changes or a
  member becomes alive: member ID and, per unit, its ID (1 to 255 bytes), a collecting bit and, when the local consumers
  reported it, the 16-byte node the unit's jobs report into. A held member's unit list is empty. A list holds at most
  10,000 units, the design target of units per group, so decoding and evaluating a peer's list stays proportional to it;
  the longest such list takes about 2.7 MB, under memberlist's 20 MB limit.
- Leaving notice, sent best effort right before a graceful leave. memberlist reports a leave and a failure alike, so
  this notice is what shows the member as `left`; if it is lost, peers show it `failed`.
- Every member of a group is expected to run the same build.
- Decoding is strict: another version or kind, an unknown role or flag, a malformed or oversized string, units out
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
- A key holder is trusted with the group's role. It can advertise any role and epoch, and messages are not bound to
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
  "collector lifecycle failed; resolved configuration details redacted", except lines that carry a public message.
  These stay as written: the role change ("group <name>: member <member> is <role> with takeover epoch <n>"),
  "group <name>: listening for peers", "group <name>: cannot open the peer listener; ha-status shows the error" and
  "group <name>: advertise: <error>". They hold no configured value: the group name is the job name, which cannot hold
  a reference (`:` is rejected), the member name is the Agent's host name, the role and epoch are code values, and an
  advertise error holds fixed text and counts. The listener error itself holds the bind address, so only `ha-status`
  shows it. Other lines, such as peer lookup failures and memberlist's own messages, stay redacted; every member's
  state is in `ha-status`.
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
- Rejoin: every configured peer that is not an alive member is joined at start and then once per failure timeout, so a
  partition heals within about one failure timeout after the network does. A host name is looked up with a timeout of
  one failure timeout, and every address it resolves to, other than this member's own and alive members', is joined at
  once, so one name may list the whole group and a round lasts at most three failure timeouts (lookup, connection, state
  exchange). Entries that name one address in any spelling (any form of an IP literal, a host name in any letter case)
  are one peer.
- Failover bound: a failed active member is replaced within `failure_timeout + hold_down` plus one exchange of
  advertisements and the write of the new takeover epoch (15 s and a little with the defaults); a graceful stop within
  `hold_down` plus that write.
- The epoch write is durable: a member that takes over reports itself active only after the state file is written and
  synced. On Windows Server with real-time antivirus scanning, a program repeating the plugin's state-file write
  measured 380 writes at 4 to 551 ms, with medians of 11 to 19 ms per host and run; in 14 timed takeovers the write and
  the decision step added 12 to 191 ms.

## Size limit

A group holds at most 10,000 units (the peer unit list's limit; the service refuses more). Measured on a development
machine (dev-machine trend figures, not CI gates):

- The largest list, 10,000 units of 255-byte identifiers with nodes, is 2.73 MB; it reached a peer and was decoded in
  about 0.3 s over the encrypted loopback transport (`TestLargestUnitListExchange`), well within the default failure
  timeout of 5 s. Encoding and decoding take about 3.5 ms each (`BenchmarkLargestUnitListCodec`).
- Evaluating a member of three whose members each have the same 10,000 units takes about 5 ms
  (`BenchmarkEvaluateAtTheUnitLimit`); reading 10,000 units from the service about 2.4 ms and renewing them about
  0.6 ms per renewal interval (`internal/ownersvc` benchmarks).
- A consumer that starts with 10,000 units sends them in several requests, and each one that adds units triggers one
  evaluation and one advertisement of the whole list; that burst happens once per start.
- The `ha-status` units view of a group at the limit, three candidates and a local job per unit, is about 3.9 MB of JSON
  and takes about 10 ms to build and encode (`BenchmarkUnitsViewAtTheUnitLimit`); the Function's UI refreshes it every
  second while open.

## Configuration and outputs

Groups are configured in `ha/group.conf` or through Dynamic Configuration. Their DynCfg IDs are those of any per-job
module (`ha:collector:group`, `ha:collector:group:<name>`), but their path is `/collectors/ha/HighAvailability`, not
`/collectors/ha/Jobs`: groups are not collectors, so the Dynamic Configuration UI shows them in their own sub-tab, High
Availability, instead of under Collectors. `ha.go` names that last part (`Components.DynCfgSection`) and `cmd/haplugin`
passes it to the job manager; the plugin's secret stores keep the shared `SecretStores` section, so a group's `key` can
come from a secret store. Groups report into no virtual node: `Components.DisableVnodes` leaves out the vnode entry (no
`Vnodes` section, `vnodes/` not read), and a group that sets `vnode` is an invalid configuration.

| Option | Default | Bounds | Meaning |
|---|---|---|---|
| `listen` | empty | IP literal and port (decimal, no leading zero) | The group's listener, UDP and TCP. Empty: no network, a group of one. |
| `advertise` | empty | IP literal and port | The address peers use to reach this member, when it differs from `listen`. A wildcard `listen` with no `advertise` advertises one of the host's private addresses (memberlist accepts any forwardable RFC 6890 special-purpose address, such as RFC 1918 and 100.64.0.0/10); on a host with only public addresses the listener fails ("no private IP address found") until `advertise` is set. |
| `peers` | empty | `host` or `host:port`; port defaults to the `listen` port | Members to join and rejoin. This member's own address is skipped, so every member can carry one list. Each entry names the address the member advertises, as the `Address` column of that member's own `ha-status` row shows it (its `advertise`; else its `listen` address or, with a wildcard `listen`, the address memberlist chose); an entry that resolves only to another address of a running member matches no known member, so it is shown as an extra `failed` row and joined again every `failure_timeout`. List each member as its own entry: each entry gets its own `ha.peer_state` instance and alert, and an entry naming several members (a host name with several addresses) shows the least available of their states (`failed`, then `left`, then `alive`), and `ha-status` keeps no name for it. The instance's chart ID is built from the entry with some characters rewritten (`.` becomes `_`), so two entries whose spellings differ only there, such as `lab.m2` and `lab_m2`, share one chart and one alert: spell members' names distinctly. Requires `listen`. |
| `key` | empty | base64 of 32 bytes | The group key. Required with `listen`. |
| `hold_down` | 10 s | 2 s to 10 min | How long no active member must be visible before this member takes over; while a higher-ranked member also waits to take over, up to twice as long. |
| `failure_timeout` | 5 s | 2 s to 60 s | Bound on declaring a silent member failed. |

The framework's `update_every` and `autodetection_retry` apply as for any module; the job name is the group name.

| Chart context | Dimensions | Units | Meaning |
|---|---|---|---|
| `ha.role` | `active`, `pending`, `standby`, `forced_standby` | state | The local member's role; exactly one dimension is 1 |
| `ha.takeover_epoch` | `epoch` | epoch | The epoch of the local member's latest takeover |
| `ha.members` | `alive`, `failed`, `left` | members | Members as this member sees them, itself included; configured peers that match no known member count as `failed` |
| `ha.peer_state` | `alive`, `failed`, `left` | state | One instance per `peers` entry (an address repeated in another spelling counts once), except an entry naming only this member, from its first lookup: the state of the member at that entry, `failed` while it matches no known member; exactly one dimension is 1. Label `peer`: the entry as configured. The chart carries no member name, because a chart label that changes makes the Agent drop and re-create the chart's alerts, ending a raised alert without a clear; `ha-status` shows the names |
| `ha.active_members` | `active` | members | Active members this member sees, itself included: 0 none, 1 normal, 2 or more a split |
| `ha.units` | `owned_here`, `owned_elsewhere`, `no_owner` | units | Units this member or a visible peer has, by owner; on a held member its own units are included, with no owner unless a member that is not held owns them |
| `ha.unit_issues` | `single_candidate`, `shared_node`, `no_owner_overdue` | units | Units only one visible member has (no failover for them); units that report into a node another unit also reports into (the units of held peers are not counted); units that have had no owner for longer than a normal election, twice `hold_down` plus `failure_timeout` |

Stock alerts, in `config/health.d/ha.conf`, installed with the plugin (the `plugin-ha` component) into the stock
health directory. Each template applies per group, evaluates every 10 s, is sent to `sysadmin` and keeps a non-finite
lookup `UNDEFINED`:

| Alert | Severity | Chart | Raised when | Timing at the defaults |
|---|---|---|---|---|
| `ha_peer_unreachable` | warning | `ha.peer_state` | `failed` set in every sample of 30 s | One alert per `peers` entry, named by the entry ("HA group pollers peer lab-m3:7946 unreachable"); `ha-status` shows the name last seen at the entry, if any. About 30 to 40 s after the peer is declared failed; a peer restart under about 30 s is quiet. A lasting graceful departure shows `left` first and raises once the entry matches no known member, about 60 to 90 s later. An entry that matches no member raises it for as long as it stays. When the Agent starts after a stop of 30 s or more, an absent peer raises it at one of the first evaluations rather than after 30 s: the chart still holds samples from before the stop, so the lookup runs over the few taken since the start. A member in no `peers` entry, known only through another member, has no `ha.peer_state` instance and raises nothing (it counts in `ha.members` and shows in `ha-status`): list every member in every member's `peers`. |
| `ha_multiple_active_members` | critical | `ha.active_members` | `active` above 1 for every sample of 10 s | Two active members last until both see each other, one exchange of advertisements after a handover (about one second), so it raises only on advertisements that do not converge, such as members of different builds. |
| `ha_units_without_owner` | critical | `ha.unit_issues` | `no_owner_overdue` above 0 in any sample of 10 s | 25 to 35 s after a unit loses its owner, when no owner appears in that time; elections, failovers and restarts stay quiet at any `hold_down`. A held member raises it as long after the hold for its units that no member outside forced standby has, and for its units that no peer still collects while it sees no active member that long, as when it starts that long before any member that is not held. A restart of the group starts the time again. Cleared 10 to 20 s after the units have an owner again. |
| `ha_forced_standby` | warning | `ha.role` | `forced_standby` set in any sample of 10 s | At the first evaluation after `ha-standby`, within 10 s; cleared 10 to 20 s after `ha-resume` or `ha-takeover`. |

`ha-status` returns one row per member of every running group as the local member sees it: itself, every peer memberlist
knows, and every configured peer that matches no known member (never reached, forgotten after it departed, or named by
an address the member does not advertise). memberlist keeps a member that failed or left for 30 s; at the first rejoin
round after that (at most three `failure_timeout`s later), a configured peer is shown by its entry as `failed`, with the
name last seen there since the group started in `Member` and an empty `Member ID`, and any other member is dropped, so
`ha.members` stops counting a decommissioned member that nobody configured. Columns: `Key` (hidden:
`<group>/<member ID>`, or `<group>/<address>` for a configured peer that matches no known member), `Group`, `Member`,
`Member ID` (hidden), `Address` (for the local member, the address it advertises: with a wildcard `listen` and no
`advertise`, the address memberlist chose), `Local`, `Membership` (`alive`, `failed`, `left`), `Role` (as advertised:
`active`, `pending`, `standby` or `forced_standby`; empty unless alive), `Takeover Epoch`, `Time In Role`, `Role Since`
(hidden) and `Status` (local row: `no listener`, `listening` or the listener error). A split shows as two `active` rows.
A group whose runtime is not running is not listed.

With `view:units` it returns one row per unit this member or a visible peer has, in every running group: `Key` (hidden:
`<group>/<unit>`), `Group`, `Unit`, `Module` and `Job` (one of the local jobs that hold the unit; empty for a unit only
peers have), `Owner` (host name; empty while no owner is decided), `Owner ID` (hidden), `Candidates` (host names of the
visible members that have the unit, members in forced standby excepted), `Candidate IDs` (hidden) and `Candidate Count`.
The default view is `members`. A plugin sends a unit once, with the labels of one of its jobs that hold it: the job with
the smallest key (`<module>_<job>`, or the job name when it is the module's), whatever order the jobs started in, so
members running the same configuration show the same job. The view does not list the unit's other jobs. When several
plugins hold one unit, `Module` and `Job` are those of the latest renewal (of equal renewals, the smaller pair). Peers
do not send labels, so the job of a unit only a peer has is in that peer's own view.


## Cost

Measured with the framework's runtime charts on, as under the Agent, for groups without a listener:

- No group: about 20 MB RSS and 0.03 s of CPU per minute; the process emits only the framework's 25 process-level
  runtime charts.
- One group under an Agent: about 25 MB RSS and 0.24 s of CPU per minute. Per group the plugin adds its six charts
  plus the framework's per-job collection status, duration and chart-engine charts, one state file read per start and
  one durable write per takeover.

A group with a listener adds one `ha.peer_state` chart per `peers` entry, and memberlist: per member one probe per probe
interval and gossip to up to three members per gossip interval, small UDP packets, plus a TCP push/pull every 30 s.
Measured under Agents in separate containers, one member each, in a group of five with the default timings (probe
interval about 417 ms): about 24 to 26 MB RSS and 0.4 s of CPU per minute per member.

## Tests

- `internal/peer`: codec round trips, rejections, the largest unit list and the unit limit, the largest list exchanged
  between two members, fuzz targets; loopback groups of 2 to 4 with a fault-injecting transport (`peertest`):
  formation, advertisement exchange, failure within the timeout, graceful leave and rejoin, a member of four isolated
  (both sides checked against the bound) and healed, another key or group refused with the key absent from logs;
  departed members forgotten after the retention.
- `collector/group`: options and their validation, takeover and epoch persistence, the state file's forms and writes (a
  hold, a takeover ending it, refused and failed writes), untrusted state, cancellation, collection, the time a unit has
  been without an owner and the count past a normal election (a member taking over alone or after deferring to a
  higher-ranked one, held members, an owner or the unit's departure starting the time again), carry-over within and
  after its lifetime and the saved hold deciding over it, operator requests (results, idempotence, the wait for a reply,
  a stop, save failures before and after the replace, a failed takeover write), a held group without a listener across
  restarts; loopback groups of 2 and 3 electing one active member, failover and heal without flapping, graceful
  hand-over, a replacement keeping the role and an expired one not fighting, a takeover, a hold that hands the group
  over and a resume that takes nothing back, a held standby member never elected, a partition with one side held through
  the heal. With `pkg/ownership` consumers over the real endpoint (`ownership_test.go`): one owner of a unit two members
  have, failover when the owner's host fails and no failback when it returns, a unit only one member has owned there and
  shown with one candidate on every member and its job only on that member, two units reporting into one node flagged on
  every member, consumers keeping their state when the coordinator stops, a quick coordinator restart that starts and
  stops nothing, a restart after a peer took over ending in standby, a consumer in another process, a held member's
  consumers standing by for every unit and taking nothing back on resume, with the unit only it has counted past the
  bound until then, and the shared-node count on a held member and its peer.
- `internal/ownersvc`: routing (unknown, empty and known groups, the start window), answers from the published
  decision and the bounded wait, the unit list with shared leases, labels, nodes and expiry, version changes, runtime
  replacement and a removed group, the empty group following a renamed group, units the peer list cannot carry refused,
  sweeping, the endpoint's lifecycle; benchmarks at the unit limit.
- `internal/status`: registry ordering, replacement tokens, row copies, updates and control requests (only to the
  current publication, without the registry's lock).
- `controlfunc`: declarations, access, validation, the result table and the error answers of the three Functions.
- `cmd/haplugin`: the whole plugin over the plugins.d wire, as the Agent drives it: DynCfg add, enable, update, restart,
  disable, remove and test with groups from files and DynCfg side by side; epochs across a plugin restart; the plugin
  staying up with no group; a key given as a secret reference staying a reference in DynCfg `get` and never reaching the
  wire; role changes logged as written with the key as a reference or literal, and the key in neither the log nor the
  wire; the refusals and results of `ha-takeover`, `ha-standby` and `ha-resume`; the Functions, and both `ha-status`
  views, checked against `src/plugins.d/FUNCTION_UI_SCHEMA.json`; the time replayed groups take to run (the start
  window).
- `config/health.d/ha.conf`: no integration owns the alerts yet, so `integrations/tests/test_health_alerts.py` does not
  read this directory. Check a change by parsing it with `load_stock_rules` and `check_classification` from
  `integrations/health_alerts.py`, and each lookup against recorded chart samples of the scenario it is meant for.
