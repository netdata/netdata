//! The `otel-profiles` Function: netdata wire types ([`wire`]) and the
//! `FunctionHandler` glue ([`handler`]) over the wire-neutral
//! [`sfsq::profiles`] engine. Live source resolution is the traces
//! Function's supplier (`rpc/traces/sources.rs`), which is signal-neutral
//! but for the chunk indexing function.

#[cfg(test)]
pub(crate) mod fixtures;
mod handler;
mod wire;

pub(crate) use handler::OtelProfilesHandler;
