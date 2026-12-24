# Netdata PromQL engine

A parser and an evaluator that give the answers of a pinned Prometheus release, over the data of any Rust program. The
program implements the traits in `storage` for its data. The Netdata Agent uses the engine through the crate
[netdata-promql](../netdata-promql), which has the Prometheus HTTP API and the Agent's data.

The crate is a member of the Cargo workspace in `src/crates`. Run the commands below from `src/crates/promql-engine` in
the Netdata checkout. The [Agent installation guide](../../../tests/promql-integration/GETTING_STARTED.md) covers the
live API.

- Build: `cargo build --locked`.
- Test: `cargo test --locked`. The command that also tests the crates beside it is in [AGENTS.md](AGENTS.md#commands).
- How to use the crate: `cargo doc --locked --no-deps --open`, and [a complete example](examples/in_memory.rs) that you
  run with `cargo run --locked --example in_memory`.
- Design: [design decisions and contracts](tests/promql-conformance/DESIGN.md).
- The interface with the Agent: [who owns what](tests/promql-conformance/DESIGN.md#the-boundary-with-the-agent).
- Qualification: [conformance guide](tests/promql-conformance/README.md).

The default options follow the pinned stable Prometheus server. Optional parser and evaluator features are in
`EngineOptions`. Raw samples stay paged across metrics and time. Exact `quantile_over_time` and
`mad_over_time` rank the current window in several passes. They hold the float values of a window in memory, up to 512
values, and read a larger window again for each pass. Only when the ranks cannot select the value do they sort all float
values of the window in memory. The engine counts samples and work. It sets no limits on them.

Requests keep the nanosecond clocks of the pinned server beside its millisecond sample grid. Discovery visits one series
at a time and reads no samples.

Basic query statistics report actual execution phases, Prometheus's counts of queryable and read samples, and
the peak of owned sample values. They use fixed-size observations; per-step arrays remain disabled.

A panic during an evaluation becomes an error of the query if you build the program with `panic=unwind`.
Rust 1.91 or later is required. Registry dependencies are locked; builds need an existing Cargo cache or network access.

The library is GPL-3.0-or-later. [NOTICE](NOTICE) and the accompanying licenses retain upstream attribution.
