// SPDX-License-Identifier: GPL-3.0-or-later
//! What the C tests run inside the Agent: the shared cases of the crate `netdata-agent`, and a search during which C
//! changes the data. No request can show the second one, because nothing calls C in the middle of it.
use crate::{
    agent::{Reading, Store},
    entry::contain,
    interface::Bytes,
};
use netdata_agent::{
    Agent,
    cases::{Outcome, names, run},
};
use netdata_promql_engine::{
    CompiledQuery, EngineOptions, Error, QueryTime, Timestamp, Value,
    storage::{
        Control, Provider, QueryProvider, SelectionRequest, Series, SeriesSelection, StorageError,
        TimeBounds,
    },
};
use std::{cell::RefCell, ffi::c_void};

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

/// Evaluates one selector over a time, and gives the labels of each series that the query finds to `found`, as
/// `"name":"value",` for each label, before it searches the next one. The query reads the samples after that. Returns the
/// number of values, or -1 when something failed.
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
        .unwrap() as i64
    })
    .unwrap_or(-1)
}

fn search(
    agent: Agent,
    selector: &[u8],
    bounds: TimeBounds,
    found: impl FnMut(&[u8]),
) -> Result<usize, Error> {
    let store = Store::new(agent, b"", true);
    let source = Watched {
        inner: store.provider(Reading::default()),
        found: &RefCell::new(found),
    };
    // A window does not have its first millisecond.
    let window = format!("[{}ms]", bounds.end_ms - bounds.start_ms + 1);
    let query = CompiledQuery::new(
        [selector, window.as_bytes()].concat(),
        EngineOptions::default(),
    )?;
    let time = QueryTime::Instant(Timestamp::from_unix_milliseconds(bounds.end_ms));
    let answer = query.evaluate(&source, time, &Control::default())?;
    let Value::Matrix(all) = answer.value else {
        unreachable!("a selector with a window");
    };
    let values = all.iter().flat_map(|series| &series.floats);
    // A gap is a NAN.
    Ok(values.filter(|point| !point.value.is_nan()).count())
}

/// A data source that tells which series a query finds in `inner`.
struct Watched<'a, T, F> {
    inner: T,
    found: &'a RefCell<F>,
}

impl<T: Provider, F: FnMut(&[u8])> Provider for Watched<'_, T, F> {
    type Query<'a>
        = Watched<'a, T::Query<'a>, F>
    where
        Self: 'a;

    fn open<'a>(
        &'a self,
        bounds: TimeBounds,
        control: &'a Control,
    ) -> Result<Self::Query<'a>, StorageError> {
        Ok(Watched {
            inner: self.inner.open(bounds, control)?,
            found: self.found,
        })
    }
}

impl<T: QueryProvider, F: FnMut(&[u8])> QueryProvider for Watched<'_, T, F> {
    type Selection<'a>
        = Watched<'a, T::Selection<'a>, F>
    where
        Self: 'a;

    fn select(
        &self,
        request: SelectionRequest<'_>,
        control: &Control,
    ) -> Result<Self::Selection<'_>, StorageError> {
        Ok(Watched {
            inner: self.inner.select(request, control)?,
            found: self.found,
        })
    }
}

impl<T: SeriesSelection, F: FnMut(&[u8])> SeriesSelection for Watched<'_, T, F> {
    type Series = T::Series;

    fn next(&mut self, control: &Control) -> Result<Option<T::Series>, StorageError> {
        let next = self.inner.next(control)?;
        if let Some(series) = &next {
            let mut labels = Vec::new();
            for index in 0..series.label_count() {
                let label = series.label(index);
                labels.extend([b"\"", label.name, b"\":\"", label.value, b"\","].concat());
            }
            (self.found.borrow_mut())(&labels);
        }
        Ok(next)
    }
}
