// SPDX-License-Identifier: GPL-3.0-or-later
//! A request to a fake Agent.
use crate::{
    agent::store::Store,
    storage::{Cancellation, Control},
};
use netdata_agent::fake::Fake;
use std::{
    sync::atomic::AtomicBool,
    time::{Duration, Instant},
};

/// One request.
pub(super) struct TestRequest<'a> {
    pub(super) store: Store<'a>,
    pub(super) stop: &'a AtomicBool,
}

/// `host` is the only host to read, empty for all.
pub(super) fn request<R>(fake: &Fake, host: &str, work: impl FnOnce(&TestRequest<'_>) -> R) -> R {
    let stop = AtomicBool::new(false);
    let request = TestRequest {
        store: Store::new(fake.agent(), host.as_bytes(), &stop, false),
        stop: &stop,
    };
    work(&request)
}

pub(super) fn text(bytes: &[u8]) -> &str {
    std::str::from_utf8(bytes).unwrap()
}

impl TestRequest<'_> {
    /// It ends after some time, so that a test that waits for nothing fails.
    pub(super) fn control(&self) -> Control {
        Control {
            // SAFETY: the flag lives longer than the request.
            cancellation: unsafe { Cancellation::from_ptr(self.stop.as_ptr()) },
            deadline: Some(Instant::now() + Duration::from_secs(20)),
        }
    }
}
