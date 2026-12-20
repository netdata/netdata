// SPDX-License-Identifier: GPL-3.0-or-later
//! Standalone typed PromQL expression core, qualified against a pinned reference.
//! Includes bounded typed storage, partial paged evaluation and independently owned output.
//! Source-bound qualification and the C boundary are described in tests/promql-conformance.

#[cfg(panic = "abort")]
compile_error!("PromQL requires panic=unwind for containment at its C boundary");

#[cfg(all(test, feature = "fixtures"))]
extern crate self as netdata_promql_engine;
#[cfg(all(test, feature = "fixtures"))]
#[allow(dead_code)]
#[path = "bin/fixture_codec.rs"]
mod fixture_codec;

pub mod base;
pub mod c_abi;
pub mod eval;
pub mod functions;
pub mod model;
pub mod plan;
pub mod support;
#[cfg(any(test, feature = "fixtures"))]
pub mod testing;
#[cfg(feature = "fixtures")]
pub use histogram::classic::mutation::fixture as classic_mutation_fixture;
#[cfg(feature = "fixtures")]
pub use histogram::classic::replay::fixture as classic_replay_fixture;
pub mod frontend;
#[cfg(feature = "fixtures")]
pub use functions::aggregate::topk::ratio_sampler_fixture;
#[cfg(feature = "fixtures")]
pub use support::go_sort::fixture as sort_fixture;
#[cfg(feature = "fixtures")]
pub use support::go_sort::selection_order_fixture;
pub mod histogram;
pub use base::shared::Strong;
pub mod storage;
