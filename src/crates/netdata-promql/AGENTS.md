# Rules for the crate `netdata-promql`

This directory is part of the Netdata repository. Follow the root [AGENTS.md](../../../AGENTS.md) and
[src/crates/AGENTS.md](../AGENTS.md).

The crate joins the PromQL engine and the Agent, and is the static library that the Agent links. PromQL itself is in
[promql-engine](../promql-engine). The safe types over the Agent's data are in [netdata-agent](../netdata-agent).

## Scope

The [boundary with the Agent](../promql-engine/tests/promql-conformance/DESIGN.md#the-boundary-with-the-agent) is one
call. Keep it one: the crate exports `netdata_promql_respond` and nothing else. The one exception is
`src/agent_tests.rs`, for tests inside the Agent, which exists only with the feature `agent-tests`.

- You MUST define every type of this call in `src/interface.rs` only. The build makes the C header from it: never write
  or edit a header.
- `src/agent` has the Agent's data as a data source of the engine. It MUST NOT use `src/http`.
- `src/http` has the Prometheus HTTP API: form, status codes, JSON. It MUST NOT use `netdata-agent`. From `src/agent` it
  takes only plain types (`Reading`, `Description`, `Usage`), and otherwise works over its trait `Store`.
- `src/entry.rs` joins the two.
- You MUST NOT declare a C function here. What `netdata-agent` lacks belongs there, by
  [its rules](../netdata-agent/AGENTS.md).
- You MUST use only the public API of the engine; the plain build checks it. What another user of the engine would need
  too belongs in the engine, by [its rules](../promql-engine/AGENTS.md). Tests may use the engine's `fixtures`.
- The stop flag of a request is valid only during the call. You MUST NOT keep a `Control` or a `Cancellation` after it,
  or set the flag from here.

Before you change the HTTP API, the interface or the statistics, read
[the conformance workflow](../../../.agents/skills/tests-promql-conformance/SKILL.md).

## Code rules

The [code rules of the engine](../promql-engine/AGENTS.md#code-rules) for unused code hold here too. The one root is
`netdata_promql_respond`: a development build fails on code that it does not reach.

## Commands

Run these from this directory. The rule of the engine about release builds holds here too.

- Build: `cargo build --locked`.
- Tests: `cargo test --locked`. They need no Agent: `netdata-agent` has a fake one.
- Compatibility with Prometheus: [the conformance suite](../promql-engine/tests/promql-conformance/README.md) of the
  engine also checks the parameters and the number texts of the HTTP API.
- After a change of `src/agent`, build the Agent and run `tests/promql-integration`.
