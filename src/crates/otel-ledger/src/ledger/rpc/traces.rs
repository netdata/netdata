//! The `otel-traces` Function: netdata wire types ([`wire`]), the
//! mapping to and from the wire-neutral [`sfsq::traces`] engine
//! ([`adapter`]), live source resolution ([`sources`]), and the
//! `FunctionHandler` glue ([`handler`]).

mod adapter;
#[cfg(test)]
pub(crate) mod fixtures;
mod handler;
mod sources;
mod wire;

pub(crate) use handler::OtelTracesHandler;

// What the `otel-profiles` Function shares with this one instead of
// copying: source capture (signal-neutral but for the chunk indexing
// function), the Functions-convention window resolution, and the status
// wire form.
pub(super) use adapter::resolve_window;
pub(super) use sources::{Capture, CaptureError, RemotePolicy, TracesSourceSupplier};
pub(super) use wire::{StatusWire, resolve_relative_window};
