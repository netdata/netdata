// SPDX-License-Identifier: GPL-3.0-or-later
//! What the C tests run inside the Agent: the shared cases of the crate `netdata-agent`, and a search during which C
//! changes the data. No request can show the second one, because nothing calls C in the middle of it.
use super::{contain, interface::Bytes, store::Store};
use crate::{
    base::accounting::QueryAccounting,
    frontend::{
        ast::{Expr, ParserOptions},
        parser,
    },
    http::{self, Reading},
    model::{point::Row, value::SampleValueRef},
    storage::{
        Cancellation, Control, CursorNext, Provider, QueryProvider, SelectionRequest, Series,
        SeriesSelection, StorageError, TimeBounds, VectorCursor,
    },
};
use netdata_agent::{
    Agent,
    cases::{Outcome, names, run},
};
use std::{ffi::c_void, sync::atomic::AtomicBool};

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
    let mut parsed = parser::parse_metric_selector_in(selector, ParserOptions::default(), None);
    assert!(parsed.errors.is_empty(), "{:?}", parsed.errors);
    let root = parsed.root.unwrap();
    let Expr::Selector(selector) = &mut parsed.arena[root].expression else {
        unreachable!("the grammar of a metric selector");
    };
    let matchers = std::mem::take(&mut selector.matchers);

    let (stop, account) = (AtomicBool::new(false), QueryAccounting::default());
    let control = Control {
        // SAFETY: the flag lives longer than the control.
        cancellation: unsafe { Cancellation::from_ptr(stop.as_ptr()) },
        deadline: None,
    };
    let store = Store::new(agent, b"", &stop, true);
    let provider = http::Store::provider(&store, Reading::default(), &account);
    let query = provider.open(bounds, &control)?;
    let request = SelectionRequest {
        matchers: &matchers,
        bounds,
    };
    let mut selection = query.select(request, &control)?;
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

    let (mut values, mut row) = (0, Row::new(&control, &account));
    for series in &all {
        let mut cursor = series.vector_cursor(bounds, &control)?;
        while let CursorNext::Point(point) = cursor.next(bounds.end_ms, &mut row)? {
            // A gap is a NAN.
            let is_number =
                matches!(point.sample.value, SampleValueRef::Float(value) if !value.is_nan());
            values += i64::from(is_number);
        }
    }
    Ok(values)
}
