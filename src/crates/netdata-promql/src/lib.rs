// SPDX-License-Identifier: GPL-3.0-or-later
//! PromQL for the Netdata Agent: the C entry, the Prometheus HTTP API, and the Agent's data as the storage of the
//! engine, which is the crate `netdata-promql-engine`.

// The Agent calls one function (`interface`), so the modules are private and the compiler reports code that it does not
// reach. A development build fails on such code; a release build only warns, so a newer compiler that finds more cannot
// break a packaged build.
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
mod entry;
#[cfg(feature = "fixtures")]
pub mod fixtures;
mod http;
mod interface;
#[cfg(test)]
mod tests;
