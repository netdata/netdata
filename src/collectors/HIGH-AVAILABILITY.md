# High Availability Data Collection

Several Netdata Agents can share collection jobs. Normally, one Agent collects each shared target and another
takes over within seconds if it fails. Use it for targets you monitor remotely, such as network devices over SNMP,
databases or APIs, where losing the one Agent that polls them would leave a gap.

:::info

High availability data collection is experimental. Its options, Functions, charts and alerts may change in a later
release without a compatibility promise.

:::

**Jump to:** [How it works](#how-it-works) | [Requirements](#requirements) | [Set up a group](#set-up-a-group) |
[Share jobs](#share-jobs) | [What to expect](#what-to-expect) | [Partitions](#network-partitions) |
[Operate a group](#operate-a-group) | [Standby members](#what-a-standby-member-still-does) |
[Limitations](#limitations) | [Alerts](#alerts) | [Troubleshooting](#troubleshooting)

## When to use it

| You want | Use |
|---|---|
| Keep collecting from remote targets when the Agent that polls them fails | High availability data collection (this page) |
| Keep storing and querying metrics when a Parent fails | [Clustered Parents](/docs/observability-centralization-points/metrics-centralization-points/clustering-and-high-availability-of-netdata-parents.md) |

The two work together: pollers in a group usually stream to a cluster of Parents.

## How it works

```mermaid
flowchart LR
    T("Shared targets<br/>routers, databases, APIs")
    A("**Poller A**<br/>active member")
    B("**Poller B**<br/>standby member")
    P("Netdata Parents")
    A -->|collects| T
    B -.->|takes over when A fails| T
    A <-->|group traffic, one port, encrypted| B
    A & B -->|stream| P
```

- **Group.** Agents that share jobs form a high availability group. Each Agent in it is a *member*. The group is
  configured on every member, in `ha/group.conf` or in the High Availability tab of the Agent's Dynamic Configuration.
- **Roles.** The members elect one *active* member; the others are *standby*. A member that has just started, or
  that sees no active member, is *pending* until the election ends.
- **Units.** Each shared job belongs to a *unit*, the thing one member collects at a time. Jobs that write the same
  virtual node are one unit, so they move together.
- **Ownership.** The active member collects the units it has. A standby member can own a unit the active member
  lacks. Check `Owner` in the Units view of `ha-status`.
- **Takeover.** When the active member fails or stops, another member takes over and starts the shared jobs it
  already has. A member that returns stands by.
- **Members do not copy configuration.** Each member collects only the jobs configured on it.

The `ha.plugin` plugin does the coordination. It runs inside the Agent and talks only to the other members and to the
Agent's own collection plugins.

## Requirements

- **The plugin on every member.** On most distributions the native packages install `netdata-plugin-ha` with
  `netdata`. Where it is missing, install it (`sudo apt install netdata-plugin-ha` or
  `sudo dnf install netdata-plugin-ha`). The static, Docker and Windows installers include it.
- **The same Netdata build on every member.**
- **The same jobs on every member.** Netdata does not distribute configuration between members. Every member that
  should be able to collect a shared target needs the same job, with the same identifying values (see
  [Share jobs](#share-jobs)). A target configured on one member only is collected by that member only, and has no
  failover.
- **One open port.** Each member listens on one port that you choose, for UDP and TCP. Allow it inbound from the other
  members only. On Linux open it in your firewall. On Windows the installer adds an inbound rule for `ha.plugin.exe`
  that allows any address; an Agent update restores the rule if you change it, so restrict access with your own
  rules or network firewall.
- **Docker.** Use host networking, or publish the port for UDP and TCP and set `advertise` to the address the other
  members reach.
- **A shared key.** All members of a group use the same 32-byte key. Keep it in a file and reference it with a
  [secret reference](/src/collectors/SECRETS.md). Each member uses its own absolute path to the file.
- **Netdata Cloud for operator actions.** The Functions that move or hold a member need permission to edit the
  Agent's configuration, which a signed-in Netdata Cloud user with that role has.

## Set up a group

1. Generate the key once, and give every member the same key in a file only the Agent can read. Each command block
   first creates the empty file with that access, and writes the key only if that succeeded. On the other members,
   copy the key file over and use it in place of the generated key, as shown below each block.

   On Linux, the file belongs to the `netdata` user with mode `0400`:

   ```bash
   sudo install -m 0400 -o netdata -g netdata /dev/null /etc/netdata/ha-pollers.key &&
     openssl rand -base64 32 | sudo tee /etc/netdata/ha-pollers.key >/dev/null
   ```

   On the other members, replace `openssl rand -base64 32` with `cat` and the path of the copied file, then delete
   the copy. A static install keeps its configuration in `/opt/netdata/etc/netdata`: there, use
   `/opt/netdata/etc/netdata/ha-pollers.key` in these commands and in `key`.

   On Windows, the Agent service runs as Local System. In PowerShell as administrator, create the file readable by
   that account and by administrators only:

   ```powershell
   $KeyFile = 'C:\Program Files\Netdata\etc\netdata\ha-pollers.key'
   if (New-Item -ItemType File -Path $KeyFile) {
       icacls $KeyFile /inheritance:r /grant:r '*S-1-5-18:(R)' '*S-1-5-32-544:(F)'
       if ($?) {
           $bytes = New-Object byte[] 32
           [Security.Cryptography.RandomNumberGenerator]::Create().GetBytes($bytes)
           [IO.File]::WriteAllText($KeyFile, [Convert]::ToBase64String($bytes))
       }
   }
   ```

   The block stops with an error when the file already exists, because an existing file keeps the access it was
   given before. To replace a key, delete the old file first.

   On the other members, replace the three lines inside the inner `if` with
   `[IO.File]::WriteAllText($KeyFile, [IO.File]::ReadAllText('<copied file>').Trim())`, then delete the copy. The
   Agent ignores spaces and line endings around the key, but not the byte order mark or UTF-16 that `Out-File` and
   `>` can write, so write the file this way.

2. On every member, edit `ha/group.conf` with `sudo ./edit-config ha/group.conf` in the
   [Linux config directory](/docs/netdata-agent/configuration/README.md#locate-your-config-directory).
   On Windows, run
   `powershell.exe -NoProfile -ExecutionPolicy Bypass -File "C:\Program Files\Netdata\usr\libexec\netdata\edit-config.ps1" ha/group.conf`;
   it asks for administrator approval and copies the stock file the first time. See
   [Working with Netdata on Windows](/packaging/windows/WINDOWS_INSTALLER.md#working-with-netdata-on-windows).

   Add the same group on every member. Use the local path to the key file in each member's `key` reference.

   ```yaml
   jobs:
     - name: pollers
       listen: 0.0.0.0:7950
       peers:
         - 192.0.2.10
         - 192.0.2.11
       key: ${file:/etc/netdata/ha-pollers.key}
   ```

   On Windows, name the file without quotes: `key: ${file:C:\Program Files\Netdata\etc\netdata\ha-pollers.key}`.

   - `name` is the group name: lowercase letters, digits, `_` and `-`, starting with a letter or digit. Windows device
     names such as `con` or `nul` are refused.
   - `listen` is the address and port this member listens on. There is no default port.
   - `peers` lists every member, including this one. Each member skips its own address.
     Prefer the address each member advertises in `ha-status`. An alternate address, such as loopback for two
     containers sharing the host network, must consistently reach the same member. Once the Agent verifies the
     member there, it uses the advertised address to monitor it. If the member fails or leaves, the Agent retries
     the configured address.
   - `advertise` is needed only when the others reach this member at another address than it listens on (a
     wildcard `listen` on a host with several addresses, or a translated address).

3. Restart the Agent to load the file. A group added in Dynamic Configuration starts at once.
4. Open the `ha-status` Function on any member. Every member should be `alive`, with one `active`.

The [integration page](/src/go/plugin/ha/collector/group/integrations/high_availability_group.md) lists every option,
including the timing options `hold_down` and `failure_timeout`. Use the same timing values on every member.

## Share jobs

A job joins the group with its `ha` option. It works in collector job files, as a module default at the top of a job
file, on a virtual node, in a service discovery template, and in the High availability section of the Dynamic
Configuration forms that have one. A module default reaches only the jobs of its own file; jobs added in Dynamic
Configuration or by service discovery need their own `ha`.

```yaml
jobs:
  - name: core-router
    hostname: 192.0.2.1
    community: example-community
    ha:
      enabled: yes
```

| Key | Meaning |
|---|---|
| `enabled` | `yes` shares the job; an explicit `no` keeps it local even when a module default shares it. |
| `name` | Optional. Names the unit yourself. Jobs with the same `name` move together. Set it the same on every member. |
| `group` | Optional. The group to use when this Agent runs more than one. Left empty while several groups run, or naming a group that is not running, the job collects on every member. |

How a job's unit is identified decides which jobs on different members are the same:

- A job that reports into a virtual node belongs to the node's unit. Set `ha` on the virtual node; a job that
  references a virtual node and sets `ha` itself is rejected. Every job of a shared virtual node moves with it. A
  shared virtual node also needs `stale_after`, so the member that stops collecting takes the node offline.
- For every other job, the `ha` option on its collector's integration page states what identifies the job; write
  those values the same way on every member.
- `ha.name`, on the job or on its virtual node, overrides all of these.

Jobs created by service discovery are shared when the discovery pipeline's template renders an `ha` option into them.
Every member runs discovery independently. If members discover different targets, their lists of units can differ.

Compare the Units view of `ha-status` with your list of targets. For each unit, check that `Candidates` includes
every member you expect to collect it. A unit with one candidate has no failover, and the `ha.unit_issues` chart
counts it as `single_candidate`.

## What to expect

These times were measured in a lab with the default timings (`failure_timeout` 5 s, `hold_down` 10 s), groups of two
and three members and jobs collecting every second. They show what to expect, not a guarantee.

| Event | Another member takes over | All shared jobs collect again |
|---|---|---|
| The active member's host is lost | about 13 s | about 16 s |
| The active member's network is lost | about 13 s | about 19 s (16 to 33 s) |
| The active member's Agent is killed | about 10 s | about 15 s |
| `ha-standby` on the active member | 10 to 11 s | |
| The active member's Agent is restarted | about 10.5 s | |

- **Timing options.** A failed active member is usually replaced within `failure_timeout` plus `hold_down` and a
  fraction of a second. While a higher-ranked member also waits to take over, a member waits up to twice `hold_down`
  before it does. With `hold_down` 30 s, the same host loss took about 33 s.
- **No failback.** A member that returns stands by. In the lab, the old active member stopped polling targets it
  shared with the new active member within about 2 s of the network healing.
- **Start-up.** When members start together, shared jobs wait for the election, at most twice `hold_down` (20 s with
  the defaults). In the lab, members started together waited 8 s and members started a few seconds apart up to 18 s.
- **Plugin restarts.** When `ha.plugin` or a collection plugin on the active member stops or crashes and the Agent
  restarts it, the same member stays active: no takeover, and shared jobs miss at most about 10 s.
- **Parents.** A Parent accepts a moved virtual node from its new member about 30 to 36 s after the move, and up to
  two minutes when the new member's first connection is refused. After replication the stored gap per node is about
  the failover time plus one collection interval, 15 to 18 s.
- **Alerts.** `ha_peer_unreachable` raises about 45 s after a peer goes silent and clears within about 15 s of its
  return. `ha_units_without_owner` stays quiet through failovers, elections and restarts.

## Network partitions

When the network splits a group, each side that sees no active member elects its own. Both sides then collect the
targets they share: **a partition gives one collecting member on each side**. This keeps collection going on both
sides, at the cost of duplicate collection.

- Each side raises `ha_peer_unreachable` for every configured peer it no longer reaches.
- Both sides stream the virtual nodes they collect. A Parent stores one stream per node at a time.
- When the network heals, one active member keeps the role and the others stand by. In the lab one member collected
  again about 3 to 5 s after the heal.

To stop one side collecting the group's coordinated units during a long split, run `ha-standby` on each member
on that side. Release them with `ha-resume` when the network heals.

## Operate a group

The Agent's Functions view shows these four Functions while at least one high availability group is running.
A group in forced standby still counts. If the only group stops, the Functions disappear until a group starts again.

| Function | What it does |
|---|---|
| `ha-status` | Lists every member of every group on this Agent with its role, or, in the Units view, each unit the group knows about with its owner and candidates. |
| `ha-takeover` | Makes this member active and ends any hold on it. The previous active member stands by when it sees the change, about a second later. |
| `ha-standby` | Puts this member in forced standby. It gives up all units the group coordinates and takes no part in elections until `ha-resume` or `ha-takeover`, even across restarts. |
| `ha-resume` | Ends a hold. The member stands by, or joins the next election; it never becomes active at once. |

- **When jobs switch.** Collection plugins check ownership at each lease renewal, every 5 s by default.
  If a unit's last lease expires, the first renewal can return `PENDING`. Jobs keep their previous state
  until the plugin receives the new decision on a later renewal.
- **Single member.** In a group of one, forced standby stops coordinated collection. With `ha-resume`, the
  member waits one hold-down (10 s by default) before becoming active. `ha-takeover` makes it active immediately.
- **Planned handover.** Holding the active member first leaves a gap during the hold-down, about 10 s by default.
  1. If the new member is in forced standby, run `ha-resume` on it so it can appear under `Candidates`.
  2. In the Units view of `ha-status`, check that `Candidates` lists the new member for every unit you want to
     move. If only the old member has a unit, taking it offline leaves that unit uncollected.
  3. Run `ha-takeover` on the new member and verify that `Owner` lists it for each unit.
  4. Confirm that each job produces fresh samples on the new member before stopping the old one. Polling can
     briefly overlap or pause during the switch.
- **Access.** `ha-takeover`, `ha-standby` and `ha-resume` need permission to edit the Agent's configuration, which
  only a signed-in Netdata Cloud user with that role has. A member you can reach only on the host, for example over
  SSH, cannot be held, resumed or promoted from there.
- **Choosing the group.** Each operator Function asks for a target group. The default, None, changes nothing and
  lists the groups. A chosen group applies once; the page refreshes without repeating it. Choose the group again to
  repeat the request.

## What a standby member still does

When every member has the same units, coordinated jobs on standby members wait. If the active member lacks a unit,
a standby member can own it. For example, if A is active and only B and C discover a router, one of those two
members polls the router while remaining on standby.

A member in **forced standby** gives up all units the group coordinates. Jobs running without coordination can
still collect, for example when the group exceeds its [size limit](#limitations).

Three other activities continue on every member.

- **Service discovery** runs on every member, including SNMP network scans at start and at every rescan.
- **SNMP virtual node identity.** A member reads the device's system information for a shared SNMP-mode virtual node
  at start, every hour, every 10 s while that fails, and after an edit of its SNMP settings.
- **SNMP trap listeners.** Trap listener jobs (`snmp_traps`) are not shared: every member that runs one receives
  traps, so send each device's traps to every member. Only the member that collects the device's SNMP job attributes
  its traps to the device's node. The other members record them under the listener job's own node, and a takeover
  moves the attribution with the device.

Plan device access lists and rate limits for every member, not only the active one.

## Limitations

- **A plugin killed with `kill -9`.** A plugin killed with SIGKILL (for example by the out-of-memory killer) is not
  started again until the Agent restarts. When it is `ha.plugin` on the active member, another member takes over and
  the jobs on the killed member keep collecting too, so both collect until then. When it is the collection plugin,
  its shared jobs stay uncollected for about 28 s, until another member takes them over.
- **Members that stream to each other.** When members stream to each other, the member that takes over a virtual node
  can lose that node's stream. Stream every member to Parents outside the group.
- **Nothing fences a member.** A collection plugin keeps its last answer while `ha.plugin` on its member is down or
  unreachable, so a member cut off from its own plugin can keep collecting.
- **Jobs without a virtual node change node.** Their charts belong to the Agent that collects them, so a takeover
  moves them to another node: their history splits and their alerts start again on the new node. Report shared
  targets into a virtual node to keep one node.
- **Nodes known only when a job collects.** A node that a collector creates only while it collects, without a
  configured virtual node, is not checked for jobs that write it from different units and is not reported to the
  group.
- **Size.** Each member can coordinate up to 10,000 distinct units per group. Jobs in the same unit count once.
  Existing units stay coordinated. On a member at capacity, jobs for additional units collect without coordination,
  even in forced standby. Several members can then poll the same target. Check the Agent logs for
  `collecting without coordination`. If every member refuses a unit, it is missing from `ha-status`. Plugins retry
  automatically. Coordination resumes on each member as space becomes available there.
- **Trust.** Every holder of the key is a trusted member: it can claim the active role and change what the group
  sees. Protect the key like a password. If a key holder exhausts the takeover epoch (the job error
  `takeover epoch is exhausted`), stop the group on every member, delete its state file (`ha/<group>.json` under the
  Agent's library directory), rotate the key, and start the group again.

## Alerts

| Alert | Raised when |
|---|---|
| `ha_peer_unreachable` | A configured peer stays unreachable for 30 s, or no member matches the entry. |
| `ha_multiple_active_members` | Several active members stay visible, usually members of different builds. |
| `ha_units_without_owner` | Some shared targets have had no collecting member for longer than an election takes. |
| `ha_forced_standby` | This member is held with `ha-standby`. |

To ride out longer network glitches, raise `hold_down` on every member; failovers then take longer by the same time.
Override an alert as for any stock alert ([alert configuration](/src/health/REFERENCE.md)).

## Troubleshooting

| Symptom | Cause | Fix |
|---|---|---|
| `ha-status` shows a member alive and a separate `failed` row for its configured address | The Agent could not verify the member at that address | Use the member's advertised `Address` from `ha-status`. Check for different builds or blocked TCP or UDP traffic between members. |
| Every member is `active` and shows its peers as failed | The port is closed between members, or the members use different keys | Open the port for UDP and TCP; use the same key file on every member |
| The `Status` column shows `no private IP address found` | `listen` is a wildcard on a host with only public addresses | Set `advertise` to the address the others reach |
| Two members collect the same target | The jobs identify different units, a member has reached the [unit limit](#limitations), or a member has no running `ha.plugin` or no such group and collects within about 60 s | Use the same identifying values or `ha.name` on every member. Check that the group is running and check the logs for refused units. |
| A target has no owner | Every member that has it is held, or no active member is visible | Run `ha-resume` on a held member, or check the members in `ha-status` |

The [integration page](/src/go/plugin/ha/collector/group/integrations/high_availability_group.md) lists the
configuration errors and their fixes.
