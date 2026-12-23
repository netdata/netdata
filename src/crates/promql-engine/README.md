# Netdata PromQL engine

The PromQL engine of the Netdata Agent: a parser and an evaluator that give the answers of a pinned Prometheus release,
and the Prometheus HTTP API over them. The Agent's C code gives each request to the crate in one call. It supplies the
metadata and the paged samples, and delivers the answer.

The crate is a member of the Cargo workspace in `src/crates`. Run the commands below from `src/crates/promql-engine` in
the Netdata checkout. The [Agent installation guide](../../../tests/promql-integration/GETTING_STARTED.md) covers the
live API.

- Build: `cargo build --locked`.
- Test: `cargo test --locked --features fixtures -p netdata-promql-engine -p go-regex -p go-std`.
- Design: [design decisions and contracts](tests/promql-conformance/DESIGN.md).
- The interface with C: [src/agent/interface.rs](src/agent/interface.rs), and
  [who owns what](tests/promql-conformance/DESIGN.md#the-boundary-with-the-agent).
- Qualification: [conformance guide](tests/promql-conformance/README.md).

The default feature profile follows the pinned stable Prometheus server. Optional parser and evaluator features
come from the Agent's configuration. Raw samples stay paged across metrics and time. Exact `quantile_over_time` and
`mad_over_time` rank the current window in replay passes. Only when the ranks cannot select the value do they sort
the float values of the window in memory. The engine counts samples and work. It sets no limits on them.

Requests keep the nanosecond clocks of the pinned server beside its millisecond sample grid. Discovery visits one series
at a time and reads no samples.

Basic query statistics report actual execution phases, Prometheus's counts of queryable and read samples, and
the peak of owned sample values. They use fixed-size observations; per-step arrays remain disabled.

Ordinary Rust panics do not reach the C code. Build the library with `panic=unwind`, including size-optimized builds:
the workspace's `release-min` profile aborts on panic, so set `CARGO_PROFILE_RELEASE_MIN_PANIC=unwind` for it.
Rust 1.91 or later is required. Registry dependencies are locked; builds need an existing Cargo cache or network access.

[IMPORT.json](IMPORT.json) binds the historical extraction to the original Netdata source paths and hashes. The
extracted library history is retained in Netdata's Git history. Historical qualification keeps its actual source and
binary identity; relocating a file does not turn an earlier execution into a new qualification run.

The library is GPL-3.0-or-later. [NOTICE](NOTICE) and the accompanying licenses retain upstream attribution.
