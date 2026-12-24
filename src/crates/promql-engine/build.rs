// SPDX-License-Identifier: GPL-3.0-or-later
//! Makes the header for the Agent's C code from `src/agent/interface.rs`.

fn main() {
    c_header::Header {
        name: "netdata-promql",
        source: "src/agent/interface.rs",
        prefix: "netdata_promql",
        includes: &["netdata-agent.h"],
        known: &[("Poll", "nd_agent_poll_t")],
    }
    .write();
}
