// SPDX-License-Identifier: GPL-3.0-or-later
//! The boundary with the Netdata Agent, which is written in C.
pub(crate) mod interface;
pub(crate) mod reader;
#[cfg(test)]
mod tests;

use crate::{
    http::{self, Endpoint, Method},
    storage::{Cancellation, Control},
};
use interface as c;
use std::{
    panic::{AssertUnwindSafe, catch_unwind},
    time::{Duration, Instant},
};

/// The response of the Agent as the body that the HTTP API writes.
struct Body<'a>(&'a c::Response);

impl http::Body for Body<'_> {
    fn append(&mut self, bytes: &[u8]) -> bool {
        unsafe { (self.0.append)(self.0.context, bytes.as_ptr(), bytes.len()) }
    }

    fn restart(&mut self) -> bool {
        unsafe { (self.0.restart)(self.0.context) }
    }
}

/// # Safety
/// The arguments must follow the rules of `interface`.
unsafe fn respond(request: &c::Request, reader: &c::Reader, response: &c::Response) -> u32 {
    contain(|| {
        let deadline = (request.timeout_us != u64::MAX)
            .then(|| Instant::now().checked_add(Duration::from_micros(request.timeout_us)))
            .flatten();
        let control = Control {
            cancellation: unsafe { Cancellation::from_ptr(request.stop) },
            deadline,
        };
        let request = unsafe {
            http::Request {
                endpoint: match request.endpoint {
                    c::QUERY => Endpoint::Query,
                    c::QUERY_RANGE => Endpoint::QueryRange,
                    c::LABELS => Endpoint::Labels,
                    c::LABEL_VALUES => Endpoint::LabelValues,
                    c::SERIES => Endpoint::Series,
                    c::METADATA => Endpoint::Metadata,
                    _ => return 0,
                },
                method: match request.method {
                    c::GET => Method::Get,
                    c::POST => Method::Post,
                    _ => Method::Other,
                },
                url: request.url.get(),
                content_type: request.content_type.get(),
                body: request.body.get(),
                settings: request.settings,
                tiers: request.tiers,
            }
        };
        http::respond(
            &request,
            &reader::Reader(reader),
            &control,
            &mut Body(response),
        )
    })
}

/// A panic must not unwind into C. It gives 0, as if the response had failed.
fn contain(operation: impl FnOnce() -> u32) -> u32 {
    let mut result = catch_unwind(AssertUnwindSafe(operation));
    loop {
        match result {
            Ok(code) => return code,
            // The drop of what a panic carries may panic again.
            Err(payload) => {
                result = catch_unwind(AssertUnwindSafe(|| {
                    drop(payload);
                    0
                }));
            }
        }
    }
}
