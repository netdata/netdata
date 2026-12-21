// SPDX-License-Identifier: GPL-3.0-or-later
//! Standalone typed PromQL expression core, qualified against a pinned reference.
//! Includes bounded typed storage, partial paged evaluation and independently owned output.
//! Source-bound qualification and the C boundary are described in tests/promql-conformance.

// The Agent links only the C interface, so the modules are private and the compiler reports
// code that no C function reaches. The conformance helper programs need the Rust API and get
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

#[cfg(all(test, feature = "fixtures"))]
extern crate self as netdata_promql_engine;
#[cfg(all(test, feature = "fixtures"))]
#[expect(
    dead_code,
    reason = "the helper programs' codec; unit tests use part of it"
)]
#[path = "bin/fixture_codec.rs"]
mod fixture_codec;

#[cfg(feature = "fixtures")]
pub mod base;
#[cfg(not(feature = "fixtures"))]
mod base;
#[cfg(feature = "fixtures")]
pub mod c_abi;
#[cfg(not(feature = "fixtures"))]
mod c_abi;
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

pub(crate) use base::shared::Strong;

/// The C interface's Rust layouts and constants, which the C-program harness's layout probe
/// compares with the header in the product library (tests/promql-conformance/c_embedding.py).
/// Every item exported here is exempt from the dead-code guard, so export nothing else.
#[doc(hidden)]
pub mod abi_layout {
    pub use crate::base::accounting::MEMORY_KINDS;
    pub use crate::c_abi::types;
}

#[cfg(feature = "fixtures")]
pub use functions::aggregate::topk::ratio_sampler_fixture;
#[cfg(feature = "fixtures")]
pub use histogram::classic::mutation::fixture as classic_mutation_fixture;
#[cfg(feature = "fixtures")]
pub use histogram::classic::replay::fixture as classic_replay_fixture;
#[cfg(feature = "fixtures")]
pub use support::go_sort::fixture as sort_fixture;
#[cfg(feature = "fixtures")]
pub use support::go_sort::selection_order_fixture;
