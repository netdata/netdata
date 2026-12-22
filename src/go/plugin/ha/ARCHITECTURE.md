# High availability plugin internals

`ha.plugin` coordinates high availability groups on a Netdata Agent: the members of a group find each other, detect
failure and agree on which member holds the active role.

- **Status.** It is experimental. Builds include it by default on Linux and Windows (`ENABLE_PLUGIN_HA`, installer
  `--disable-plugin-ha` to leave it out); native packages ship it as `netdata-plugin-ha`, which `netdata` recommends,
  and the static, Docker and Windows installers include it. Its user-facing pages are
  `collector/group/metadata.yaml` and `src/collectors/HIGH-AVAILABILITY.md`.
- **Network.** A group without a `listen` address has one member, the local Agent, and opens no socket. A group with
  one runs a peer listener (UDP and TCP on one port) over `hashicorp/memberlist`, encrypted and authenticated with the
  group's key.
- **Decisions.** The decision core (`internal/decision`, see its `ARCHITECTURE.md`) decides the role and the owner of
  every unit from what the member sees.
- **Answers to plugins.** The ownership service (`internal/ownersvc`) serves the collection-ownership contract
  (`pkg/ownership`, see its `ARCHITECTURE.md`) to the Agent's collection plugins: it holds their leases on units and
  answers each unit with its group's decision.

**Path convention.** Code paths are relative to `src/go/plugin/ha/`, except paths starting with `cmd/`, which are
relative to `src/go/`.

## Contents

**Orientation**: [Short version](#short-version) | [The big picture](#the-big-picture) |
[Words used here](#words-used-here)

**Journeys**: [A group starts and stops](#a-group-starts-and-stops) | [A runtime is replaced](#a-runtime-is-replaced) |
[An active member fails or leaves](#an-active-member-fails-or-leaves) |
[A plugin asks who collects a unit](#a-plugin-asks-who-collects-a-unit) |
[An operator intervenes](#an-operator-intervenes)

**State and layout**: [Takeover epoch and state](#takeover-epoch-and-state) | [Package map](#package-map)

**Background**: [How memberlist works](#how-memberlist-works)

**Contracts**: [Identity](#identity) | [Peer networking](#peer-networking) | [Size limit](#size-limit) |
[Configuration and outputs](#configuration-and-outputs)

**Reference**: [Cost](#cost) | [Tests](#tests)

## Short version

- One job of the `group` module is one group. Its runtime connects this Agent's member to its peers, asks the
  decision core for its role and for the owner of every unit, and publishes the result.
- Collection plugins ask the ownership service whether to collect each unit they coordinate; the service holds their
  leases and answers from the decision of the unit's group.
- A member takes over with a takeover epoch above every epoch it has seen, written durably before anyone hears of it.
- Members detect each other's failure through memberlist: a silent member is declared failed within
  `failure_timeout`, and a failed active member is replaced within `failure_timeout + hold_down` and a little;
  a member's hold-down can run up to twice as long while a higher-ranked member also waits ([Timing](#timing)).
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

### Words used here

| Word | Meaning in this guide |
|---|---|
| Group | Agents that share collection jobs; on each member one job of the `group` module, named after the group. |
| Member | One Agent's part in a group, identified by its member ID ([Identity](#identity)). |
| Role | `pending`, `standby`, `active` or `forced_standby`; the decision core's guide owns the role rules. |
| Unit | One target a collection plugin coordinates (`pkg/ownership`): an identifier, the group, its job and its node. |
| Consumer | A collection plugin's client of the ownership service; it holds leases on units and acts on the answers. |
| Takeover epoch | The number a member takes over with; it only grows ([Takeover epoch and state](#takeover-epoch-and-state)). |
| Hold-down | `hold_down`: how long no active member must be visible before this member takes over. |
| Failure timeout | `failure_timeout`: the bound on declaring a silent member failed ([Timing](#timing)). |
| Forced standby, hold | The operator's `ha-standby`: the member stands aside until `ha-resume` or `ha-takeover`. |
| Carry-over | The decision state a stopped runtime leaves for the next runtime of its group in the same process. |

## Journeys

### A group starts and stops

```mermaid
sequenceDiagram
    participant FW as Framework
    participant RT as Group runtime
    participant SF as State file
    participant DC as Decision core
    participant OS as Ownership service
    participant ML as Peers (memberlist)

    FW->>RT: Init, Check (validate only)
    FW->>RT: Run
    RT->>RT: claim the listen port
    RT->>SF: read takeover epoch and hold
    RT->>DC: start: carried over, or pending
    RT->>DC: apply the file's forced standby
    RT->>OS: register
    RT->>DC: first decision from the held units
    RT->>SF: persist a new epoch first
    RT->>ML: open the listener
    RT->>RT: publish with listener status and address
    RT-->>FW: ready
    loop every trigger
        RT->>DC: evaluate
        RT->>SF: write a changed epoch before anyone hears of it
        RT->>ML: advertise
        RT->>OS: publish answers
    end
    FW->>RT: stop
    RT->>OS: withdraw the registration
    RT->>RT: leave state in the carry-over registry
    RT->>ML: leaving notice, leave (1 s), close
```

#### Init and Check

- `Init` validates configuration only: names, options, key format, timing bounds, and whether another group holds the
  listen port.
- `Check` detects nothing, as a group has no remote source.
- Both run for DynCfg `test` and for a replacement candidate while the incumbent runtime is live, so they never open
  a socket or touch the state directory.

#### Run

1. `Run` claims the port and reads the group's state file.
2. It starts the decision core: continued from the carry-over registry when the previous runtime of the group stopped
   within the carry-over lifetime, `pending` otherwise.
3. The state file's forced standby is applied before the first decision, whatever the previous runtime left.
4. A group without a listener promotes itself at once, unless it is held.
5. `Run` registers with the ownership service and makes the first decision from the units the service holds,
   persisting a new epoch first.
6. If configured, it tries to open the listener and evaluates again with the listener's status and advertised address.
7. It publishes the initial member and unit rows together with the control hook, then signals readiness. Other
   running groups can already be serving requests while this group starts.

#### The evaluation loop

- `Run` then evaluates the core:
  - on every view change;
  - at the core's next deadline;
  - on an operator request;
  - when a local lease starts or its node or job labels change;
  - when a local lease ends.
- A new takeover epoch is written durably before it is advertised, reported or answered.
- Operator requests are served one at a time between evaluations.

#### Failures while running

- A listener that cannot be opened does not end `Run` (for example the port is taken by another process):
  - the member decides alone;
  - its status shows the error;
  - it retries once per failure timeout.
- `Run` returns early only on:
  - a setup failure: the listen port is used by another group of the plugin, or listen or peer settings that do not
    validate;
  - state that cannot be trusted;
  - a takeover that cannot be written.
- After an early return the framework reports the job as failed and retries per `autodetection_retry`.

#### Stop

- Stop covers stop, disable, update, restart, removal and plugin shutdown. In that order, `Run`:
  1. withdraws its registration from the ownership service, so the group's local consumers keep their state;
  2. leaves the core's state in the carry-over registry;
  3. sends the group a leaving notice and leaves it (bounded to one second);
  4. closes the listener and releases the port.
- `Collect` reports what the running runtime holds. Before its first decision and after `Run` returns it fails, so no
  sample is written.

### A runtime is replaced

A configuration update, a DynCfg restart, a disable then enable or a rotated secret replaces the runtime in the same
process. Without carry-over the active member would start `pending` and stop its units for a hold-down.

```mermaid
sequenceDiagram
    participant Old as Stopping runtime
    participant CR as Carry-over registry
    participant New as Next runtime
    participant P as Peers

    Old->>Old: withdraw ownership registration
    Old->>Old: withdraw from ha-status and the operator Functions
    Old->>CR: snapshot: role, epochs, claims, role start time
    Old->>P: leave the group
    Note over P: peers start their hold-down<br/>no earlier than they see the member leave
    New->>CR: take the snapshot if its epoch is the persisted one
    alt within the carry-over lifetime
        New->>New: continue the role and epoch
    else later
        New->>New: start pending, with its epochs
    end
    New->>P: rejoin and advertise
```

- **Handover of state.** The stopping runtime, in this order:
  - withdraws its ownership registration, so the group's local consumers keep their state;
  - withdraws the group from `ha-status` and the operator Functions;
  - leaves a snapshot of its decision state (role, epochs, claims) and the time it took its role, keyed by group and
    member ID.
- **Who takes it.** The next runtime of that group takes the snapshot, if its epoch is the persisted one.
- **Carry-over lifetime.** Half the shorter of the two runtimes' hold-downs after the stop.
- **Within the lifetime** the new runtime continues:
  - an active member stays active with the same epoch, and `Time In Role` continues;
  - a `pending` member waits a full hold-down again, as it has not seen any peer yet.
- **Later** it starts `pending`, with its epochs.
- **Forced standby.** In both cases the state file decides the forced standby.
- **Margin.** Peers start their hold-down no earlier than they see the member leave, so with equal hold-downs a
  carried-over member has at least half a hold-down to rejoin and advertise before any peer can take over.
  - Members of a group SHOULD use the same `hold_down`.
  - A replacement that takes longer starts `pending` and turns `standby` under the member that took over; it does not
    fight it.
- **Process start.** A process start (plugin restart, Agent restart) finds the registry empty and always starts
  `pending`.

### An active member fails or leaves

This journey puts together rules stated in [Timing](#timing), [How memberlist works](#how-memberlist-works) and the
decision core's guide.

```mermaid
sequenceDiagram
    participant A as Active member A
    participant B as Member B
    participant SF as B's state file
    participant C as B's consumers

    alt A fails (crash, network loss)
        A--xB: probes go unanswered
        Note over B: memberlist suspects A, then declares it failed,<br/>within failure_timeout
    else A stops gracefully
        A->>B: leaving notice, then memberlist leave
        Note over B: B sees A leave
    end
    Note over B: no active member visible: B is pending,<br/>hold-down runs
    B->>SF: write the new takeover epoch (durable)
    B->>B: active, advertised to the peers
    C->>B: next renewal
    B-->>C: OWNED
```

- **Failure.** A failed active member is replaced within `failure_timeout + hold_down` plus one exchange of
  advertisements and the write of the new takeover epoch. While a higher-ranked member also waits to take over, the
  hold-down can last up to twice as long (`hold_down` in [Configuration and outputs](#configuration-and-outputs)).
- **Graceful stop.** A gracefully stopped one is replaced within `hold_down` plus that write, when memberlist's leave
  message reaches the peers. If it is lost, they find the stop by probing and the failure bound applies.
- **Which member takes over.** The decision core's rank picks it; with several `pending` members the first-ranked
  takes over after the hold-down, any after twice the hold-down.
- **Collection.** Consumers check ownership at each renewal, every 5 s by default.

### A plugin asks who collects a unit

A collection plugin reports every coordinated target as a unit (`pkg/ownership`): an identifier, the group, its job
and the node its jobs report into. This member's answer for a unit decides whether the plugin collects it here.

```mermaid
sequenceDiagram
    participant C as Consumer (collection plugin)
    participant S as Ownership service
    participant R as Group runtime
    participant D as Decision core
    participant P as Peers

    C->>S: renew leases (normally every 5 s)
    S->>S: apply leases and read published answers
    opt a lease starts or ends, or its node or labels change
        S-)R: wake without waiting for a decision
    end
    S-->>C: latest decision or PENDING per admitted unit
    opt runtime processes a change
        R->>D: units, peers' lists
        D-->>R: owner of every unit
        R->>P: advertise units with nodes
        R->>S: publish answers
    end
    opt units entered PENDING
        C->>S: one shared recheck after about 1 s
        S-->>C: latest decision or PENDING
    end
```

#### What keeps running on a standby member

A member in `standby` can own units the active member lacks. Its jobs for those units collect normally. Jobs
waiting for ownership send nothing to their targets. Two other paths keep running on every member:

- Service discovery: every member runs its pipelines, including SNMP subnet probes at start and at every rescan
  (one probe per address without a cached device).
  - The discovered jobs are shared through `ha` in the pipeline's template
    ([discovered jobs](../framework/ownershipunit/README.md#the-ha-option)).
  - They wait in `standby` like any shared job, so a takeover does not wait for a scan.
- Identity acquisition of a shared SNMP-mode vnode ([vnodes](../framework/vnodes/README.md#high-availability)).

#### Endpoint

- One `collection-ownership` endpoint (netipc, `COLLECTION_OWNERSHIP`) per process, in the Agent's run directory: a
  Unix socket, a named pipe on Windows.
- The run directory is `NETDATA_RUN_DIR` taken verbatim, since Windows pipe names hash its string, so plugins and this
  process name the same pipe.
- The auth token is derived from the Agent's invocation ID. Without one the endpoint is not served and plugins collect
  by their no-answer rule.
- The endpoint opens when the first group runtime registers and stays open until the process exits:
  - a plugin with no group opens nothing;
  - a removed group's consumers are told so instead of losing their provider.
- An endpoint that cannot be opened is retried every 5 s; the process keeps running.

#### Leases and routing

**Leases**

- A lease is held per consumer, group as spelled, and unit: 30 s, renewed every 5 s, ended at once by a release.
- Leases belong to the service, not to a group's runtime, so a runtime replacement keeps them.
- The units of a group on this member are the units with at least one live lease routed to it.
- A unit's node is the latest one a renewal reported.

**Routing**

| Group in the request | Routed to |
|---|---|
| An explicit group | That group. |
| The empty group, one group running | The only running group, also within the start window. |
| The empty group, no group running | The only group that stopped in the last 30 s. |
| The empty group, more than one group running | Nowhere: answered `NO_GROUP` at once, also within the window. |
| The empty group, no group running, more than one stopped in the last 30 s | Nowhere: answered `NO_GROUP` at once. |

- The empty group and the explicit name of the only group are therefore one unit, with one lease per spelling.
- The empty group is routed as soon as exactly one group runs, also within the start window, so the usual host with
  one group can decide its units immediately. Answering `PENDING` for the whole window instead would leave every empty-group
  unit uncollected for 30 s at each start.
- The consequence with several groups configured:
  - until a second group runs, a unit sent with an empty group is routed to the first group that started and gets that
    group's answer;
  - once a second group runs it gets `NO_GROUP`, and its consumer collects it and logs an error;
  - the measured replay (below) runs 50 groups within about 0.4 s, so this lasts well under one renewal, and the
    consumer's next renewal gets the corrected answer.

**Groups that cannot answer**

| Case | Answer | Then |
|---|---|---|
| A group that cannot be routed, within the start window (30 s from the process start) | `PENDING` | `NO_GROUP` after the window (the consumer then collects and logs an error) |
| A group whose runtime stopped | `PENDING` for 30 s, leases kept | `NO_GROUP`, and its leases end |

- A stopped group keeps its leases for those 30 s, so a configuration change does not turn its consumers to collect.
- A lease sent with the empty group follows the routing instead: it is kept while the empty group still routes to
  its group. When its group stops while another group runs, or after another group also stopped in the last 30 s,
  the lease ends at its next renewal, which gets the answer of the group the empty group routes to now, or
  `NO_GROUP`.
- Both waits are shorter than the consumer's 60 s no-answer grace.

**The start window**

- The start window stands in for a signal that does not exist: neither the framework nor the Agent says when the
  initial configuration is applied.
- The Agent replays every saved Dynamic Configuration group as soon as the plugin registers the group template
  (`src/daemon/dyncfg/dyncfg.c`, `dyncfg_send_updates`).
- Measured with the plugin harness (`TestReplayedGroupsStartWithinTheStartWindow`): the template is registered within a
  few milliseconds of the plugin's start, and 5 replayed groups run within about 60 ms, 50 within about 0.4 s.
- The 30 s leave room for a loaded host. Its two failure directions:
  - Too short: a unit of a group that is still loading is answered `NO_GROUP`, so its consumer collects and logs an
    error until the group runs, which can collect it twice meanwhile.
  - Too long: a unit of a group that is not configured on this host is answered `PENDING` for the whole window, so a
    new unit stays uncollected that long. Each `PENDING` refreshes its grace. Then `NO_GROUP` starts collection.

**Units refused**

- A unit is answered `INVALID_UNIT` and not held when:
  - its identifier breaks the contract's grammar or length (`ownership.ValidUnitID`; a conforming consumer never sends
    one);
  - its identifier is not valid UTF-8;
  - it is a new unit of a group that already holds 10,000 units with live leases.
- The last two are what the member's peer unit list cannot carry, so the member's advertisement always encodes.
- Its consumer logs an error and collects without coordination, even in forced standby. The service has no lease
  for the refused unit, so the group's decision cannot put it on standby.
- For the limit the service also logs a warning naming the group, at most once a minute.

#### Decision and answers

**Answers**

- Before every evaluation the runtime reads its units, expiring ended leases, and gives their identifiers to the
  decision core. It advertises them to its peers with their nodes, then publishes its answers to the service.
- Answers are per unit and the same for every local consumer:

| Answer | When |
|---|---|
| `OWNED` | This member owns the unit. |
| `STANDBY` | Another member owns it, or this member is in forced standby and the service admitted the unit. |
| `PENDING` | The runtime has yet to publish for this membership, or it has yet to decide an owner. |

- A member outside forced standby leaves ownership undecided while no active member is visible. If the active
  member lacks a unit and no member collects it, the decision can also wait up to the failure timeout for a
  visible peer's unit list.
- A member in forced standby publishes `STANDBY` for every admitted local unit, even one only it has, so its
  consumers stop at their next renewal. Its peers do not see its units; a unit only it has has no owner.
- The collecting flag a consumer reports is not used: a member claims only units its own decisions gave it, so a
  restarted coordinator claims nothing its consumers collect.

**How fast an answer changes**

- Each request updates leases and reads the latest published decisions. The runtime wakes when a lease starts or
  ends, or its node or job labels change. A label change refreshes the local status view without invalidating the
  ownership decision. The service answers without waiting for publication, so a slow evaluation cannot hold up
  the consumer's remaining batches.
- The last lease ending invalidates the unit's decision. A new membership gets `PENDING` until the runtime publishes
  from a list that includes it. Other units retain their answers. A replacement runtime publishes its own answers.
- When units enter `PENDING`, the consumer schedules one shared early renewal after about 1 s. If the decision
  still has not arrived, it resumes the normal 5 s cadence.

**Units without an owner**

- The runtime keeps in memory since when each unit has had no owner in its decisions: from the first decision that
  leaves it without one until a decision gives it an owner or no longer lists it.
- A new runtime (a job restart, a plugin or Agent restart) does not take these times over, even when it continues the
  role of the runtime it replaces: it counts from its own first decision.
- A unit counts as without an owner past a normal election (`ha.unit_issues`, `no_owner_overdue`) once that time
  exceeds twice `hold_down` plus `failure_timeout`, 25 s at the defaults. The count is taken at each collection.
  - The bound assumes every member of the group uses the same `hold_down` and `failure_timeout`.
  - A member that is not held and sees no active member takes over by its own timer within twice the hold-down. From
    then on every unit it or a visible peer has gets an owner, except a unit only held members have. A unit it lacks
    can wait one failure timeout more while a visible peer's unit list has not arrived.
  - A held member waits for its peers' election instead. A peer can declare a failed active member failed later than
    this member, by less than the failure timeout, then takes over by its own timer within twice the hold-down. Its
    takeover reaches this member after the epoch write and one exchange of advertisements.
  - So twice the hold-down covers the peer's election, and the failure timeout is the margin for its later
    detection, the write and the exchange. A peer usually learns of the failure from the dead message memberlist
    gossips, within a few gossip rounds, so the three fit in that margin. A peer that hears neither the suspicion
    nor the dead message and detects the failure by its own probes nearly a failure timeout later can overrun the
    bound by about the write and the exchange.

**When the coordinator is down or a group is gone**

- A hold takes effect only while the group's runtime runs:
  - a coordinator outage preserves an established decision, even across a subsequent `PENDING` reply.
    A new unit without a decision starts collecting after 60 s of silence since addition or the last `PENDING`.
    This can duplicate collection on a peer until the coordinator returns.
  - a group that is disabled or removed is answered `PENDING` for 30 s after it stops, then `NO_GROUP`, so its
    consumers collect.
- Nothing fences a member.

**Start-up rule**

- A member that starts tells its consumers to keep their state for units nobody owns yet, instead of telling them to
  stop, and starts nothing new until it sees an active member or takes over.
- From then its units are decided as on any member: a unit only it has, which the active member lacks, is its own.
- A quick restart of the active member's coordinator therefore stops nothing: it takes the role back after the
  hold-down and answers `OWNED` again.
- After a restart long enough for a peer to take over, its consumers stand by as soon as it sees the active peer.
  - Until then both members collect the unit: the peer takes over once no active member has been visible for the
    hold-down, and the consumers of the stopped coordinator keep their last decision ([without an
    answer](../../pkg/ownership/ARCHITECTURE.md#without-an-answer)).
  - A coordinator back before a peer takes over causes no takeover.

**When a unit can be collected twice**

- A unit added on several members at once, for example by one configuration pushed to all of them, can be owned by two
  of them until each has seen the other's list (decision core, "A unit is added to two members at different times").
  - A member that decides before the active member's list reaches it answers `OWNED`, and its consumer keeps collecting
    until its next renewal.
  - So the unit can be collected twice for up to one renewal interval (5 s) plus the list's delivery.
- Units that report into a node another unit also reports into, as the local consumers and every alive peer's list
  report them, are most likely one target configured under two identities and collected twice.
  - They are counted in `ha.unit_issues` and logged once per change.
  - A held member advertises no units and so no nodes: it still reports its own units in the count, and its peers stop
    counting them.
  - Only nodes known from configuration are reported
    ([ownership units](../framework/ownershipunit/README.md#resolution)), so a target configured twice whose node is
    known only once its job collects, for example a WMI host under two addresses, is not detected.

### An operator intervenes

Three operator Functions change this Agent's member of a running group.

| Function | Effect | Result |
|---|---|---|
| `ha-takeover` | The member takes over with an epoch above every epoch it has seen and ends a forced standby in the same write. The previous active member steps down when it sees the new epoch. | `active` (with `forced standby ended` when it was held); `already active` changes nothing |
| `ha-standby` | Forced standby: the member gives up the active role and every unit, takes no part in the election and is never a unit's candidate, until `ha-resume` or `ha-takeover`. The hold survives restarts. | `forced standby`; `already in forced standby` changes nothing |
| `ha-resume` | Ends a forced standby: the member is `standby` when it sees an active member, otherwise `pending`, waiting the hold-down from now. It never takes the active role at once, and it can win an election under way by its epoch. | `resumed: <role>`; `not in forced standby` changes nothing |

The decision core's guide draws every role change, holds included
([Roles](internal/decision/ARCHITECTURE.md#roles)). A request travels like this:

```mermaid
sequenceDiagram
    participant O as Operator (dashboard or API)
    participant F as controlfunc
    participant R as Group runtime
    participant SF as State file
    participant S as Ownership service
    participant C as Consumers

    O->>F: request with the group's choice
    F->>F: admin check, then read the choice
    F->>R: control hook (between evaluations)
    R->>SF: save the hold, its end or the new epoch
    R->>R: decide
    R->>S: publish answers
    R->>R: publish the decision in ha-status
    R-->>F: role and epoch it left
    F-->>O: result, current role and epoch
    C->>S: check ownership at renewal (every 5 s by default)
```

- Each Function answers once the runtime has saved and made the decision that follows.
- Its table shows the named group's role and epoch then, and the other groups' current role.
- Collection plugins normally learn the new answer at the next renewal. If the unit's last lease expired, the
  first renewal can return `PENDING` until the runtime evaluates the unit again.

#### Choosing a group

- The group is a required single-select parameter, `group`.
- The dashboard draws it as a dropdown named `Target group` (so it is not confused with the `Group` column's filter)
  of `None`, the default, followed by the running groups, and sends the choice as `selections.group`.
- An API caller names the group directly with `group:<name>` (or a top-level `group` field).
- Every table response offers the groups running then, so the list follows groups that start and stop; an error
  response carries no list.

#### Choices that apply once

The dashboard re-sends a table Function's request on every refresh while its time window is live, so a choice is made
to apply once.

**What a choice ID is**

- A group's choice ID is the group name, `:` and a token.
- The token is a MAC, under a key drawn at random when the plugin starts, of:
  - the Function and the group;
  - the role, epoch, membership and role start time of this Agent's member in the group;
  - the minute it was listed in.
- It shows nothing about the group and never names one directly.
- Only this member is signed: every request changes only this member, and everything that makes a listed request out
  of date changes it too (an applied request, a step-down after another member's takeover, a hold or resume through
  another request).
- Peers joining, failing or returning, frequent during the link trouble in which an operator holds a member, leave a
  choice valid.

**When a choice applies**

- A choice applies only while its token matches this member now, in the clock minute it was listed in or the next.

**Answers to a re-sent choice**

| Case | Answer |
|---|---|
| Re-sent after it applied | Changes nothing and answers what it did and when, then how to repeat it: `<result>, applied at <UTC time>; choose <group> again to repeat it`. The dashboard re-sends at once, so this is usually the first answer an operator reads. |
| It ended before the group answered (canceled, 499, or timed out, 504), re-sent while the group runs once its choice no longer matches | It may still have applied: `outcome unknown: the request ended at <UTC time> before the group answered, so it may have applied; the role shown is current; check ha-status, or choose <group> again to repeat it`. |
| It ended before the group answered, and its choice still matches | The request did not change this member, so the re-sent request applies it. |
| A request that changed nothing (`already ...`, `not in forced standby`) | Leaves the member as it was, so its choice keeps answering the same until the member changes or the choice's window ends (the minute it was listed in and the next); after that it is out of date. |
| Every other choice that no longer matches | `not applied: this choice is out of date`, asking to choose the group again. |

- "Every other choice" covers one listed before this member changed for another reason, before a plugin restart (new
  key, and the applied choices are forgotten), or in a clock minute before the previous one, as when a saved dashboard
  address restores it.
- Every answer to a choice that is no longer current (applied, outcome unknown, out of date) shows the member's role
  and epoch now, so a page left open never shows a role that is no longer true.
- The answer of the request that applied shows the role and epoch it left; the runtime publishes them before it
  replies, so `ha-status` shows the same at once.

**What the handler remembers**

- For these answers the handler keeps, in memory, two outcomes per Function and group:
  - the choice ID of the last chosen request that the group says changed this member, with its result and time;
  - the choice ID of the last one that ended before the group answered (outcome unknown).
- They are kept apart, so an earlier choice whose request times out after a later choice applied does not hide the
  later one.
- The group's reply says whether the request changed the member:
  - a request that changed nothing records nothing;
  - an outcome is never replaced by a later request of the same choice;
  - a request of a choice kept as applied that ends unknown is not kept.
- Only the last applied choice is kept: once a later choice applies, an earlier one that applied is answered
  `outcome unknown` if it is also kept as unknown, else out of date.

**What the dashboard shows**

- The dashboard keeps the chosen ID selected and draws it by the name the answer's group list gives it, or as the raw
  ID when the list lacks it.
- The answer to a chosen request therefore lists that ID:
  - as the group's entry while it is the group's current choice;
  - otherwise as `<group> (applied)`, `<group> (outcome unknown)` or `<group> (out of date)` next to the group's fresh
    entry, so repeating the request is one click on `<group>`.
- An info request and an API caller's answer list the fresh entries only.

**Choices grant nothing**

- The admin check comes before a choice is read, and an admin can name a group directly anyway: a choice limits the
  dashboard's requests, it grants nothing.
- An info request, which lists the groups by design, and a request already canceled return before the check.
- The group can still change between the check and the request reaching it; the next re-sent request then changes
  nothing.

#### Access and refusals

- The admin access mask (`0x7b`, permission to edit the Agent's configuration) is required.
- The dashboard's own filters in the payload, the search term (`query`) and column filters (`selections.<Column>`), are
  applied by the dashboard and ignored here.

| Request | Answer | Effect |
|---|---|---|
| An info request, a call without `group`, the `None` choice (ID `:none`, which no job name can be) | Lists the running groups | Nothing changes, so opening a Function in the dashboard changes nothing |
| A non-admin call | 403 | Nothing changes |
| A `key:value` argument other than `group` | 400 | Nothing changes |
| Another payload field or selection (the Cloud table's request fields aside) | 400 | Nothing changes |
| A group name selected without a choice | 400 | Nothing changes |
| An empty group | 400 | Nothing changes |
| A group that does not run here | 404 | Nothing changes |
| A save of `ha-standby` or `ha-resume` that fails before the file is replaced | 500 | Nothing changes |
| A save of `ha-standby` or `ha-resume` whose directory sync fails after the file is replaced | Applied, answered as not confirmed durable ([state file](#takeover-epoch-and-state)) | The new state is in force |
| A failed takeover write, a failed directory sync included | 500, the reply saying that a forced standby may have ended | The group's runtime ends |
| A group that stops first | 503 | Nothing changes |
| A request whose caller gives up first | 504 or 499 | It may still apply (check `ha-status`) |

#### Partition and operator intervention

```mermaid
sequenceDiagram
    participant A as Side A members
    participant B as Side B members

    Note over A,B: network splits
    A--xB: probes fail both ways
    Note over A: B declared failed,<br/>ha_peer_unreachable raised
    Note over B: A declared failed,<br/>ha_peer_unreachable raised
    Note over A,B: a side without an active member elects its own:<br/>both sides collect the units both have
    opt operator stops one side collecting
        Note over B: ha-standby on B's members: held,<br/>ha_forced_standby raised
    end
    Note over A,B: network heals
    A->>B: rejoin within about one failure timeout
    Note over A,B: with an active member on each side: two active rows in ha-status,<br/>ha.active_members shows 2 until the advertisements converge,<br/>then the first-ranked active member stays active
```

- **During a partition.** Each side without an active member elects its own, and both collect the units both have
  (availability first).
- **Alerts.** Each side raises `ha_peer_unreachable` for each configured peer it no longer reaches.
- **After the heal.** `ha.active_members` shows 2 until the advertisements converge, and `ha-status` shows two
  `active` rows meanwhile. Then the first-ranked active member stays active and the other turns `standby` (the
  decision core's rank).
- **Stopping one side.** Run `ha-standby` on its members:
  - they stand by and stay held through the heal and through restarts, until `ha-resume` or `ha-takeover`;
  - each of them raises `ha_forced_standby` while held;
  - holding one standby member does not delay a takeover by the others: a held member is never waited for.
- **Planned handover.** If the target is in forced standby, run `ha-resume` on it so it can appear under
  `Candidates`. In the Units view of `ha-status`, wait for it to appear for each unit you want to move.
  Run `ha-takeover` on the target and verify that `Owner` lists it for each unit. The ownership decision can
  precede the next consumer renewal. Confirm that each job produces fresh samples on the target before stopping
  the old member. Holding the active member first leaves a gap during the hold-down.
- **Access path.** The Functions need admin access through the Agent's Cloud sign-in; a member reachable only over SSH
  cannot be held, resumed or promoted from there.

## Takeover epoch and state

**File**

- Path: `<state directory>/ha/<group>.json`, where the state directory is `pluginconfig.StateDir()` (the Agent's
  library directory).
- Content, and a newline after it:

| Member | Content |
|---|---|
| Not held | `{"takeover_epoch":N}`: the epoch of the member's latest takeover, zero when it never took over |
| Held | `{"takeover_epoch":N,"forced_standby":true}` |

**Rule**

- The decision core takes over with one more than the highest epoch it has seen, its own and every peer's; a missing
  file counts as zero.
- The epoch only grows: a takeover epoch that does not, for example one that wrapped past the maximum, fails the
  runtime instead of being written.

**Writes and their order**

| Change | Order | On a failed write |
|---|---|---|
| Takeover, automatic or `ha-takeover` | The new epoch is written, with no hold, before it is advertised. A takeover ends a hold in the same write. | The runtime ends. |
| `ha-standby`, `ha-resume` | The hold or its end is written first, then applied. | A failed write that left the file as it was changes nothing, and the Function reports the error. A failed directory sync after the file was replaced leaves the new state in force, as the file holds it, and the Function reports it as saved but not confirmed durable. |

- The member's hold always equals the file's.

**Durability**

- The file is replaced atomically and its directory synced (`pkg/safefile`) before the epoch is advertised or
  reported.
- Every write also syncs the state directory's parent, so its entry is durable too.
- On Windows `safefile` neither syncs directories nor guarantees an atomic rename, so a crash there can lose the latest
  takeover.

**Trust**

- These fail the runtime:
  - a symbolic link as the file or as its directory;
  - content other than exactly what the plugin writes (the forms above); even valid JSON with a duplicate or
    case-variant key, another key order or `"forced_standby":false` is refused.
- Nothing is written through a link.

**Removal**

- Removing a group keeps its file, so a group re-added later continues its epoch.
- The hold is kept too: a group removed while held starts held when it is added again, and `ha-resume` then ends the
  hold.

## Package map

| Part | Owns |
|---|---|
| `cmd/haplugin` | The process: resolves the state directory, this Agent's identity, the run directory and the auth token of the ownership endpoint, and runs the shared Go plugin framework |
| `ha.go` | Composition: the status registry shared by the `group` module and the Functions, and the ownership service |
| `collector/group` | The `group` module: one job is one group; its runtime, state file, options and charts, and the integration page (`metadata.yaml`) |
| `internal/decision` | The policy: role, takeover epoch and unit ownership from what a member sees |
| `internal/peer` | Peer membership over memberlist: wire codec, failure detection, joins and rejoins |
| `internal/ownersvc` | The ownership service: the local endpoint, the consumers' leases, routing to groups, the published answers |
| `internal/status` | The status registry: what each running group publishes, and its control hook |
| `statusfunc` | The `ha-status` process Function |
| `controlfunc` | The operator Functions `ha-takeover`, `ha-standby` and `ha-resume` |
| `config/` | Stock `config/ha.conf` (module toggles) and `config/ha/group.conf` (no group by default); the stock alerts are the repository's `src/health/health.d/ha.conf` |

Once per process, `ha.New` creates the status registry and the ownership service, and the `group` module's `Creator`
creates the listener and carry-over registries. Every group job shares them:

| Shared part | What it holds |
|---|---|
| Status registry | What each group publishes, also read by the Functions. A job publishes its rows while its runtime runs and withdraws them when it stops. A replacement runtime publishes under a new token, so its predecessor's late update or withdrawal cannot touch the replacement's rows. |
| Listener registry | Which group holds which port. Two groups never share a port, on any address. |
| Carry-over registry | The decision state a stopped runtime leaves for the next runtime of the same group ([A runtime is replaced](#a-runtime-is-replaced)). |
| Ownership service | Also run by the framework as a process service ([A plugin asks who collects a unit](#a-plugin-asks-who-collects-a-unit)). A group's runtime registers with it while it runs. |

The two process Function providers both require a running `group` job. Job Manager announces the four Functions
when the first group is ready and withdraws them when the last one stops. A member in forced standby or with a
listener error still has a running group. Restarting the only group temporarily withdraws the Functions.
The plugin stays up for Dynamic Configuration with no groups. Withdrawal keeps the control handler's choice
signing key and request history intact for the rest of the run.

## How memberlist works

This section explains what the plugin relies on in `hashicorp/memberlist` v0.7.0. It describes the library first, then
what this plugin sets; the [peer networking](#peer-networking) contracts that follow build on it. For the rest, see the
[memberlist documentation](https://pkg.go.dev/github.com/hashicorp/memberlist), the
[SWIM paper](https://www.cs.cornell.edu/projects/Quicksilver/public_pdfs/SWIM.pdf) it implements and the
[Lifeguard paper](https://arxiv.org/abs/1707.00788) whose extensions it adds.

### Failure detection

```mermaid
flowchart TD
    Tick("probe interval:<br/>next member in the shuffled list")
    Direct("direct ping over UDP<br/>wait the probe timeout")
    Indirect("ask 3 other alive members to ping it<br/>and try a TCP ping directly")
    Suspect("mark it suspect<br/>gossip the suspicion")
    Timer("suspicion timer runs")
    Dead("declare it dead<br/>gossip it, leave event")
    Alive("alive")

    Tick --> Direct
    Direct -- "ack" --> Alive
    Direct -- "no ack" --> Indirect
    Indirect -- "any ack by the end of the interval" --> Alive
    Indirect -- "none" --> Suspect --> Timer
    Timer -- "it refutes with a higher incarnation" --> Alive
    Timer -- "timer ends" --> Dead

    classDef ok fill:#dcfce7,stroke:#16a34a,color:#0b1021;
    classDef step fill:#dbeafe,stroke:#2563eb,color:#0b1021;
    classDef bad fill:#fef3c7,stroke:#d97706,color:#0b1021;
    class Alive ok;
    class Tick,Direct,Indirect,Timer step;
    class Suspect,Dead bad;
```

What memberlist does to find a silent member:

- **Probe schedule.** Every probe interval a member probes one other member: the next one in its member list.
  - It skips itself and members already dead or left; suspect members are still probed.
  - At the end of the list it drops members dead or left for longer than `GossipToTheDeadTime` and shuffles the
    rest.
- **Direct probe.** It sends a UDP ping and waits the probe timeout for an ack.
- **Indirect probes.** Without an ack it asks `IndirectChecks` (3) random alive members to ping the target for it. They
  answer with the target's ack, or with a nack when they got none within their probe timeout.
- **TCP fallback.** At the same time it tries a ping over TCP directly, bounded by the end of the probe interval. A
  member that answers only over TCP is not suspected; memberlist logs that the network may be misconfigured.

What happens when no probe gets an answer:

- **Suspicion.** With no ack by the end of the probe interval the member is marked suspect, and the suspicion is
  gossiped. A suspicion timer starts:
  - its shortest length is `SuspicionMult x max(1, log10 n)` probe intervals, n being the number of records in this
    member's list: itself, and dead or left members not yet dropped, included;
  - when the list holds enough members to confirm the suspicion (`SuspicionMult - 2` besides itself and the suspect), it
    starts at `SuspicionMaxTimeoutMult` times that and shrinks toward the shortest length as other members
    independently report the same suspicion; otherwise it starts at the shortest length.
- **Declaration.** When the timer ends the member is declared dead: the declaration is gossiped and the event delegate
  hears `NotifyLeave`.
- **Refutation.** Every member's messages about itself carry an incarnation number.
  - A member that hears it is suspected or declared dead, while it is not leaving, gossips that it is alive with a
    higher incarnation.
  - Others take an alive message with a higher incarnation over the suspicion and cancel the timer; a member that was
    dead is reported joined again.
- **Local health.** A member raises its own health score when its probes fail without the expected nacks (or with no
  member asked to send one) and when it has to refute a suspicion, and lowers it with each probe that gets an answer.
  The score stretches its probe interval up to `AwarenessMaxMultiplier` times (Lifeguard). `GetHealthScore` reports
  the score.

### How news spreads

- **Gossip.** Each state change (alive, suspect, dead) is queued as a broadcast and sent
  `RetransmitMult x ceil(log10(n + 1))` times.
  - Broadcasts ride on the member's other UDP packets, such as pings and acks.
  - Every gossip interval they are also sent to `GossipNodes` (3) random members that are alive, suspect, or dead
    for less than `GossipToTheDeadTime`.
- **Full state exchange (push/pull).** Every push/pull interval a member exchanges its whole member list with one
  random alive member over TCP; the application's state rides along (`LocalState`, `MergeRemoteState`).
  - A member that the other side holds dead is only suspected here, not declared dead at once.
  - A member that the other side holds left is taken as left.
- **Join.** Joining an address is one such exchange with it, over TCP.
- **Who is contacted.** Probes skip dead and left members, push/pull picks only alive ones, and gossip reaches a dead
  member only for `GossipToTheDeadTime` after it died. After that, memberlist does not contact it again by itself; only
  a new join from either side brings it back.

### What memberlist offers, and what the plugin uses

| Hook or tool | What memberlist does with it | This plugin |
|---|---|---|
| `Delegate.NodeMeta` | Metadata gossiped with every alive message, at most 512 bytes | Role, takeover epoch and host name, at most 266 bytes |
| `Delegate.NotifyMsg` | Delivers user messages | Receives unit lists, leaving notices and address verification messages |
| `Delegate.GetBroadcasts` | Collects user broadcasts to piggyback on gossip | Not used (returns none) |
| `Delegate.LocalState`, `MergeRemoteState` | Application state exchanged on join and push/pull | The member's unit list |
| `EventDelegate` | `NotifyJoin`, `NotifyUpdate` (metadata changed), `NotifyLeave` (dead or left) | Keeps its own view: alive with metadata and address; `failed` or `left` |
| `AliveDelegate.NotifyAlive` | Filters every alive message; a refused one is ignored (a new member is not admitted, a known one keeps its last state) | Refuses a member whose ID or metadata does not decode |
| `ConflictDelegate.NotifyConflict` | Reports one name at two addresses | Logs that a member ID is used twice |
| `MergeDelegate` | May cancel a join after seeing the other side's members | Not used |
| `PingDelegate` | Round-trip times and ack payloads of direct probes | Not used |
| `UpdateNode` | Re-gossips the local metadata | Called when the encoded metadata changes |
| `SendReliable` | User message over a TCP stream, at most 20 MB | Sends changed unit lists, unit lists to returning members and identity requests |
| `SendBestEffort`, `SendToAddress` | User message in one UDP packet, not checked against a size; memberlist's documentation ties its maximum to `UDPBufferSize` (1400 bytes) | Sends leaving notices and identity replies |
| `Join`, `Leave`, `Shutdown` | Join through an address; announce a departure; stop | Rejoin loop per address; `Leave` then `Shutdown` on a graceful stop |
| `Members`, `NumMembers` | The members not dead or left (suspect members included) | Not used: the plugin keeps its own view from the events |
| `GetHealthScore` | The local health score | Not used; always 0 with the plugin's settings |
| `Label` | A label on every packet and stream, authenticated with the key | `netdata-ha:<group>` |
| `SecretKey`, `Keyring` | AES-GCM encryption; a keyring can hold several keys for rotation | One group key; no rotation at runtime |
| `Transport` | Replaceable network layer | Default UDP and TCP; tests inject a fault-injecting one (`peertest`) |
| `Logger` | Library log lines | Bridged to the plugin logger ([Security](#security)) |

### Settings the plugin changes

| Setting | memberlist LAN default | This plugin | Why |
|---|---|---|---|
| `Name` | Host name | Member ID | Names must be unique ([Identity](#identity)) |
| `BindAddr`, `BindPort` | `0.0.0.0`, 7946 | `listen` | No listener without `listen`, and no default port |
| `AdvertiseAddr`, `AdvertisePort` | Chosen, 7946 | `advertise`; else memberlist's choice (the `listen` IP, or a private address with a wildcard `listen`) and the `listen` port | Peers reach the member at the address it advertises |
| `SecretKey`, `Label` | None | Group key, `netdata-ha:<group>` | Groups and keys never mix |
| `GossipVerifyIncoming`, `GossipVerifyOutgoing` | On | On, set explicitly | Every packet and stream is verified |
| `ProbeInterval` | 1 s | Derived from `failure_timeout` | So a silent member is declared failed within it ([Timing](#timing)) |
| `ProbeTimeout` | 500 ms | Half the probe interval | The wait for a direct ack; indirect and TCP probes get the rest of the interval |
| `SuspicionMult` | 4 | 4, set explicitly | Used in the probe interval formula |
| `SuspicionMaxTimeoutMult` | 6 | 1 | The suspicion has one fixed length, so the bound holds |
| `AwarenessMaxMultiplier` | 8 | 1 | No stretched probe interval, so the bound holds |
| `GossipInterval` | 200 ms | A quarter of the probe interval, at most 200 ms | At least four gossip rounds per probe interval |
| `TCPTimeout` | 10 s | `failure_timeout` | Bounds a join's connection and state exchange |
| `PushPullInterval` | 30 s | 30 s, set explicitly | Unit lists ride on every exchange |
| `GossipToTheDeadTime` | 30 s | 30 s, set explicitly | Also how long the plugin keeps a departed member |
| `DeadNodeReclaimTime` | 0 (never) | `failure_timeout` | A failed member may come back from another address |

Settings kept at their defaults: `IndirectChecks` (3), `GossipNodes` (3), `RetransmitMult` (4), TCP fallback pings
on, compression on, `UDPBufferSize` (1400 bytes), no `CIDRsAllowed` filter.

### Leaving versus failing

- **What `Leave` does.** The leaving member gossips a "dead" message about itself with itself as the sender, and,
  when it knows another alive member, waits until the message is sent out or the timeout passes. It keeps its
  listeners; `Shutdown` stops them.
- **What peers record.** memberlist marks a member whose own message declares it dead as `left`, and a member others
  declared dead as `dead`. A `Shutdown` without `Leave` looks like a failure: peers find it by probing.
- **What the event carries.** Both reach the application as the same `NotifyLeave`. The `Node` it passes has a `State`
  field, but memberlist keeps the state in a field of its own and never fills that one, so it reads as alive in both
  cases.
- **What the plugin does.** Before `Leave` it sends every alive member a leaving notice, best effort. A member whose
  notice arrived is shown `left`; one whose notice was lost is shown `failed`. A notice that arrives after the failure
  turns `failed` into `left`.

### What memberlist can and cannot tell us

- **Each member has its own view.** memberlist keeps one member list per instance and updates it from what reaches it.
  It offers no agreement, quorum or leader; views converge through gossip and push/pull.
- **A partition looks like failure on both sides.** Each side probes the other, gets no answer, and declares it
  failed; neither side can tell a partition from a crash.
- **There is no suspect event.** The application hears nothing between alive and declared failed.
- **Slow is failed.** A member that cannot answer probes within the probe interval, or cannot refute a suspicion
  within the suspicion timeout (for example under heavy load), is declared failed.
  - When the declaration reaches it, it refutes it and comes back alive.
  - With the plugin's settings a member also never slows its own probing when it is unhealthy.
- **A name that comes back.** A restarted member starts its incarnation over.
  - Peers that still remember it ignore its alive messages until it refutes what they hold, which it does when their
    state reaches it, as on its join.
  - The same name from another address is refused as a conflict, unless the old record left, or was dead for longer
    than `DeadNodeReclaimTime`.
  - A dead or left record is dropped at the end of the first probe round after `GossipToTheDeadTime`; after that
    the name is new to memberlist.
- **No delivery guarantee for gossip.** Broadcasts are sent a bounded number of times; the periodic push/pull exchange
  repairs what they missed, one random member at a time.

## Identity

- **Member ID.** The Agent's machine GUID (`registry/netdata.public.unique.id` under the library directory), read
  through `pluginconfig.RegistryUniqueID`. It is the member's memberlist node name.
  - A missing ID fails group configuration permanently, because a member without an identity cannot take part in a
    group.
  - Two Agents with one ID (a cloned machine) are logged as a conflict; only one of them is admitted.
- **Member name.** `NETDATA_HOSTNAME`, which the Agent exports to its plugins; the system host name when the plugin
  runs outside the Agent. The name is display only.
- **Group name.** The job name.
  - Limited to lowercase letters, digits, `_` and `-`, starting with a letter or digit, at most 64 characters, and not
    a Windows device name (`con`, `nul`, `com1`, ...), because it also names the group's state file.
  - Lowercase keeps two groups from sharing a file on case-insensitive file systems.
  - It is part of every peer message (below), so members of different groups never mix.

## Peer networking

### Transport and wire

- **One memberlist instance per group**, bound to `listen` (UDP for probes and gossip, TCP for state exchange and
  joins). memberlist is `hashicorp/memberlist` v0.7.0 (MPL-2.0).
- **Host firewall.** Every member needs its `listen` port open inbound, UDP and TCP, to the other members.
  - A member whose port is closed may not be reached.
  - With the port closed on every member, no member joins another, each shows its configured peers as failed, and each
    takes the active role.
  - The Windows installer adds an inbound rule for `ha.plugin.exe` (any port, protocol and remote address, every
    profile), recreates it on every upgrade and removes it on uninstall. It skips the rule when the firewall service
    is not running, and an Agent installed without the rule needs the port opened by hand.
- **Same build.** Every member of a group is expected to run the same build.

What members send each other:

| Message | Content | Sent | Limit |
|---|---|---|---|
| Metadata | Format version, role (`pending`, `standby`, `active` or `forced_standby`), takeover epoch and the host name | Gossiped with every alive message | At most 266 bytes, under memberlist's 512 |
| Unit list | Member ID, the sender's incarnation and list sequence and, per unit, its ID (1 to 255 bytes), a collecting bit and, when the local consumers reported it, the 16-byte node the unit's jobs report into | By state exchange (on join and push/pull every 30 s) and by a reliable message when it changes or a member becomes alive | At most 10,000 units; the longest such list takes about 2.7 MB, under memberlist's 20 MB limit |
| Leaving notice | Member ID | Best effort, right before a graceful leave | One packet |
| Identity request and reply | Single-use 16-byte token, numeric join address, sender ID and advertised address | TCP request after an unmatched join, UDP reply to the requester's advertised address | One small message each way |

- Metadata says nothing about the unit list, so a change of units alone sends no alive message.
- **Newest unit list wins.** A member's lists arrive by message and by state exchange over streams handled
  concurrently, so an older list can arrive after a newer one.
  - Every runtime of a member picks a random 64-bit incarnation, and each list it makes that differs from its last takes
    the next sequence.
  - A receiver ignores a list with the incarnation of the list it holds and a lower sequence.
  - A list with another incarnation replaces the held one: the member restarted, and its sequence counts from 1 again.
    A list the previous runtime sent replaces a newer runtime's list if it arrives after it. Stop does not wait for a
    send in progress, which can take up to the failure timeout, so this can follow a restart within the same process;
    the member's next changed list or state exchange replaces it.
  - A member that failed or left and comes back with the same runtime continues its sequence, so its next list is
    newer than the one held.
  - A list from a member memberlist has not reported yet is kept, because memberlist can deliver a member's message
    before the state exchange that reports the member, and that exchange can carry an older list. The list of a member
    that never becomes known is forgotten after the same retention as a departed member's.
- **A missing list is waited for.** memberlist can report a member, with its role, before its first unit list arrives:
  the join reports it before the same state exchange delivers the list, and gossip can report it before it sends one.
  The view marks such a member's list missing, and the decision core makes no new claim of a unit the active member
  lacks until the list arrives, for at most the failure timeout, which normally covers the send that carries it.
  Claims that exist continue, and the active member takes the units it has at once, so a takeover is not delayed. So a
  joining member does not take a unit the active member collects. A failed member is not waited for. The wait is best
  effort: a list held up longer, for example behind a send to an unresponsive peer, can still arrive after it ends.
- A held member's unit list is empty.
- The unit list limit is the design target of units per group, so decoding and evaluating a peer's list stays
  proportional to it.
- memberlist reports a leave and a failure alike ([Leaving versus failing](#leaving-versus-failing)), so the leaving
  notice is what shows the member as `left`; if it is lost, peers show it `failed`.
- **Strict decoding.** Refused:
  - another version or kind, an unknown role or flag;
  - a malformed or oversized string;
  - units out of order or repeated;
  - a count the message cannot hold (checked before allocating);
  - trailing bytes.
- A member whose ID or metadata does not decode is not admitted.
- The metadata and unit list decoders are fuzzed (`FuzzDecodeMeta`, `FuzzDecodeUnitList`).

### Verifying alternate peer addresses

The configured address starts the join. The advertised address carries ongoing membership traffic.
An exact match needs no additional exchange. Otherwise, a successful `Join` returns only a count. The unit list
identifies its sender, but its callback has no dial address and handles concurrent joins in both directions.

1. The joining Agent sends a fresh token to the same numeric TCP endpoint. UDP at that address could lead to
   a different member. The extra dial runs independently so it cannot delay rejoining other peers.
2. The recipient checks the requester's ID and advertised address against its live members. It echoes the token
   and join address with its own ID and advertised address over UDP to the requester's known advertised address.
3. The joining Agent accepts only the current token for that address, once, within one `failure_timeout`.
   The responder must have been alive when the request was sent and still be in the same live membership
   record at the advertised address. If verification fails or the peer cannot answer, the next join tries again.

A restarting member can send its request while the other Agent still sees it as `left` or `failed`. That Agent
keeps the latest matching request on the departed record. When the same ID returns at the same advertised address,
the Agent answers the request. It also sends a fresh challenge to each previously verified alternate address of
the returning member. Neither side has to wait for a scheduled join to finish this exchange. Until verification
completes, an unmatched entry can still appear as failed. Scheduled joins continue normally.

The resulting match belongs to this group runtime. The member's ID links status, charts and retry decisions.
Failure or leave immediately permits rejoining on the next round. The retained record still explains the
configured entry, including `left`, until it is forgotten or replaced. A returning member needs fresh verification,
even when learned through gossip. An exact live match takes priority. A verified live member supersedes a
departed record at the join address. Dropping the address from the last successful DNS result that included it
removes the match. A failed lookup keeps the previous result.

Verification assumes a stable endpoint. A load balancer can direct two TCP connections to different members,
and the Agent does not probe an alternate path for silent reassignment while its member stays alive. The same
group trust rules apply to these replies as to other peer messages.

### Security

**Key and label**

- The key is the base64 encoding of 32 bytes (AES-256-GCM, memberlist's keyring).
- Every packet and stream is encrypted and authenticated, and memberlist is set to verify both directions.
- The label `netdata-ha:<group>` is authenticated with every message (GCM additional data), so traffic of another
  group or another key fails authentication and is discarded.
- No listener without `listen`, and no default port.

**Trust boundary**

- The boundary is holding the key under the group's label.
- A key holder not in a member's `peers` list can still join through another member; the status shows every member.
- A key holder is trusted with the group's role.
  - It can advertise any role and epoch.
  - Messages are not bound to their sender, so it can also replace another member's unit list or mark it as leaving.
- One consequence outlives it: by advertising an epoch at or one below the maximum it makes the next takeover exhaust
  the epoch, and the group job of every member that would take over fails with "takeover epoch is exhausted".
  - Recovery: stop the group on every member, remove its state files (`ha/<group>.json`), rotate the key, and start
    the group again.

**The key in configuration**

- The key never appears in logs, errors or Function output.
- A secret reference in `key` (`${store:...}`, `${file:...}`, `${env:...}`) is resolved by the framework before
  `Init`; DynCfg `get` returns the reference, not the key.
- A key typed literally is stored and returned as typed, so the docs recommend a reference.

**Logs**

- memberlist's own log lines go through the plugin logger: warnings and errors rate limited to one per message kind
  per minute, everything else at debug.
- With a secret reference anywhere in a group's configuration, the framework replaces every line the group logs with
  "collector lifecycle failed; resolved configuration details redacted", except lines that carry a public message.
- These stay as written:
  - the role change: "group <name>: member <member> is <role> with takeover epoch <n>";
  - "group <name>: listening for peers";
  - "group <name>: cannot open the peer listener; ha-status shows the error";
  - "group <name>: advertise: <error>".
- They hold no configured value:
  - the group name is the job name, which cannot hold a reference (`:` is rejected);
  - the member name is the Agent's host name;
  - the role and epoch are code values;
  - an advertise error holds fixed text and counts.
- The listener error itself holds the bind address, so only `ha-status` shows it.
- Other lines, such as peer lookup failures and memberlist's own messages, stay redacted; every member's state is in
  `ha-status`.

### Timing

For a group of n configured members (`peers` plus this member, at least 2), `failure_timeout` is a real bound: this
member declares a silent member failed within it, for every group size. The plugin sizes memberlist's probe interval
so that the steps of [failure detection](#failure-detection) fit in it.

| Part | In probe intervals |
|---|---|
| Wait until the silent member is probed (w) | w = 2n-3, and 2n-2 in groups of two and three |
| The probe itself fails | 1 |
| The suspicion | 4 x max(1, log10 n), with no extension and no slowdown |

- **Probe wait.** memberlist probes one other member per probe interval, in rounds over a shuffled list, so it starts
  probing a member that fell silent within w probe intervals.
  - A probe attempt gives up after n checks, counting the reshuffle and each skip of this member's own entry.
  - In groups of two and three they can all fall in one interval, which then probes nobody; hence 2n-2 there.
- **Probe.** The probe fails within one more interval.
- **Suspicion.** No extension: maximum suspicion multiplier 1. No slowdown of a degraded member: maximum awareness
  multiplier 1.

| Setting | Value | With the default `failure_timeout` (5 s) |
|---|---|---|
| Probe interval | `failure_timeout` / (w + 1 + 4 x max(1, log10 n)) | 714 ms for two members, 556 ms for three, 500 ms for four |
| Probe timeout | Half the probe interval | |
| Gossip interval | A quarter of the probe interval, at most 200 ms | |

**Around the bound**

- **Unlisted members.** Members that join without being listed in `peers` make the group larger than configured, and
  the bound longer.
- **No intermediate state.** A member shows `alive` until it is declared failed: memberlist has no suspect event, and
  reading its internal node state is a data race.

**Rejoin and failover**

- **Rejoin.** Every configured peer that is not an alive member is joined at start and then once per failure timeout,
  so a partition heals within about one failure timeout after the network does. memberlist stops contacting a failed
  member `GossipToTheDeadTime` (30 s) after it died ([How news spreads](#how-news-spreads)).
  - A host name is looked up with a timeout of one failure timeout.
  - Every address it resolves to, except this member's own and the advertised or verified addresses of alive
    members, is joined at once, so one name may list the whole group.
  - A round lasts at most three failure timeouts (lookup, connection, state exchange).
  - Entries that name one address in any spelling (any form of an IP literal, a host name in any letter case) are one
    peer.
- **Failover bound.** A failed active member is replaced within `failure_timeout + hold_down` plus one exchange of
  advertisements and the write of the new takeover epoch (15 s and a little with the defaults); a graceful stop
  within `hold_down` plus that write. The cases where the hold-down runs longer, or a lost leave message turns a
  graceful stop into a failure, are in [An active member fails or leaves](#an-active-member-fails-or-leaves).
- **Epoch write.** The write is durable: a member that takes over reports itself active only after the state file is
  written and synced.
  - On Windows Server with real-time antivirus scanning, a program repeating the plugin's state-file write measured
    380 writes at 4 to 551 ms, with medians of 11 to 19 ms per host and run.
  - In 14 timed takeovers the write and the decision step added 12 to 191 ms.

## Size limit

Each member can hold up to 10,000 distinct units per group. The limit applies to the member's own unit list.
Multiple leases for the same unit count once. At capacity the service refuses new units, and their consumers
collect independently. They keep requesting ownership and rejoin coordination as slots become available.

Measurements on a development machine (trend figures only):

| Measured | Result | Source |
|---|---|---|
| The largest list, 10,000 units of 255-byte identifiers with nodes | 2.73 MB; it reached a peer and was decoded in about 0.3 s over the encrypted loopback transport, well within the default failure timeout of 5 s | `TestLargestUnitListExchange` |
| Encoding and decoding that list | About 3.5 ms each | `BenchmarkLargestUnitListCodec` |
| Evaluating a member of three whose members each have the same 10,000 units | About 5 ms | `BenchmarkEvaluateAtTheUnitLimit` |
| Reading 10,000 units from the service; renewing them | About 2.4 ms; about 0.6 ms per renewal interval | `internal/ownersvc` benchmarks |
| The `ha-status` units view of a group at the limit, three candidates and a local job per unit | About 3.9 MB of JSON, about 10 ms to build and encode; the Function's UI refreshes it every second while open | `BenchmarkUnitsViewAtTheUnitLimit` |

- A consumer that starts with 10,000 units sends them in several requests. The runtime can coalesce notifications
  from several requests into one evaluation and advertisement of the whole list.

## Configuration and outputs

### Configuring groups

- Groups are configured in `ha/group.conf` or through Dynamic Configuration.
- **DynCfg IDs** are those of any per-job module (`ha:collector:group`, `ha:collector:group:<name>`).
- **DynCfg path** is `/collectors/ha/HighAvailability`, not `/collectors/ha/Jobs`: groups are not collectors, so the
  Dynamic Configuration UI shows them in their own sub-tab, High Availability, instead of under Collectors.
  - `ha.go` names that last part (`Components.DynCfgSection`) and `cmd/haplugin` passes it to the job manager.
- **Secrets.** The plugin's secret stores keep the shared `SecretStores` section, so a group's `key` can come from a
  secret store.
- **No vnode.** Groups report into no virtual node: `Components.DisableVnodes` leaves out the vnode entry (no `Vnodes`
  section, `vnodes/` not read), and a group that sets `vnode` is an invalid configuration.
- The framework's `update_every` and `autodetection_retry` apply as for any module; the job name is the group name.

| Option | Default | Bounds | Meaning |
|---|---|---|---|
| `listen` | empty | IP literal and port (decimal, no leading zero) | The group's listener, UDP and TCP. Empty: no network, a group of one. |
| `advertise` | empty | IP literal and port | The address peers use to reach this member, when it differs from `listen` (below). |
| `peers` | empty | `host` or `host:port`; port defaults to the `listen` port | Members to join and rejoin (below). Requires `listen`. |
| `key` | empty | base64 of 32 bytes | The group key. Required with `listen`. |
| `hold_down` | 10 s | 2 s to 10 min | How long no active member must be visible before this member takes over; while a higher-ranked member also waits to take over, up to twice as long. |
| `failure_timeout` | 5 s | 2 s to 60 s | Bound on declaring a silent member failed. |

#### The `advertise` option

- A wildcard `listen` with no `advertise` advertises one of the host's private addresses. memberlist accepts any
  forwardable RFC 6890 special-purpose address, such as RFC 1918 and 100.64.0.0/10.
- On a host with only public addresses the listener fails ("no private IP address found") until `advertise` is set.

#### The `peers` option

- This member's own address is skipped, so every member can carry one list.
- **What to write.** Prefer the advertised address shown in the member's own `ha-status` row. A stable alternate
  address also works after [verification](#verifying-alternate-peer-addresses). The advertised address must still
  be reachable. For example, two containers with host networking can join through loopback on different ports
  while advertising the host's private address.
- **An entry that misses.** An entry with no known match shows as an extra `failed` row. The Agent retries
  unverified addresses every `failure_timeout`.
- **One member per entry.** List each member as its own entry: each entry gets its own `ha.peer_state` instance and
  alert.
  - An entry naming several members (a host name with several addresses) shows the least available of their states
    (`failed`, then `left`, then `alive`), and `ha-status` keeps no name for it.
- **Distinct spellings.** The instance's chart ID is built from the entry with some characters rewritten (`.` becomes
  `_`), so two entries whose spellings differ only there, such as `lab.m2` and `lab_m2`, share one chart and one
  alert: spell members' names distinctly.

### Charts

| Chart context | Dimensions | Units | Meaning |
|---|---|---|---|
| `ha.role` | `active`, `pending`, `standby`, `forced_standby` | state | The local member's role; exactly one dimension is 1 |
| `ha.takeover_epoch` | `epoch` | epoch | The epoch of the local member's latest takeover |
| `ha.members` | `alive`, `failed`, `left` | members | Members as this member sees them, itself included; configured peers that match no known member count as `failed` |
| `ha.peer_state` | `alive`, `failed`, `left` | state | One instance per `peers` entry (below); exactly one dimension is 1 |
| `ha.active_members` | `active` | members | Active members this member sees, itself included: 0 none, 1 normal, 2 or more a split |
| `ha.units` | `owned_here`, `owned_elsewhere`, `no_owner` | units | Units this member or a visible peer has, by owner; on a held member its own units are included, with no owner unless a member that is not held owns them |
| `ha.unit_issues` | `single_candidate`, `shared_node`, `no_owner_overdue` | units | Units only one visible member has (no failover for them); units that report into a node another unit also reports into (the units of held peers are not counted); units that have had no owner for longer than a normal election, twice `hold_down` plus `failure_timeout` |

`ha.peer_state`:

- One instance per `peers` entry (an address repeated in another spelling counts once), except an entry naming only
  this member, from its first lookup.
- It shows the state of the member at that entry, `failed` while it matches no known member.
- Label `peer`: the entry as configured.
- The chart carries no member name, because a chart label that changes makes the Agent drop and re-create the chart's
  alerts, ending a raised alert without a clear; `ha-status` shows the names.

### Alerts

Stock alerts, in the repository's `src/health/health.d/ha.conf`, installed on every Agent with the other stock alerts;
without the plugin they match no chart. The integration page lists them. Each template applies per group, evaluates
every 10 s, is sent to `sysadmin` and keeps a non-finite lookup `UNDEFINED`.

| Alert | Severity | Chart | Raised when | Timing at the defaults |
|---|---|---|---|---|
| `ha_peer_unreachable` | warning | `ha.peer_state` | `failed` set in every sample of 30 s | About 30 to 40 s after the peer is declared failed (below) |
| `ha_multiple_active_members` | critical | `ha.active_members` | `active` above 1 for every sample of 10 s | Only on advertisements that do not converge (below) |
| `ha_units_without_owner` | critical | `ha.unit_issues` | `no_owner_overdue` above 0 in any sample of 10 s | 25 to 35 s after a unit loses its owner, when no owner appears in that time (below) |
| `ha_forced_standby` | warning | `ha.role` | `forced_standby` set in any sample of 10 s | At the first evaluation after `ha-standby`, within 10 s; cleared 10 to 20 s after `ha-resume` or `ha-takeover` |

`ha_peer_unreachable`:

- One alert per `peers` entry, named by the entry ("HA group pollers peer lab-m3:7946 unreachable"); `ha-status`
  shows the name last seen at the entry, if any.
- A peer restart under about 30 s is quiet.
- A lasting graceful departure shows `left` first and raises once the entry matches no known member, about 60 to 90 s
  later.
- An entry that matches no member raises it for as long as it stays.
- When the Agent starts after a stop of 30 s or more, an absent peer raises it at one of the first evaluations rather
  than after 30 s: the chart still holds samples from before the stop, so the lookup runs over the few taken since the
  start.
- A member in no `peers` entry, known only through another member, has no `ha.peer_state` instance and raises nothing
  (it counts in `ha.members` and shows in `ha-status`): list every member in every member's `peers`.

`ha_multiple_active_members`:

- Two active members last until both see each other, one exchange of advertisements after a handover (about one
  second), so it raises only on advertisements that do not converge, such as members of different builds.

`ha_units_without_owner`:

- Elections, failovers and restarts stay quiet at any `hold_down`.
- A held member raises it as long after the hold:
  - for its units that no member outside forced standby has;
  - for its units that no peer still collects while it sees no active member that long, as when it starts that long
    before any member that is not held.
- A restart of the group starts the time again.
- Cleared 10 to 20 s after the units have an owner again.

### The ha-status Function

`ha-status` returns one row per member of every running group as the local member sees it:

- itself;
- every peer memberlist knows;
- every configured peer that matches no known member (never reached, forgotten after it departed, or still
  waiting for address verification).

Departed members:

- memberlist keeps a member that failed or left for 30 s.
- At the first rejoin round after that (at most three `failure_timeout`s later):
  - a configured peer is shown by its entry as `failed`, with the name last seen there since the group started in
    `Member` and an empty `Member ID`;
  - any other member is dropped, so `ha.members` stops counting a decommissioned member that nobody configured.

| Column | Content |
|---|---|
| `Key` (hidden) | `<group>/<member ID>`, or `<group>/<address>` for a configured peer that matches no known member |
| `Group` | The group |
| `Member` | Host name of the member's Agent; for a configured peer that matches no known member, the name last seen at its entry since the group started, if any |
| `Member ID` (hidden) | The member ID |
| `Address` | The member's peer address, or the entry of a configured peer that matches no known member; for the local member, the address it advertises: with a wildcard `listen` and no `advertise`, the address memberlist chose |
| `Local` | `yes` for this Agent's own member |
| `Membership` | `alive`, `failed`, `left` |
| `Role` | As advertised: `active`, `pending`, `standby` or `forced_standby`; empty unless alive |
| `Takeover Epoch` | The epoch of the member's latest takeover, as it last advertised it |
| `Time In Role` | How long the member has held its current role or, when it is not alive, its membership |
| `Role Since` (hidden) | When the member entered its current role or, when it is not alive, its membership |
| `Status` | Local row: `no listener`, `listening` or the listener error |

- A split shows as two `active` rows.
- A group whose runtime is not running is not listed.

#### The units view

With `view:units` it returns one row per unit this member or a visible peer has, in every running group. The default
view is `members`.

| Column | Content |
|---|---|
| `Key` (hidden) | `<group>/<unit>` |
| `Group` | The group |
| `Unit` | The unit identifier |
| `Module`, `Job` | One of the local jobs that hold the unit; empty for a unit only peers have |
| `Owner` | Host name; empty while no owner is decided |
| `Owner ID` (hidden) | The owner's member ID (its machine GUID) |
| `Candidates` | Host names of the visible members that have the unit, members in forced standby excepted |
| `Candidate IDs` (hidden) | Their member IDs |
| `Candidate Count` | How many candidates; 1 means no other member can take the unit over |

Which job is shown:

- A plugin sends a unit once, with the labels of one of its jobs that hold it: the job with the smallest key
  (`<module>_<job>`, or the job name when it is the module's), whatever order the jobs started in, so members running
  the same configuration show the same job.
- The view does not list the unit's other jobs.
- When several plugins hold one unit, `Module` and `Job` are those of the latest renewal (of equal renewals, the smaller
  pair).
- Peers do not send labels, so the job of a unit only a peer has is in that peer's own view.
- A change of only the reported job comes with the plugin's next renewal and does not make the group evaluate. The
  view shows it at the group's next evaluation: in a steady group when its earliest lease would end, within one lease
  term (30 s).

## Cost

Measured with the framework's runtime charts on, as under the Agent, for groups without a listener:

| Case | Memory | CPU | What it emits |
|---|---|---|---|
| No group | About 20 MB RSS | 0.03 s per minute | Only the framework's 25 process-level runtime charts |
| One group under an Agent | About 25 MB RSS | 0.24 s per minute | Per group, its six charts plus the framework's per-job collection status, duration and chart-engine charts; one state file read per start and one durable write per takeover |

A group with a listener adds:

- one `ha.peer_state` chart per `peers` entry;
- at most one verification record per alternate address in the current lookup results after each rejoin round,
  plus at most one outstanding request per departed member. Verification uses one TCP request and one UDP reply
  per address after a successful unmatched join or when its previous member returns.
- memberlist traffic: per member one probe per probe interval and gossip to up to three members per gossip interval,
  small UDP packets, plus a TCP push/pull every 30 s.

Measured under Agents in separate containers, one member each, in a group of five with the default timings (probe
interval about 417 ms): about 24 to 26 MB RSS and 0.4 s of CPU per minute per member.

## Tests

Each package tests its own contract; a test file's name says which part.

| Package | What its tests cover |
|---|---|
| `internal/decision` | The role, epoch and unit rules, one evaluation at a time, in scenarios and in seeded random schedules; its guide lists them |
| `internal/peer` | The wire codecs and their limits, and loopback groups over a fault-injecting transport (`peertest`): formation, alternate address verification, failure detection, leave and rejoin, isolation and heal, and the group key |
| `collector/group` | Configuration, the state file, carry-over, operator requests and the charts' report; loopback groups electing, failing over, handing over and holding; who collects each unit, with `pkg/ownership` consumers over the real endpoint (`ownership_test.go`) |
| `internal/ownersvc` | Routing, answers, the unit list built from leases, versions and the endpoint's lifecycle |
| `internal/status` | Registry ordering, replacement and control requests |
| `controlfunc`, `statusfunc` | Declarations, access, validation and the tables of the Functions |
| `cmd/haplugin` | The whole plugin over the plugins.d wire, as the Agent drives it: DynCfg, secrets, logs, epochs across a restart and the Functions, checked against `src/plugins.d/FUNCTION_UI_SCHEMA.json` |

The stock alerts (`src/health/health.d/ha.conf`):

- `integrations/tests/test_health_alerts.py` checks their owner (the `group` module's `metadata.yaml`), classification
  and the dimensions they read; `collector/group` tests check their targets against the chart template, and their
  units and dimensions against the integration page.
- Check a lookup change against recorded chart samples of the scenario it is meant for.

Tests other sections cite:

| Test | Package | Section |
|---|---|---|
| `TestReplayedGroupsStartWithinTheStartWindow` | `cmd/haplugin` | The start window, in [A plugin asks who collects a unit](#a-plugin-asks-who-collects-a-unit) |
| `FuzzDecodeMeta`, `FuzzDecodeUnitList` | `internal/peer` | Strict decoding, in [Transport and wire](#transport-and-wire) |
| `TestLargestUnitListExchange`, `BenchmarkLargestUnitListCodec` | `internal/peer` | [Size limit](#size-limit) |
| `BenchmarkEvaluateAtTheUnitLimit` | `internal/decision` | [Size limit](#size-limit) |
| `BenchmarkUnitsViewAtTheUnitLimit` | `statusfunc` | [Size limit](#size-limit) |
