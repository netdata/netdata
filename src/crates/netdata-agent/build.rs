// SPDX-License-Identifier: GPL-3.0-or-later
//! Makes the header for the Agent's C code from `src/sys`.
use std::env;

fn main() {
    // The linkers take the fake functions in place of the real ones without a word.
    let fake = env::var_os("CARGO_FEATURE_FAKE").is_some();
    if fake && env::var_os(c_header::DIRECTORY).is_some() {
        panic!("the feature `fake` is for tests: a build of the Agent must not turn it on");
    }
    c_header::Header {
        name: "netdata-agent",
        source: "src/sys/mod.rs",
        prefix: "nd_agent",
        includes: &[],
        known: &[],
    }
    .write();
}
