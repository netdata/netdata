// SPDX-License-Identifier: GPL-3.0-or-later
//! The PromQL engine of the Netdata Agent and its Prometheus HTTP API, qualified against a pinned Prometheus.
//! The design is in tests/promql-conformance/DESIGN.md.

// The Agent calls one function (`agent::interface`), so the modules are private and the compiler reports
// code that it does not reach. The conformance helper programs need the Rust API and get
// public modules with the `fixtures` feature. A development build fails on such code; a release
// build only warns, so a newer compiler that finds more cannot break a packaged build.
#![cfg_attr(
    all(debug_assertions, not(any(test, feature = "fixtures"))),
    deny(
        dead_code,
        unused_imports,
        unused_macros,
        unfulfilled_lint_expectations
    )
)]

#[cfg(panic = "abort")]
compile_error!("PromQL requires panic=unwind for containment at its C boundary");

mod agent;
#[cfg(feature = "fixtures")]
pub mod base;
#[cfg(not(feature = "fixtures"))]
mod base;
#[cfg(feature = "fixtures")]
pub mod eval;
#[cfg(not(feature = "fixtures"))]
mod eval;
#[cfg(feature = "fixtures")]
pub mod frontend;
#[cfg(not(feature = "fixtures"))]
mod frontend;
#[cfg(feature = "fixtures")]
pub mod functions;
#[cfg(not(feature = "fixtures"))]
mod functions;
#[cfg(feature = "fixtures")]
pub mod histogram;
#[cfg(not(feature = "fixtures"))]
mod histogram;
mod http;
#[cfg(feature = "fixtures")]
pub mod model;
#[cfg(not(feature = "fixtures"))]
mod model;
#[cfg(feature = "fixtures")]
pub mod plan;
#[cfg(not(feature = "fixtures"))]
mod plan;
#[cfg(feature = "fixtures")]
pub mod storage;
#[cfg(not(feature = "fixtures"))]
mod storage;
#[cfg(feature = "fixtures")]
pub mod support;
#[cfg(not(feature = "fixtures"))]
mod support;
#[cfg(any(test, feature = "fixtures"))]
pub mod testing;

#[cfg(feature = "fixtures")]
pub use functions::aggregate::topk::ratio_sampler_fixture;
#[cfg(feature = "fixtures")]
pub use functions::float::{
    fixture as float_function_fixture, time_fixture as float_function_time_fixture,
};
#[cfg(feature = "fixtures")]
pub use histogram::classic::mutation::fixture as classic_mutation_fixture;
#[cfg(feature = "fixtures")]
pub use histogram::classic::replay::fixture as classic_replay_fixture;
#[cfg(feature = "fixtures")]
pub use testing::sorting::{selection_order_fixture, sort_fixture};
