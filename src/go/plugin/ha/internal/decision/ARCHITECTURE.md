# High availability decision core

This package decides, for one member of one high availability group, which member is active and which member owns
each ownership unit. It is the policy of the coordinator in one place: the code around it carries messages, keeps
time and stores state, and this package turns what a member sees into what it does.

## Short version

- Several members (pollers) are configured with the same collection jobs. Each job belongs to an ownership unit, an
  opaque string. Exactly one member should collect each unit, and another should take over when it fails.
- Availability comes first. A member that sees no active member becomes active after a hold-down, even if that means
  two members are active during a network partition. The active member stays active while it is healthy: there is no
  automatic failback. When two active members see each other, the one with the higher takeover epoch stays active.
- Ownership is per unit. A unit is owned by the active member if it has the unit, and otherwise by another member
  that has it, so a unit configured on one member only is still collected there.
- The core is pure: no I/O, no goroutines, no clock reads, no package-level state. The caller passes the time and
  the membership view to every call. One `Core` serves one group, so several groups run side by side in one process.

## The big picture

```mermaid
flowchart LR
    subgraph caller[Coordinator, per group]
        transport[Peer transport]
        store[Epoch store]
        server[Ownership server]
        timer[Timer]
    end
    core[decision.Core]
    transport -- "peers: ID, state, epoch, units" --> core
    server -- "Lease(unit, now)" --> core
    timer -- "Evaluate(now, peers)" --> core
    core -- "Decision.Self" --> transport
    core -- "PersistEpoch, Self.Epoch" --> store
    core -- "Owns(unit)" --> server
    core -- "NextEvaluation" --> timer
```

| Input | Meaning |
|---|---|
| `Config.Self` | This member's identity, unique in the group. |
| `Config.HoldDown` | How long a member waits without seeing an active member before it takes over. The caller's configuration owns the value and its bounds. |
| `Config.LeaseTTL` | How long a local consumer lease on a unit lasts without renewal. |
| `New(cfg, epoch, now)` | This member's persisted takeover epoch, and the start time. |
| `Lease(unit, now)` | A local consumer asked about `unit`. The unit is in this member's list while the lease is unexpired. |
| `Promote()` | An operator asked this member to take the active role. |
| `Evaluate(now, peers)` | The peers this member sees now, each with what it last advertised: ID, state, takeover epoch, units. |

| Output (`Decision`) | Meaning |
|---|---|
| `Self` | What this member advertises: ID, state (`pending`, `standby` or `active`), takeover epoch, sorted units. |
| `PersistEpoch` | `Self.Epoch` changed. The caller MUST persist it before it publishes `Self`. |
| `Active` | The group's active member as this member sees it, or empty. |
| `ActiveMembers`, `Split()` | Every visible active member, first-ranked first. More than one is a split. |
| `Units` | Every unit this member or a visible peer has: owner (or empty) and candidates. |
| `Unit(id)`, `Owns(id)`, `Unit.SingleCandidate()` | Lookups for the ownership server and the status view. |
| `NextEvaluation` | When the decision can change with no new view or lease: a hold-down end or a lease expiry. |

## States

```mermaid
stateDiagram-v2
    [*] --> pending: start
    pending --> active: hold-down passed and no pending peer ranks above,<br/>or twice the hold-down passed
    pending --> standby: an active member is visible
    standby --> pending: no active member is visible
    standby --> active: promoted
    pending --> active: promoted
    active --> standby: a higher-ranked active member is visible
```

Members advertise their state, so peers can tell a member waiting to take over (`pending`) from one that sees an
active member (`standby`).

| State | Entered when | Leaves when | Owns |
|---|---|---|---|
| `pending` | it starts; or, in `standby`, it stops seeing an active member (the hold-down starts then) | it takes over (to `active`) or sees an active member (to `standby`) | the units it owned when it last saw an active member, if it still has them; nothing new |
| `standby` | it sees an active member; or, in `active`, it sees a higher-ranked active member | it stops seeing an active member (to `pending`) or is promoted (to `active`) | units it is chosen for by the unit rules |
| `active` | it takes over or is promoted; the takeover epoch rises | it sees a higher-ranked active member (to `standby`) | every unit it has |

## Rules

### Rank

- Members are ordered by rank: the higher takeover epoch first, then the lower member ID.
- One order serves three decisions: which active member stays after a heal, which pending member takes over, and
  which member owns a unit that the active member does not have.

### Role

1. A member starts `pending`, whatever its role before it stopped.
2. A `pending` member takes over when no active member has been visible for the hold-down and no visible `pending`
   peer ranks above it. A `standby` peer is not waited for: it sees an active member this member cannot see.
3. A `pending` member takes over anyway once no active member has been visible for twice the hold-down. A
   higher-ranked `pending` member that stalls cannot block the group.
4. A `pending` or `standby` member that sees an active member is `standby`.
5. An `active` member stays active until it sees an active member that ranks above it; then it is `standby`.
6. A promoted member takes over at its next evaluation, unless it is already active.

### Epoch

1. The takeover epoch is the epoch at which a member last became active. It is persisted and advertised.
2. On takeover the new epoch is one more than the highest epoch the member has seen since it started: its own and
   every peer's.
3. The epoch never changes except on takeover, and only the member that takes over changes its own.

### Units

1. A member has a unit while a local lease on it is unexpired. A lease expires `LeaseTTL` after its latest renewal.
2. The candidates of a unit are the visible members that have it, this member included.
3. While an active member is visible, the owner is the group's active member if it is a candidate, and otherwise the
   first-ranked candidate.
4. While no active member is visible, the owner is the owner decided at the last evaluation that saw an active member,
   if it is still a candidate; otherwise the unit has no owner. A member that just started therefore owns nothing until
   it sees an active member or becomes active.
5. A unit with one candidate is reported as `SingleCandidate`. While an active member is visible, that candidate owns
   it; while none is, rule 4 applies.

### Inputs

- Peer entries with an empty ID or this member's ID are ignored. Of two entries with one ID, the first-ranked is used,
  and of two that rank equal, the more advanced state (`active`, then `standby`, then `pending`).
- Empty unit strings and repeated units in one list are ignored.
- The caller passes a non-decreasing time. A lease renewal older than the current one does not shorten the lease.

## Invariants

| Invariant | Why it holds | Tested by |
|---|---|---|
| Members that see the same view, with an active member in it, decide the same active member and the same owners. | Those decisions are a function of the view and rank; maps are never iterated into the output unsorted. While no active member is visible, owners also depend on what each member decided last. | `TestModel` (all members agree; repeated seeds give equal decisions) |
| Once every member sees every other member, exactly one member is active. | Two active members that see each other leave only the first-ranked one active (rule 5); with none, the first-ranked pending member takes over (rules 2 and 3) and the others turn `standby` (rule 4). | `TestModel` |
| No evaluating member stays `pending` for twice the hold-down. | Rule 3. | Every round of `TestScenarios` and `TestModel` |
| Once views converge, every unit has exactly one owner. | Owners are a function of the converged view, and the unit rules give one owner when an active member is visible. | `TestModel` |
| With no failure, membership change or unit list change, nothing moves. | No rule depends on time except the hold-down and leases, which only act when no active member is visible or a lease stops being renewed. | `TestModel` (one quiet minute after convergence), quiet steps in `TestScenarios` |
| No automatic failback. | A returning member starts `pending`, sees the active member and turns `standby`; rule 5 only compares active members. | `TestScenarios` ("owner loss, then the old owner restarts without failback") |
| The epoch is persisted before it is advertised. | `PersistEpoch` is set exactly once per epoch change; the caller contract orders the write. | `TestEvaluate`; every round of the simulated group checks that the persisted epoch equals the advertised one |

## Behaviour worth knowing

| Situation | What happens |
|---|---|
| Members start together | All are `pending`; the first-ranked takes over after the hold-down and the others defer, so no double activation when they see each other in time. |
| A higher-ranked member is visible but stuck | Others defer to it while it advertises `pending`, for at most twice the hold-down. |
| The active member fails | Others turn `pending`, keep the units they owned, and the first-ranked takes over after the hold-down. |
| Partition | Each side without an active member elects its own after the hold-down; both sides collect units both have. |
| Heal | The active member with the higher epoch stays active and the other turns `standby` at once. That is normally the member that took over last; a member that restarted during the partition may have forgotten higher epochs and lose. |
| The active member restarts | It returns `pending` and ranks first by its epoch, so it takes the role back after the hold-down if no other member took over meanwhile; the gap equals the hold-down. A restart longer than the time others need to take over leaves the role with them. |
| A paused active member resumes | It trusts its view: it stays active until the view shows the member that took over, then steps down. |
| Link flaps shorter than the hold-down | Nothing moves: the hold-down restarts each time the active member is seen again. |
| Link flaps longer than the hold-down | Each flap is a partition and moves the active role; after the last heal one member stays active. |
| A unit is added to two members at different times | The member that has it first owns it if it is the only candidate; the unit moves to the active member when that member gets it. Both may own it until each has seen the other's list. |
| A unit the active member lacks | The first-ranked candidate owns it. When a higher-ranked candidate returns, the unit moves back to it. |
| Handover | The promoted member takes over with an epoch above every epoch it has seen; the previous active member steps down when it sees it. Both collect until then. |

## Choices made where the policy is silent

Each rule below is the simplest deterministic option; the alternatives are noted for review.

| Question | Rule | Alternative not taken |
|---|---|---|
| Tie-break between members with equal epochs | Lower member ID ranks first. | A random or configured priority. |
| Two members start together | Only the first-ranked takes over after the hold-down; others defer for up to twice the hold-down. | All take over and the heal rule resolves the split, at the cost of a double activation on every cold start. |
| Whom a pending member defers to | Only higher-ranked `pending` peers, which is why members advertise `pending` apart from `standby`. | Defer to any higher-ranked peer, which makes a member that sees only a standby peer wait twice the hold-down. |
| The hold-down value | Configuration of the caller; the core requires a positive duration. | A fixed constant. |
| Owner of a unit the active member lacks | First-ranked candidate, recomputed from the view; it can move back when a higher-ranked candidate returns. | Sticky per-unit owners, which need owners to be advertised and reconciled between members. |
| Units while no active member is visible | Keep the owners last decided with an active member visible; claim nothing new. | Own nothing (a gap on healthy members), or own every unit at once (double collection at every start). |
| Handover | The target takes over with a higher epoch; the heal rule moves the old active member to `standby`. | A two-phase handover where the old member steps down first, which needs a confirmation message. |
| Role after a restart | Always start `pending`; the persisted epoch makes the old active member first-ranked. | Persist the role and resume active at once, which collects on both members if another took over meanwhile. |
| Next takeover epoch after a restart | One more than the highest epoch seen since start; the highest epoch seen is not persisted. | Persist it too, so a restarted member never reuses a lower epoch. |

## Caller contract

- Call `Evaluate` when the view changes, after `Lease` or `Promote`, and at `NextEvaluation`.
- Persist `Self.Epoch` when `PersistEpoch` is set, before publishing `Self` to peers; pass the persisted epoch to `New`
  on restart.
- Pass a monotonic time. Serialize calls: a `Core` is not safe for concurrent use.
- Answer a consumer with `Owns(unit)` from the decision that followed its `Lease`.

## Tests

| File | Covers |
|---|---|
| `core_test.go` | Construction, one evaluation at a time: deadlines, input normalization, epochs, step-down, stale views. |
| `cluster_test.go` | A simulated group in synchronous rounds, with crashes, restarts, pauses, stalls (visible but not deciding), link cuts and per-member unit lists; every round checks the epoch and pending-time invariants. |
| `scenario_test.go` | Table-driven group scenarios: start alone, start together, owner loss, partition and heal, restarts, pauses, link flaps, unit list changes, handover, units the active member lacks, asymmetric views, a stalled member. |
| `model_test.go` | Seeded random schedules (seed in the subtest name): convergence to one active member and one owner per unit, stickiness, determinism. |
