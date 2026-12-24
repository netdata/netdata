# PromQL in the Netdata Agent

This crate connects the [PromQL engine](../promql-engine/README.md) to the Netdata Agent. It is the static library
`libnetdata_promql.a` that the Agent links. The Agent's C code gives each request to the crate in one call. The crate
reads the Agent's data, and gives back the JSON of the Prometheus HTTP API.

| Part | Contents |
|---|---|
| [src/interface.rs](src/interface.rs) | The call, with the types that C and Rust share. The build makes the C header from it. |
| `src/entry.rs` | One request of the Agent, from the call to the answer. |
| `src/http` | The Prometheus HTTP API: parameters, limits, statistics, JSON and status codes. |
| `src/agent` | The Agent's data as a data source of the engine, through [netdata-agent](../netdata-agent). |

Run these commands from `src/crates/netdata-promql`:

- Build: `cargo build --locked`.
- Test: `cargo test --locked`. The tests do not need an Agent.

The [boundary with the Agent](../promql-engine/tests/promql-conformance/DESIGN.md#the-boundary-with-the-agent) tells you
which side owns what. The [operator guide](../../web/api/promql/README.md) describes the HTTP API.

An ordinary Rust panic does not reach the C code. Build the library with `panic=unwind`, also when you build for size.
The `release-min` profile of the workspace stops the program on a panic. Thus, set
`CARGO_PROFILE_RELEASE_MIN_PANIC=unwind` for it.

The library is GPL-3.0-or-later. [NOTICE](NOTICE) and the licence files keep the attribution of the code that it
derives from.
