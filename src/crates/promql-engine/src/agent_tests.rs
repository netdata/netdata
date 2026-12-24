// SPDX-License-Identifier: GPL-3.0-or-later
//! What the C tests run inside the Agent: the shared cases of the crate `netdata-agent`, and a search during which C
//! changes the data. No request can show the second one, because nothing calls C in the middle of it.
use crate::{
    ParserOptions, Selector,
    storage::{
        Control, Provider, QueryProvider, SampleValueRef, Series, SeriesSelection, StorageError,
        TimeBounds,
    },
    visit_samples,
};
use crate::{
    agent::{Reading, Store},
    entry::contain,
    interface::Bytes,
};
use netdata_agent::{
    Agent,
    cases::{Outcome, names, run},
};
use std::ffi::c_void;

/// Runs each case, and gives its name and its result to `report`. Returns false when a panic ended the run.
///
/// # Safety
/// The caller follows the rules of `Agent::attach`, and `report` returns normally.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn netdata_promql_agent_cases(
    report: unsafe extern "C" fn(name: Bytes, passed: bool),
) -> bool {
    contain(|| {
        // SAFETY: the caller follows the rules.
        let agent = unsafe { Agent::attach() };
        for name in names() {
            let passed = run(agent, name) == Outcome::Passed;
            // SAFETY: the name is valid for the call.
            unsafe { report(Bytes::of(name.as_bytes()), passed) };
        }
    })
    .is_some()
}

/// Searches the series of one selector in one query, and gives the labels of each to `found`, as `"name":"value",` for
/// each label, before it searches the next one. Then it reads all of them. Returns the number of values, or -1 when
/// something failed.
///
/// # Safety
/// The caller follows the rules of `Agent::attach`, `selector` is valid for the call, and `found` returns normally.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn netdata_promql_agent_search(
    selector: Bytes,
    start_ms: i64,
    end_ms: i64,
    found: unsafe extern "C" fn(data: *mut c_void, labels: Bytes),
    data: *mut c_void,
) -> i64 {
    contain(|| {
        // SAFETY: the caller follows the rules.
        let (agent, selector) = unsafe { (Agent::attach(), selector.get()) };
        let bounds = TimeBounds { start_ms, end_ms };
        search(agent, selector, bounds, |labels| {
            // SAFETY: the labels are valid for the call, and the caller gives `data` for it.
            unsafe { found(data, Bytes::of(labels)) }
        })
        .unwrap()
    })
    .unwrap_or(-1)
}

fn search(
    agent: Agent,
    selector: &[u8],
    bounds: TimeBounds,
    mut found: impl FnMut(&[u8]),
) -> Result<i64, StorageError> {
    let selector = Selector::new(selector, ParserOptions::default()).unwrap();
    let control = Control::default();
    let store = Store::new(agent, b"", true);
    let provider = store.provider(Reading::default());
    let query = provider.open(bounds, &control)?;
    let mut selection = query.select(selector.request(bounds), &control)?;
    let mut all = Vec::new();
    while let Some(series) = selection.next(&control)? {
        let mut labels = Vec::new();
        for index in 0..series.label_count() {
            let label = series.label(index);
            labels.extend([b"\"", label.name, b"\":\"", label.value, b"\","].concat());
        }
        found(&labels);
        all.push(series);
    }

    let mut values = 0;
    for series in &all {
        visit_samples(series, bounds, &control, |sample| {
            // A gap is a NAN.
            let is_number = matches!(sample.value, SampleValueRef::Float(value) if !value.is_nan());
            values += i64::from(is_number);
        })?;
    }
    Ok(values)
}
