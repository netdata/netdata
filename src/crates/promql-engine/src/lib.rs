// SPDX-License-Identifier: GPL-3.0-or-later
//! PromQL, evaluated as Prometheus evaluates it, over the data of the caller.
//!
//! The caller implements the traits in [`storage`] for its data. Then an expression becomes a [`CompiledQuery`], which can
//! be evaluated any number of times, at one time or over a range:
//!
//! ```
//! # use netdata_promql_engine::{CompiledQuery, Error, QueryTime, Timestamp, Value};
//! # use netdata_promql_engine::storage::{Control, Provider};
//! fn is_true(source: &impl Provider, expression: &str, now: Timestamp) -> Result<bool, Error> {
//!     let query = CompiledQuery::new(expression, Default::default())?;
//!     let answer = query.evaluate(source, QueryTime::Instant(now), &Control::default())?;
//!     Ok(matches!(answer.value, Value::Vector(series) if !series.is_empty()))
//! }
//! ```
//!
//! `examples/in_memory.rs` has a complete data source. The design is in tests/promql-conformance/DESIGN.md, and what the
//! answers are compared with.

// What users of the crate call is `storage` and the exports of `api`. All other modules are private, so the compiler
// reports code that none of that reaches. The conformance helper programs need more and get public modules with the
// `fixtures` feature. A development build fails on such code; a release build only warns, so a newer compiler that finds
// more cannot break a packaged build.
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
#[cfg(feature = "agent-tests")]
mod agent_tests;
mod api;
#[cfg(feature = "fixtures")]
pub mod base;
#[cfg(not(feature = "fixtures"))]
mod base;
mod entry;
#[cfg(feature = "fixtures")]
pub mod eval;
#[cfg(not(feature = "fixtures"))]
mod eval;
#[cfg(feature = "fixtures")]
pub mod fixtures;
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
mod interface;
#[cfg(feature = "fixtures")]
pub mod model;
#[cfg(not(feature = "fixtures"))]
mod model;
#[cfg(feature = "fixtures")]
pub mod plan;
#[cfg(not(feature = "fixtures"))]
mod plan;
pub mod storage;
#[cfg(feature = "fixtures")]
pub mod support;
#[cfg(not(feature = "fixtures"))]
mod support;
#[cfg(any(test, feature = "fixtures"))]
pub mod testing;
#[cfg(test)]
mod tests;

pub use api::{
    Answer, AnswerFormat, AnswerSeries, Bucket, CompiledQuery, EngineOptions, Error, ErrorKind,
    Histogram, Labels, ParserOptions, Point, Position, QueryObservations, QueryTime, Report,
    Samples, Selector, Statistics, Timestamp, Timings, Value, ValueType, parse_duration,
    visit_samples, visit_series,
};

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
