# High availability decision core

This package decides, for one member of one high availability group, which member is active and which member owns
each ownership unit. It is the policy of the coordinator in one place: the code around it carries messages, keeps
time and stores state, and this package turns what a member sees into what it does.

## Short version

- Several members (pollers) are configured with the same collection jobs. Each job belongs to an ownership unit, an
  opaque string. Exactly one member should collect each unit, and another should take over when it fails.
- Availability comes first. A member that sees no active member becomes active after a hold-down, even if that means
  two members are active during a network partition. The active member stays active while it is healthy: there is no
  automatic failback. When two active members see each other, the first-ranked stays active: the one with the higher
  takeover epoch, or with equal epochs the lower member ID.
- Ownership is per unit and sticky. A unit is owned by the active member if it has the unit, and otherwise by the
  member that already collects it, so a unit configured on one member only is still collected there, and a member
  that returns takes nothing back.
- An operator can hold a member in forced standby: it gives up the active role and every unit, takes no part in the
  election and is never a unit's candidate, until it is resumed or promoted. Nothing else changes for the others: a
  held member is a member nobody waits for and nobody hands a unit to.
- The core is pure: no I/O, no goroutines, no clock reads, no package-level state. The caller passes the time and
  the membership view to every call. One `Core` serves one group, so several groups run side by side in one process.

## The big picture

```mermaid
flowchart LR
    subgraph caller[Group runtime, one per group]
        peers[Peer membership]
        statefile[State file]
        ownership[Ownership service]
        timer[Timer]
    end
    core[decision.Core]
    peers -- "peers: ID, role, epoch, units and claims" --> core
    ownership -- "SetUnits(units)" --> core
    timer -- "Evaluate(now, peers)" --> core
    core -- "Decision.Self" --> peers
    core -- "PersistEpoch, Self.Epoch" --> statefile
    core -- "Owns(unit)" --> ownership
    core -- "NextEvaluation" --> timer
```

| Input | Meaning |
|---|---|
| `Config.Self` | This member's identity, unique in the group. |
| `Config.HoldDown` | How long a member waits without seeing an active member before it takes over. The caller's configuration owns the value and its bounds. |
| `Config.UnitListWait` | How long no new claim of a unit the active member lacks is made while a visible peer's unit list is missing (units rule 7). The plugin passes its failure timeout; zero means no wait. |
| `New(cfg, epoch, now)` | This member's persisted takeover epoch, and the start time. |
| `SetUnits(units)` | The units this member has: those its local consumers hold a live lease on. The caller keeps the leases (per consumer, group spelling and unit) and sets the whole list whenever it changes. |
| `Promote()` | An operator asked this member to take the active role. It also ends a forced standby. |
| `Hold()`, `Resume()`, `Held()` | An operator holds this member in forced standby, or ends the hold. Of `Hold` and `Promote` called before one evaluation, the last one counts. The caller persists the hold and applies it after `New` or `FromSnapshot`. |
| `Snapshot(now)`, `FromSnapshot(cfg, snapshot, now)` | A runtime of this member stops and another runtime of the same member in the same process replaces it (role rule 7). `FromSnapshot` reports whether it continued the snapshot or, at or past the carry-over lifetime, started `pending` with its epochs. |
| `Evaluate(now, peers)` | The peers this member sees now, each with what it last advertised: ID, role, takeover epoch, and its units, each with whether it collects it; or `UnitsMissing` when the caller has not received the peer's unit list yet. |

| Output (`Decision`) | Meaning |
|---|---|
| `Self` | What this member advertises: ID, role (`pending`, `standby`, `active` or `forced_standby`), takeover epoch, and its units sorted by ID, each with `Collecting` set when this decision makes it the owner. In forced standby it lists no units. |
| `PersistEpoch` | `Self.Epoch` changed. The caller MUST persist it before it publishes `Self`. |
| `ActiveMembers` | Every visible active member, this member included, first-ranked first; empty when this member sees none. More than one is a split. |
| `Units` | Every unit this member or a visible peer advertises, and in forced standby this member's own units too: owner (or empty) and candidates. |
| `Unit(id)`, `Owns(id)`, `Unit.SingleCandidate()` | Lookups for the ownership service's answers and the status view. |
| `NextEvaluation` | When the decision can change with no new view or unit list: a hold-down end. |

## Roles

```mermaid
stateDiagram-v2
    [*] --> pending: start
    pending --> active: hold-down passed and no pending peer ranks above,<br/>or twice the hold-down passed
    pending --> standby: an active member is visible
    standby --> pending: no active member is visible
    standby --> active: promoted
    pending --> active: promoted
    active --> standby: a higher-ranked active member is visible
    pending --> forced_standby: held
    standby --> forced_standby: held
    active --> forced_standby: held
    forced_standby --> standby: resumed, an active member is visible
    forced_standby --> pending: resumed, no active member is visible
    forced_standby --> active: promoted
```

Members advertise their role, so peers can tell a member waiting to take over (`pending`) from one that sees an
active member (`standby`). A runtime that continues another within the carry-over lifetime (role rule 7) starts in that
runtime's role instead of `pending`.

| Role | Entered when | Leaves when | Owns |
|---|---|---|---|
| `pending` | it starts; or, in `standby`, it stops seeing an active member (the hold-down starts then) | it takes over (to `active`) or sees an active member (to `standby`) | the units it collects, unless a higher-ranked member also claims them; nothing new |
| `standby` | it sees an active member; or, in `active`, it sees a higher-ranked active member | it stops seeing an active member (to `pending`) or is promoted (to `active`) | units it is chosen for by the unit rules |
| `active` | it takes over or is promoted; the takeover epoch rises | it sees a higher-ranked active member (to `standby`) or is held | every unit it has |
| `forced_standby` | an operator holds it, in any other role; the epoch does not change | it is resumed (to `standby` or `pending`) or promoted (to `active`) | nothing; peers never count it as a candidate |

## Rules

### Rank

- Members are ordered by rank: the higher takeover epoch first, then the lower member ID.
- One order serves four decisions: which active member stays after a heal, which pending member takes over, which
  collector keeps a unit that several claim, and which holder takes a unit that nobody collects.

### Role

1. A member starts `pending` at every process start, whatever its role before it stopped.
2. A `pending` member takes over when no active member has been visible for the hold-down and no visible `pending`
   peer ranks above it. A `standby` peer is not waited for: it sees an active member this member cannot see.
3. A `pending` member takes over anyway once no active member has been visible for twice the hold-down. A
   higher-ranked `pending` member that stalls cannot block the group.
4. A `pending` or `standby` member that sees an active member is `standby`.
5. An `active` member stays active until it sees an active member that ranks above it; then it is `standby`.
6. A promoted member takes over at its next evaluation, unless it is already active. A promotion ends a forced
   standby.
7. A runtime that replaces a stopped runtime of the same member in the same process (a configuration change)
   continues its role, epochs and claims when it starts within the carry-over lifetime: half the shorter of
   the two runtimes' hold-downs after the snapshot. A carried-over `pending` member waits a full hold-down from
   its start, as it has not seen any peer yet. Later, it starts `pending` with the snapshot's epochs and no
   claims. Peers start their hold-down no earlier than they see the stopped runtime leave, so with equal
   hold-downs a carried-over member has at least half a hold-down to rejoin and advertise its role before any peer can
   take over; members of a group SHOULD share one hold-down. A forced standby carries over in both cases.
8. A held member is `forced_standby` whatever it sees, until it is resumed or promoted. A resumed member follows
   rules 2 to 4 from its next evaluation: `standby` when it sees an active member, otherwise `pending` with the
   hold-down counted from the resume. It claims nothing then, so no unit moves back to it.

### Epoch

1. The takeover epoch is the epoch at which a member last became active. It is persisted and advertised.
2. On takeover the new epoch is one more than the highest epoch the member has seen since its runtime started: its
   own and every peer's. A runtime carried over under role rule 7 also keeps the highest epoch its predecessor saw.
3. The epoch never changes except on takeover, and only the member that takes over changes its own. A hold and its
   resume leave it as it is; the highest epoch seen keeps rising while a member is held.

### Units

1. A member has a unit while one of its local consumers holds a live lease on it, as the caller sets them. The leases
   are the caller's, so they outlive a runtime replacement.
2. The candidates of a unit are the visible members that have it and are not in forced standby, this member included.
   A unit only held members have has no candidate and no owner. A held member advertises no units, so its peers do
   not list a unit only it has; its own decision lists its units. A held peer's last unit list may still arrive after
   its new role, claims included; it is ignored, so it adds no unit and no candidate.
3. A member claims a unit when it advertises it as collected. Its advertisement follows its own latest decision, so a
   member claims exactly the units it owns. A member that starts claims nothing.
4. The owner of a unit is, in order:
   1. the group's active member, if it has the unit;
   2. otherwise the candidate that claims it, the first-ranked if several do (after a split or a heal);
   3. otherwise, while an active member is visible, the first-ranked candidate;
   4. otherwise nobody: with no active member visible, no member claims a unit nobody collects.
5. Ownership is sticky. A unit moves only when its owner stops being a candidate (it fails, leaves the view or loses
   the unit), when two claimants meet, or when the active member changes or starts to have the unit. The last is the
   one move without a failure or a unit list change: the active member collects every unit it has.
6. A unit with one candidate is reported as `SingleCandidate`. While an active member is visible, that candidate owns
   it; while none is, it owns it only if it already collects it.
7. While a visible peer that is not held has `UnitsMissing`, no new claim of a unit the active member lacks is made:
   such a unit keeps the owner rule 4 chooses only if that member claims it, otherwise the first-ranked candidate that
   claims it, otherwise nobody. The peer may collect a unit this member cannot see it has, or be the active member
   itself, whose units are then unknown. A unit the active member has goes to it at once (rule 4.1): no list can change
   that, and making it wait would leave the unit uncollected once its previous holder steps down. The wait ends when
   the list arrives, when the peer leaves the view, or `UnitListWait` after the first evaluation that saw the peer
   without a list; a list that never arrives does not block claims for longer. A peer that leaves the view and comes
   back without a list starts a new wait.

### Inputs

- Peer entries with an empty ID or this member's ID are ignored. Of two entries with one ID, the first-ranked is used,
  and of two that rank equal, the more advanced role (`active`, then `standby`, then `forced_standby`, then
  `pending`).
- Empty unit strings are ignored. A unit repeated in one list counts once, as claimed if any entry claims it.
- The caller passes a non-decreasing time.

## Invariants

| Invariant | Why it holds | Tested by |
|---|---|---|
| Members that see the same view decide the same active member and the same owners. | Those decisions are a function of the advertisements, claims included, and rank; a member's own claims are the ones it advertised. Maps are never iterated into the output unsorted. | `TestModel` (all members agree; repeated seeds give equal decisions) |
| Once every member runs and sees every other member, exactly one member is active within twice the hold-down plus one exchange of advertisements. | Two active members that see each other leave only the first-ranked one active (rule 5); with none, the first-ranked pending member takes over (rules 2 and 3) and the others turn `standby` (rule 4). | `TestModel`; the bound by the per-round pending check |
| No evaluating member stays `pending` for twice the hold-down. | Rule 3. | Every round of `TestScenarios` and `TestModel` |
| Once views converge, every unit has exactly one owner, and only that member claims it. | With an active member visible every unit has an owner; all members pick the same one, and each advertises its own decision. | `TestModel` |
| With no failure, membership change or unit list change, nothing moves, units the active member lacks included. | No rule depends on time except the hold-down, which only acts when no active member is visible, and the unit list wait, which only acts while a peer's list is missing; an owner keeps claiming its units, and a claim outranks a higher-ranked holder. | `TestModel` (one quiet minute after convergence), quiet steps in `TestScenarios` |
| No automatic failback, of the active role or of a unit. | A returning member starts `pending`, sees the active member and turns `standby`; role rule 5 only compares active members. A carried-over runtime keeps its role only within the carry-over lifetime, before any peer can take over (rule 7). A returning member that starts `pending` claims nothing, so the units it collected stay with the members that took them. | `TestScenarios` (the old owner restarts; a higher-ranked holder returns), `TestModel` (the first-ranked member that is not active crashes and returns) |
| The epoch is persisted before it is advertised. | `PersistEpoch` is set exactly once per epoch change; the caller contract orders the write. | `TestEvaluate`; every round of the simulated group checks that the persisted epoch equals the advertised one |
| A held member is never active, never a unit's owner or candidate in its own decision or in that of a member that has received its forced-standby advertisement, claims nothing and keeps its epoch. Until then a peer decides on its previous advertisement. | Role rule 8 comes before the other role rules; units rule 2 skips held holders before the owner is chosen. | Every round of `TestModel` and `TestScenarios`; `TestEvaluate` |
| A held member never delays another member's takeover. | Only `pending` peers are waited for (role rule 2), and a held member is never `pending`. | `TestScenarios` (a held standby member does not delay the takeover of another) |
| Once every member runs and sees every other member, exactly one member is active if any member is not held, and none if every member is held; every unit a member that is not held has gets exactly one owner. | The election and unit rules run over the members that are not held. | `TestModel` (schedules with held members, and with every member held) |
| A resumed member takes back no unit another member owns. | It claims nothing on resume (role rule 8); a unit no other candidate has gets it as owner by the ordinary unit rules. | `TestModel` (every held member is resumed after convergence), `TestScenarios` |

## Behaviour worth knowing

| Situation | What happens |
|---|---|
| Members start together | All are `pending`; the first-ranked takes over after the hold-down and the others defer, so no double activation when they see each other in time. |
| A higher-ranked member is visible but stuck | Others defer to it while it advertises `pending`, for at most twice the hold-down. |
| The active member fails | Others turn `pending`, keep the units they collect, and the first-ranked takes over after the hold-down. The units only the failed member collected have no owner until then. |
| Partition | Each side without an active member elects its own after the hold-down; both sides collect units both have. |
| Heal | The first-ranked active member (higher epoch, then lower ID) stays active and the other turns `standby` at once. That is normally the member that took over last; a member that restarted during the partition may have forgotten higher epochs and lose. A unit collected on both sides stays with the active member if it has it, and otherwise with the first-ranked collector. |
| A member starts | It claims nothing and owns nothing until it sees an active member or takes over. Units nobody owns meanwhile are answered `PENDING` by the plugin, so its consumers keep their state: units they still collect, after a restart of the coordinator alone, stay collected, and nothing new starts. A member that starts alone with plugins that start too leaves their units uncollected for one hold-down; a group without a listener promotes itself at once unless it is held (plugin `ARCHITECTURE.md`), so it has no such gap. |
| The active member's configuration changes | Its new runtime continues active with the same epoch and claims when it starts within the carry-over lifetime. Peers go `pending` when they see it leave and return to `standby` when it rejoins and advertises; the lifetime leaves it at least half a hold-down for that, and a rejoin slower than the rest of the peers' hold-down lets a peer take over, after which it turns `standby`. A replacement longer than the lifetime starts `pending` and turns `standby` if a peer took over. |
| The active member restarts | It returns `pending` and ranks first by its epoch, so it takes the role back after the hold-down if no other member took over meanwhile. When only its coordinator restarted, its plugins keep collecting through the hold-down (their units have no owner, so they keep their state); when the whole Agent restarted, its plugins start over and the gap equals the hold-down. A restart longer than the time others need to take over leaves the role with them, and its plugins stand by once it sees the active member. |
| A paused active member runs again | It trusts its view: it stays active until the view shows the member that took over, then steps down. |
| Link flaps shorter than the hold-down | Nothing moves: the hold-down restarts each time the active member is seen again. |
| Link flaps longer than the hold-down | Each flap is a partition and moves the active role; after the last heal one member stays active. |
| A member joins a running group | It may see the active member's role before its unit list. It claims nothing new until the list arrives, for at most the unit list wait, so it does not take a unit the active member collects. The active member, which may see the joining member before its list too, keeps its claims and takes the units it has at once; only a unit it lacks waits for a new owner. |
| A unit is added to two members at different times | The member that has it first owns it if it is the only candidate. If the other is the active member the unit moves to it; otherwise it stays. Both may own it until each has seen the other's list. |
| A unit the active member lacks | Its collector keeps it. When the collector fails, the first-ranked remaining candidate takes it, and keeps it when the first collector returns. |
| Handover | The promoted member takes over with an epoch above every epoch it has seen. Until the previous active member sees the change and steps down, both can claim the same units. Collection plugins learn of the change at their next renewal. |
| The active member is held | It gives up the role and its units at once. Its peers see no active member, wait the hold-down and the first-ranked takes over; units only the held member has have no owner meanwhile and after. For a planned handover, promote the target first. |
| A standby member is held | Units it collected that others also have go to their other candidates; units only it has have no owner until it is resumed. It is not waited for when the active member later fails. |
| Every member is held | No member is active and no unit has an owner. |
| A member is resumed | `standby` if it sees an active member, otherwise `pending` from the resume. A member held while it was active keeps its epoch: resumed while its peers still wait to take over, it is a higher-ranked `pending` member for them, so they defer to it and it takes the role back one hold-down after the resume. |
| A held member is promoted | The hold ends and it takes over with a higher epoch in the same evaluation. |

## Rules chosen where the policy is silent

The high-level policy (availability first, sticky active role, per-unit owners preferring the active member) leaves
the questions below open. Each is settled as follows; the alternatives were considered and not taken.

| Question | Rule | Alternative not taken |
|---|---|---|
| Tie-break between members with equal epochs | Lower member ID ranks first. | A random or configured priority. |
| Two members start together | Only the first-ranked takes over after the hold-down; others defer for up to twice the hold-down. | All take over and the heal rule resolves the split, at the cost of a double activation on every cold start. |
| Whom a pending member defers to | Only higher-ranked `pending` peers, which is why members advertise `pending` apart from `standby`. | Defer to any higher-ranked peer, which makes a member that sees only a standby peer wait twice the hold-down. |
| The hold-down value | Configuration of the caller; the core requires a positive duration. | A fixed constant. |
| Owner of a unit the active member lacks | Sticky: its collector keeps it, as advertised in each member's claims. | The first-ranked candidate recomputed from the view, which moves a unit back when a higher-ranked holder returns: a per-unit failback. |
| A peer whose unit list has not arrived | No new claim of a unit the active member lacks, for at most the unit list wait (units rule 7); claims that exist continue, and the active member takes its units at once. | Treat it as a member with no units, which lets a joining member take a unit the active member collects until the list arrives; wait without a bound, which lets a peer that never delivers its list block every new claim; or make the active member wait too, which slows every takeover and leaves a unit uncollected once its previous holder steps down. |
| Units while no active member is visible | Keep collecting what a member collects; claim nothing new, so a member that starts alone waits one hold-down. A unit without an owner tells the member's consumers to keep their state, so a coordinator restart stops nothing. | Own every unit at once, which collects twice at every start. |
| Handover | The target takes over with a higher epoch. Both members can be active until the old member sees the target and the heal rule moves it to `standby`. | A two-phase handover where the old member steps down first, which needs a confirmation message. |
| Role across a runtime replacement in one process | Continue within half the hold-down (rule 7), so a configuration change does not stop collection. | Start `pending`, which stops the units of the active member for one hold-down on every configuration change. |
| Role after a process restart | Always start `pending`; the persisted epoch makes the old active member first-ranked, so it regains the role after one hold-down if nobody took over. | Persist the role and return active at once, which collects on both members if another took over meanwhile. |
| Next takeover epoch after a restart | One more than the highest epoch seen since the runtime started (with its predecessor's, when carried over); the highest epoch seen is not persisted. | Persist it too, so a restarted member never reuses a lower epoch. |
| How an operator keeps a member out | A fourth role set by the operator, advertised so peers can show it, with the core kept through the hold so the highest epoch seen is not lost. | Advertise plain `standby` with no units, which peers cannot tell apart; or start a fresh core on resume, which forgets the highest epoch seen. |

## What peers exchange

`Member` is the whole advertisement; the peer protocol carries it unchanged and needs nothing else from the core:

| Field | Content |
|---|---|
| `ID` | The member identity. |
| `Role` | One of four values: `pending`, `standby`, `active`, `forced_standby`. Two values are not enough: a pending member defers only to pending peers, and a held member is nobody's candidate. |
| `Epoch` | The takeover epoch, an unsigned 64-bit number. |
| `Units` | Every unit the member has: its ID and one `Collecting` bit. |
| `UnitsMissing` | Not exchanged: the receiving caller sets it for a peer whose unit list it has not received yet. |

## Caller contract

- Call `Evaluate` when the view changes, after `SetUnits`, `Promote`, `Hold` or `Resume`, and at `NextEvaluation`.
- Persist a hold or its end before calling `Hold` or `Resume`; after `New` or `FromSnapshot`, call `Hold` when the
  persisted state holds one and `Resume` when it does not, so the persisted state decides over a carried-over one.
- Persist `Self.Epoch` when `PersistEpoch` is set, before publishing `Self` to peers; pass the persisted epoch to `New`
  on restart.
- Pass a monotonic time. Serialize calls: a `Core` is not safe for concurrent use.
- Answer a consumer from the decision that followed the `SetUnits` that included its unit.
- When a runtime stops, take `Snapshot` after its last evaluation and before it tells its peers that it stops; hand
  it only to a runtime of the same member in the same process, which calls `FromSnapshot` instead of `New`.

## Tests

| File | Covers |
|---|---|
| `core_test.go` | Construction, one evaluation at a time: deadlines, input normalization, epochs, step-down, stale views, hold, resume and promotion of a held member, held peers with stale claims. |
| `cluster_test.go` | A simulated group in synchronous rounds, with crashes, restarts, pauses, stalls (visible but not deciding), link cuts, holds that survive restarts and per-member unit lists; every round checks the epoch, pending-time and forced standby invariants. |
| `scenario_test.go` | Table-driven group scenarios: start alone, start together, owner loss, partition and heal, restarts, pauses, link flaps, unit list changes, handover, units the active member lacks (a returning holder, two collectors after a heal), asymmetric views, a stalled member, holds (of the active member, of a standby member, of every member), resume during an election and a partition, promotion of a held member. |
| `carryover_test.go` | `FromSnapshot` within and at the carry-over lifetime, and whether it continued, a shorter successor hold-down, an expired runtime that meets the member that took over, a snapshot of another member, the highest epoch seen kept across `FromSnapshot`, a hold kept across `FromSnapshot`. |
| `model_test.go` | Seeded random schedules (seed in the subtest name), holds and resumes included: convergence to one active member unless every member is held and one owner and claimant per unit a member that is not held has, stickiness of the role and of units the active member lacks, no failback when a member is resumed or returns, determinism. |
| `scale_test.go` | `BenchmarkEvaluateAtTheUnitLimit`: one evaluation of a member of three whose members each have the same 10,000 units. |
