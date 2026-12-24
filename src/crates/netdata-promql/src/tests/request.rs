// SPDX-License-Identifier: GPL-3.0-or-later
//! A request to a fake Agent.
use crate::agent::store::Store;
use netdata_agent::fake::Fake;
use netdata_promql_engine::storage::Control;
use std::{
    sync::atomic::AtomicBool,
    time::{Duration, Instant},
};

/// One request.
pub(super) struct TestRequest<'a> {
    pub(super) store: Store<'a>,
    /// Stays for the whole test run, as the control wants it.
    pub(super) stop: &'static AtomicBool,
}

/// `host` is the only host to read, empty for all.
pub(super) fn request<R>(fake: &Fake, host: &str, work: impl FnOnce(&TestRequest<'_>) -> R) -> R {
    let stop: &'static AtomicBool = Box::leak(Box::default());
    let request = TestRequest {
        store: Store::new(fake.agent(), host.as_bytes(), false),
        stop,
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
            cancellation: self.stop.into(),
            deadline: Some(Instant::now() + Duration::from_secs(20)),
        }
    }
}
