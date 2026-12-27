// SPDX-License-Identifier: GPL-3.0-or-later
//! One request of the Agent: C calls `interface` once for each, and the answer goes back through its callback.
use crate::{
    agent::{Description, Provider, Reading, Store, usage::Usage},
    http, interface as c,
};
use netdata_agent::{Agent, Interrupted, Stop};
use netdata_promql_engine::storage::{Control, StorageError};
use std::{
    panic::{AssertUnwindSafe, catch_unwind},
    sync::atomic::AtomicBool,
    time::{Duration, Instant},
};

impl http::Store for Store<'_> {
    type Provider<'a>
        = Provider<'a>
    where
        Self: 'a;

    fn provider(&self, reading: Reading) -> Provider<'_> {
        self.provider(reading)
    }

    fn describe(
        &self,
        metric: &[u8],
        control: &Control,
        visit: &mut dyn FnMut(Description<'_>),
    ) -> Result<(), StorageError> {
        self.describe(metric, control, visit)
    }

    fn usage(&self) -> Usage {
        self.usage()
    }
}

/// # Safety
/// The caller must follow the rules of `netdata_promql_respond`.
pub(crate) unsafe fn respond(request: &c::Request, response: &c::Response) -> u32 {
    contain(|| {
        // SAFETY: the flag of a request is valid for the call, and changes only atomically. No value below outlives it: what
        // gets the control only borrows it, and MUST NOT keep a clone of its cancellation.
        let stop: &'static AtomicBool = unsafe { AtomicBool::from_ptr(request.stop.cast_mut()) };
        let deadline = (request.timeout_us != u64::MAX)
            .then(|| Instant::now().checked_add(Duration::from_micros(request.timeout_us)))
            .flatten();
        let control = Control {
            cancellation: stop.into(),
            deadline,
        };
        // SAFETY: the bytes of a request are valid for the call.
        let (host, http_request) = unsafe {
            (
                request.host.get(),
                http::Request {
                    endpoint: request.endpoint,
                    method: request.method,
                    url: request.url.get(),
                    content_type: request.content_type.get(),
                    body: request.body.get(),
                    settings: request.settings,
                    tiers: request.tiers,
                },
            )
        };
        // SAFETY: the caller follows the rules of `netdata_promql_respond`, which are those of `attach`. The store, which
        // has all that is reached from the agent, does not outlive the call.
        let agent = unsafe { Agent::attach() };
        let store = Store::new(agent, host, request.settings.pin_window_pages);
        let answer = http::respond(&http_request, &store, &control);

        // The body has its own stop: the one of a read remembers its interruption, and an error must still be delivered.
        let stop = Stop::new(stop, answer.deadline);
        let (text, poll) = (c::Bytes::of(&answer.text), stop.as_poll());
        // SAFETY: the text and the stop live until `write` returns.
        if unsafe { (response.write)(response.context, text, &poll) } {
            return answer.code;
        }
        match stop.interrupted() {
            Some(Interrupted::Cancelled) => 499,
            Some(Interrupted::Deadline) => 503,
            None => 500,
        }
    })
    .unwrap_or(500)
}

/// Runs `operation`, whose panic must not unwind into C. A panic gives nothing.
pub(crate) fn contain<T>(operation: impl FnOnce() -> T) -> Option<T> {
    let mut payload = match catch_unwind(AssertUnwindSafe(operation)) {
        Ok(value) => return Some(value),
        Err(payload) => payload,
    };
    // The drop of what a panic carries may panic again.
    while let Err(next) = catch_unwind(AssertUnwindSafe(|| drop(payload))) {
        payload = next;
    }
    None
}
