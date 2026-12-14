# Collection Ownership Architecture

This guide describes how a collection plugin learns whether this host collects a unit that several hosts can collect,
and the rules the two sides of that exchange follow. Read it top to bottom; the reference tables at the end are for
coming back later.

The wire layout is not repeated here. It is the netipc codec contract `docs/codec-collection-ownership.md` in
`netdata/plugin-ipc`, whose Go module `github.com/netdata/plugin-ipc/src/go` this package requires. This guide owns the
Netdata rules on top of it.

**Path convention.** Code references are relative to `src/go/pkg/ownership/`, except those starting with `pkg/`, which
are relative to `src/go/`.

## Contents

**Orientation**: [Short Version](#short-version) | [The Big Picture](#the-big-picture)

**Journeys**: [A Unit's Life](#a-units-life) | [Without An Answer](#without-an-answer) |
[Release And Shutdown](#release-and-shutdown) | [Provider Restart](#provider-restart)

**Reference**: [Units](#units) | [Answers And Consumer Actions](#answers-and-consumer-actions) |
[Timing](#timing) | [Consumer Rules](#consumer-rules) | [Provider Rules](#provider-rules) |
[Transport](#transport) | [Package Map](#package-map) | [Validation](#validation)

## Short Version

- A **consumer** is a collection plugin process (`go.d`, `ibm.d`, ...). Some of its jobs collect a unit that other
  hosts can also collect, for example one SNMP device polled from two hosts.
- A **provider** is the local process that decides which host collects each unit. The contract does not say how it
  decides.
- The consumer sends every unit it holds to the provider every few seconds, on the `collection-ownership` netipc
  service in the Agent run directory. Each request is also the lease heartbeat: a unit the consumer stops renewing
  stops counting for this host after one lease.
- The provider answers each unit with `OWNED` (collect), `STANDBY` (do not collect), `PENDING` (not decided yet) or a
  reason why coordination does not apply to it.
- A unit awaiting its first decision collects after 60 s without a reply. Once the provider decides, an outage
  leaves the unit on that decision.

## The Big Picture

```mermaid
flowchart LR
    subgraph consumer["Collection plugin (consumer)"]
        jobs["Jobs with a unit"] --> c["Consumer"]
    end
    subgraph provider["Provider process"]
        s["Server adapter"] --> p["Provider logic"]
    end
    c -- "every renew interval: units, intent, collecting bit" --> s
    s -- "one answer per unit, lease and renew timing" --> c
    c -- "decision changes" --> jobs
```

- One consumer per plugin process, with a random `consumer_id` per process start. The provider keeps one lease per
  consumer and unit, so two plugins that hold the same unit do not end each other's lease.
- Requests and answers are the netipc request/response pattern: the provider never pushes. A consumer learns of a
  takeover at its next renewal.

## A Unit's Life

1. A job that collects a coordinated unit calls `Consumer.Set(key, unit)`, which returns the job's decision: standby
   for a new unit, the unit's current decision when another job already holds it.
2. The consumer sends the new unit at once and renews every unit every renew interval. When a unit enters
   `PENDING`, the consumer schedules one early renewal of the whole set about a second later. All newly pending
   units share that pass. Repeated `PENDING` replies use the regular interval.
3. Each answer is applied by the rules in [Answers And Consumer Actions](#answers-and-consumer-actions). When a job's
   decision may have changed, `OnChange(key)` tells the plugin. It carries no decision, because a `Set` or `Remove`
   can race with it. The `Consumer.Decision(key)` read that starts or stops the job MUST be serialized with the job's
   `Set` and `Remove` calls (in the go.d job manager, the job's lane, and the gate's lock for the reload sweep's
   `Remove`); a read from any other goroutine is only a hint.
4. The plugin reports what it actually collects with `SetCollecting`. The provider gets it as the `collecting` bit at
   the next renewal; a restarted provider can use it to keep ownership where it is. A job moved to another unit starts
   as not collecting.
5. Several jobs may hold the same unit: the consumer sends it once, with the `collecting` bit set when any of them
   collects it. Once the last job leaves, an in-flight reply for that registration cannot decide a new one
   with the same group and ID.

## Without An Answer

| Situation | Consumer does |
|---|---|
| Unit added, no reply yet | Stays in standby for 60 s from addition, then collects |
| Only `PENDING` replies so far | A reply by the deadline restarts the 60 s grace for that unit. A later `PENDING` starts collection and notifies the jobs before the next batch |
| Provider replies `PENDING` after collection started or a decision arrived | Keeps the current decision |
| Provider unreachable after a decision | Keeps the decision indefinitely and retries, even if the latest reply was `PENDING` |
| Endpoint rejects the handshake (another token, for example a provider left from a previous Agent run) | Same as unreachable; the next cycle connects with a new session |
| Provider answers `NO_GROUP` or `INVALID_UNIT` | Collects and logs an error: coordination is not in force for the unit |
| Unit breaks the grammar or a length limit locally | Not sent; collects and logs an error |

The grace period measures silence per unit. During an election a responsive provider can keep a new unit in standby
for longer than 60 s. An outage can cause duplicate collection if a peer owns the unit when the grace expires.
The next `OWNED` or `STANDBY` decides whether collection continues.

A provider cannot know when its configuration is complete: it may arrive with no end marker. A provider therefore
keeps a start window: within it, a group it cannot route yet is answered `PENDING`, never `NO_GROUP`, so a consumer
does not collect a unit of a group that is still loading. An empty group is routed as soon as exactly one group runs,
and answered `NO_GROUP` as soon as more than one does, since further groups cannot make it unambiguous again. A unit
with an empty group can therefore be answered for the first group that runs and get `NO_GROUP` once a second one runs.

## Release And Shutdown

- `Consumer.Remove(key)` drops a job. When it was the last job of its unit, the consumer sends a `RELEASE` for the unit
  at once, and the provider ends that consumer's lease. This is for a job that is removed or disabled, so another
  host can take over without waiting for the lease to run out.
- A release that cannot be sent is retried until the lease it would end has run out anyway, then dropped.
- `Consumer.Run` returns when its context ends **without releasing anything**: when a plugin restarts within one lease,
  its old leases keep its units on this host. The restarted plugin is a new consumer, so its jobs start in standby until
  the provider decides or the grace expires.
- A consumer opens its session only while it has a unit or a pending release, so a host without coordinated units
  opens no session.

## Provider Restart

- Every answer carries `provider_instance`, random per provider start. A change means the provider restarted; the
  consumer logs it and carries on.
- A restarted provider gets every consumer's full state at their next renewal, including the `collecting` bits.
- Under at-least-once calls a request may be handled twice. Every item states the consumer's full current state for
  the unit, so a duplicate handled before the consumer's next request leaves the same state, apart from measuring a
  renewed lease from the later handling. A stale duplicate renewal handled after a release starts a lease again, which
  ends after one lease.

## Units

- Identifier: `<type>:<value>`, type 1 to 16 lowercase ASCII letters, value not empty, at most 255 bytes, no NUL
  (`ValidUnitID`). The provider treats it as an opaque key and MAY reject types it does not accept.
- Group: 0 to 64 bytes. Empty means the provider's only group, so the empty group and the group's explicit name are
  one unit on the host; a provider with more than one group, or with none once its start window is over, answers
  `NO_GROUP` to an empty group. The consumer does
  not know the two spellings are one group: it sends them as two units, and the provider keeps a lease holder per
  spelling (see [Provider Rules](#provider-rules)), so a release through one spelling never ends what a job renews
  through the other.
- Labels: `module` (1 to 64 bytes) and `job` (1 to 255 bytes) name the job for operators; `node_id` is the node the job
  reports into, all zero when the consumer does not know it. Labels do not identify the unit; the last writer wins.
  - A unit reports the labels of its job with the smallest key, whatever order its jobs were added in, so consumers
    of one configuration report the same job. Its jobs can write different nodes (one manual name across vnodes or
    devices), so a unit carries one representative `node_id`: the first node a job knows, in key order. A job that
    does not know its node yet never hides a node another job of the unit knows. The high availability group's
    shared-node warning covers only that node.
- Identifiers and labels are shown to operators and are not confidential. A consumer MUST NOT put a secret or
  credential into them and does not copy a target address into them in clear. They hold names as written (plugin,
  module, job, a manual unit name), node GUIDs and target hashes:
  - a name is the operator's choice, so a job or unit named after a host shows that host;
  - a hash derived from configuration (a target hash, a node GUID derived from a hostname) is unkeyed, so it keeps an
    address out of view but confirms a guess of it.

## Answers And Consumer Actions

| Answer | Meaning | Consumer action |
|---|---|---|
| `OWNED` | this host collects the unit | collect |
| `STANDBY` | another host collects it | do not collect |
| `PENDING` | the provider has not decided yet | keep the current decision |
| `RELEASED` | acknowledgement of a release | forget the release |
| `NO_GROUP` | the group is unknown, or empty with zero or several groups | collect, log an error |
| `INVALID_UNIT` | the provider rejects the identifier | collect, log an error |

## Timing

| Value | Default | Owner | Rule |
|---|---|---|---|
| Lease | 30 s | provider, sent as `lease_ms` | a lease ends this long after its last renewal; at least 2 s (`MinLease`) |
| Renew interval | 5 s | provider, sent as `renew_ms` | the consumer clamps it to [1 s, lease / 2] |
| Early recheck | 1 s | consumer | one shared renewal when units enter `PENDING` |
| No-answer grace | 60 s | consumer | silence since addition or the last `PENDING` before the first decision |
| Call timeout | 5 s | consumer | bounds one call |

With the defaults a consumer crash moves its units after about 30 s, a plugin restart keeps them on this host (its jobs
pause until a decision or fallback), and a standby consumer learns of a takeover within 5 s.

## Consumer Rules

- Send `RELEASE` when a job is removed or disabled; never on plugin shutdown.
- Renew every held unit every renew interval with its full current state.
- Split units into requests of at most `MaxRequestBytes`; never rely on overflow recovery.
- Follow the answers and fallbacks above; never stop collecting a unit because the provider is unreachable.

## Provider Rules

- Answer every consumer of a host with the same status for the same unit at the same time.
- Answer `RELEASED` to every release, also without a lease, and never to a renewal.
- Keep one lease holder per consumer, group as the consumer spells it, and unit; a holder ends `lease_ms` after its
  last renewal or at once on its release. The empty group and the explicit name of the only group are one unit: it
  counts as present on this host while any holder of it is alive, through either spelling, and its lease ends only
  when the last holder is gone.
- Apply a lease of at least `MinLease` (2 s). The consumer keeps its renew interval between 1 s and half the lease,
  so a shorter lease would leave less than one renewal of margin.
- Treat labels and `node_id` as last-writer-wins. `lease_ms` and `renew_ms` MAY change between answers.
- Keep a start window after the provider starts, long enough for its saved configuration to be applied. Within it,
  answer `PENDING`, never `NO_GROUP`, to a group that cannot be routed yet. Route an empty group as soon as exactly one
  group runs; answer `NO_GROUP` to it once more than one does.
- The server calls `Provider.HandleOwnership` from one goroutine per session: implementations are safe for
  concurrent use.
- The server adapter checks each reply against its request and fails the consumer's call when the provider instance
  is zero, the lease is not a whole number of milliseconds of at least `MinLease`, the renewal is not a positive whole
  number of milliseconds within the lease, the status count differs from the item count, a status is unknown, or a
  release is not answered `RELEASED` (or a renewal is). The other rules, such as the same answer to every consumer of
  a host, are the provider's to keep.

## Transport

- netipc service `collection-ownership`, method `COLLECTION_OWNERSHIP` (code 6), endpoint in the Agent run directory.
- Baseline profile only: low-rate local traffic needs no shared-memory regions.
- Both sides configure the same limits: request payload `MaxRequestBytes` (64 KiB), response payload
  `MaxResponseBytes` (16 KiB, enough for the reply to any request that fits).
- Server session limit `ServerWorkers` (32): the consumer plugins of a host, diagnostics clients, and the overlap
  while a consumer reconnects.
- The run directory and auth token come from `pkg/netipcenv`, which matches the C helpers, so Go and C processes of
  one Agent run meet on the same endpoint.

## Package Map

| Path | Holds |
|---|---|
| `ownership.go` | service name, timing and transport constants, `Status`, `Unit` and its validation |
| `consumer.go` | `Consumer`: job registry, renewal loop, answer and fallback rules, release |
| `provider.go` | `Provider` interface, `Request`/`Reply`, `Server` adapter and reply checks |
| `memory_provider.go` | `MemoryProvider`: in-memory provider for tests |
| `pkg/netipcenv` | run directory and auth token |
| `github.com/netdata/plugin-ipc/src/go/pkg/netipc/service/collection_ownership` | typed netipc client and server (required module) |

## Validation

Run the commands from `src/go`.

- `go test -race -count=1 ./pkg/ownership/ ./pkg/netipcenv/`: contract types, provider, and consumer behaviour over
  the real transport (UDS, named pipes on Windows), including a session for one more consumer than a host's consumer
  plugins.
- `go test -tags soak -run Soak ./pkg/ownership/`: about a minute of provider restarts under renewing consumers;
  consumers reconnect, keep their decisions while the provider is down, and leave no goroutine behind.
- Windows: CI runs the tests of both packages on Windows too (the repository's
  `.github/scripts/go-windows-test-packages.py` selects them). The pipe name hashes the run directory string, so both
  sides use `NETDATA_RUN_DIR` verbatim.
