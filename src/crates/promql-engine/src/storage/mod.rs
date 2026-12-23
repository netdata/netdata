// SPDX-License-Identifier: GPL-3.0-or-later
//! Query-scoped, repeatable typed storage. Providers own their handles and pages.
pub(crate) mod bounded;

use crate::{base::accounting::QueryAccounting, frontend::ast::Matcher};
use std::{
    cell::Cell,
    sync::{
        Arc,
        atomic::{AtomicBool, Ordering},
    },
    time::{Duration, Instant},
};

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub struct LabelRef<'a> {
    pub name: &'a [u8],
    pub value: &'a [u8],
}

pub type LabelsRef<'a> = &'a [LabelRef<'a>];

pub fn matches_checked(
    labels: LabelsRef<'_>,
    matchers: &[Option<Matcher>],
    accounting: Option<&QueryAccounting>,
) -> bool {
    for matcher in matchers.iter().flatten() {
        let (mut begin, mut end) = (0, labels.len());
        let mut value: &[u8] = &[];
        while begin < end {
            let middle = begin + (end - begin) / 2;
            match crate::model::label_sets::compare_with(
                labels[middle].name,
                &matcher.name,
                accounting,
            ) {
                std::cmp::Ordering::Less => begin = middle + 1,
                std::cmp::Ordering::Greater => end = middle,
                std::cmp::Ordering::Equal => {
                    value = labels[middle].value;
                    break;
                }
            }
        }
        if !matcher.matches_with(value, accounting) {
            return false;
        }
    }
    true
}

#[derive(Clone, Debug, Default)]
pub struct Cancellation(Arc<AtomicBool>);

impl Cancellation {
    pub fn cancel(&self) {
        self.0.store(true, Ordering::Release);
    }

    pub fn cancelled(&self) -> bool {
        self.0.load(Ordering::Acquire)
    }
}

#[derive(Clone, Debug, Default)]
pub struct Control {
    pub cancellation: Cancellation,
    pub deadline: Option<Instant>,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum Interrupted {
    Cancelled,
    Deadline,
}

/// Steps of a long loop between two checks of the control.
pub(crate) const CONTROL_STRIDE: u32 = 1024;

impl Control {
    /// Whether the query goes on. The rare places that call this are in CONTROL_POLLING.md; code below
    /// them computes and knows no control.
    pub fn check(&self) -> Result<(), Interrupted> {
        #[cfg(test)]
        crate::testing::test_storage::control_checked();
        self.check_remaining().0
    }

    /// The status and the time left, from one observation of the clock.
    pub(crate) fn check_remaining(&self) -> (Result<(), Interrupted>, Option<Duration>) {
        self.check_remaining_with(Instant::now)
    }

    fn check_remaining_with(
        &self,
        now: impl FnOnce() -> Instant,
    ) -> (Result<(), Interrupted>, Option<Duration>) {
        let cancelled = self.cancellation.cancelled();
        let remaining = self
            .deadline
            .map(|deadline| deadline.saturating_duration_since(now()));
        let status = if cancelled {
            Err(Interrupted::Cancelled)
        } else if remaining == Some(Duration::ZERO) {
            Err(Interrupted::Deadline)
        } else {
            Ok(())
        };
        (status, remaining)
    }
}

/// Checks the control once per `CONTROL_STRIDE` steps of a loop that can be long.
pub(crate) struct ControlStride<'a> {
    control: &'a Control,
    left: Cell<u32>,
}

impl<'a> ControlStride<'a> {
    pub(crate) fn new(control: &'a Control) -> Self {
        Self {
            control,
            left: Cell::new(CONTROL_STRIDE),
        }
    }

    pub(crate) fn step(&self) -> Result<(), Interrupted> {
        self.steps(1)
    }

    /// Checks at most once, however many steps there are.
    #[inline]
    pub(crate) fn steps(&self, count: usize) -> Result<(), Interrupted> {
        let left = self.left.get();
        if count < left as usize {
            self.left.set(left - count as u32);
            return Ok(());
        }
        self.left.set(CONTROL_STRIDE);
        self.control.check()
    }
}

#[derive(Debug, Eq, PartialEq)]
pub enum StorageError {
    Interrupted(Interrupted),
    Invalid(&'static str),
    Provider(Vec<u8>),
    /// A reached native operation's pinned evaluation error, separate from provider failures.
    Runtime {
        wrapped: bool,
        message: Vec<u8>,
    },
}

impl From<Interrupted> for StorageError {
    fn from(value: Interrupted) -> Self {
        Self::Interrupted(value)
    }
}

#[derive(Clone, Copy, Debug)]
pub struct TimeBounds {
    pub start_ms: i64,
    pub end_ms: i64,
}

#[derive(Clone, Copy, Debug, Default)]
pub struct SelectionHints<'a> {
    pub step_ms: i64,
    pub range_ms: i64,
    pub function: &'a str,
    pub by: bool,
    pub grouping: Option<&'a [Vec<u8>]>,
}

#[derive(Clone, Copy, Debug)]
pub struct SelectionRequest<'a> {
    pub matchers: &'a [Option<Matcher>],
    pub bounds: TimeBounds,
    /// Hints borrow the compiled plan for this callback; retained copies belong to the provider.
    pub hints: SelectionHints<'a>,
}

/// Each successful scope, selection, series or cursor releases its resource on Drop.
pub trait Provider {
    type Query<'a>: QueryProvider
    where
        Self: 'a;

    /// Inclusive original query bounds, before adjusted evaluation offsets.
    fn open(&self, bounds: TimeBounds, control: &Control) -> Result<Self::Query<'_>, StorageError>;
}

pub trait QueryProvider {
    #[doc(hidden)]
    fn requests_tier_plan(&self) -> bool {
        false
    }

    #[doc(hidden)]
    fn can_use_tier_lookback(&self) -> bool {
        false
    }

    #[doc(hidden)]
    fn set_tier_plan(&self, _ceiling_ms: i64, _last_ms: i64, _counter: bool, _average: bool) {}

    #[doc(hidden)]
    fn set_tier_plan_with_lookback(
        &self,
        ceiling_ms: i64,
        last_ms: i64,
        counter: bool,
        average: bool,
        _implicit_first_ms: i64,
    ) {
        self.set_tier_plan(ceiling_ms, last_ms, counter, average);
    }

    /// Private native integration. Positive step selects a float-only forward range plan.
    /// The Netdata matrix sink orders the finished rows by their labels.
    #[doc(hidden)]
    fn set_forward_range(&self, _first_ms: i64, _step_ms: i64, _window_ms: i64) -> bool {
        false
    }

    #[doc(hidden)]
    fn forward_range_work(&self, _folds: u64, _max_windows: u64, _max_resets: u64) {}

    type Selection<'a>: SeriesSelection + 'a
    where
        Self: 'a;

    fn select(
        &self,
        request: SelectionRequest<'_>,
        control: &Control,
    ) -> Result<Self::Selection<'_>, StorageError>;
}

pub trait SeriesSelection {
    type Series: Series;

    fn next(&mut self, control: &Control) -> Result<Option<Self::Series>, StorageError>;

    /// Terminal diagnostics are observed after metadata exhaustion, including a returned error.
    fn diagnostic_count(&self) -> usize {
        0
    }

    /// The view cannot escape its callback; severity is independent of message text.
    fn diagnostic<R>(
        &self,
        _index: usize,
        _visit: impl for<'a> FnOnce(ProviderDiagnosticRef<'a>) -> R,
    ) -> R {
        panic!("selection has no diagnostics")
    }
}

#[derive(Clone, Copy, Debug)]
pub struct ProviderDiagnosticRef<'a> {
    pub message: &'a [u8],
    pub severity: crate::model::annotations::Severity,
    pub position: Option<crate::frontend::Span>,
}

/// Bounds for finding predecessors. A returned rollup page supplies the actual record interval.
#[derive(Clone, Copy, Default)]
#[doc(hidden)]
#[repr(C)]
pub struct SelectorSpan {
    pub first_ms: i64,
    pub widest_ms: i64,
}

impl SelectorSpan {
    pub(crate) fn scan_width(self, configured_ms: i64) -> i64 {
        configured_ms.max(self.widest_ms)
    }

    pub(crate) fn read_bounds(self, mut bounds: TimeBounds, configured_ms: i64) -> TimeBounds {
        if self.widest_ms > configured_ms {
            bounds.start_ms = bounds.start_ms.min(self.first_ms);
        }
        bounds
    }
}

pub trait Series {
    #[doc(hidden)]
    fn native_selector_span(&self) -> SelectorSpan {
        SelectorSpan::default()
    }

    type Vector<'a>: VectorCursor
    where
        Self: 'a;

    /// Label names are unique and sorted by raw bytes until this handle is released. A provider may deliver a label
    /// with an empty value; `accept_labels` drops it.
    fn label_count(&self) -> usize;

    fn label(&self, index: usize) -> LabelRef<'_>;

    /// Already resident descriptors in label order. Walking them must not call the
    /// provider or change its resources. Other providers keep the checked getters.
    #[doc(hidden)]
    fn borrowed_labels(&self) -> Option<LabelsRef<'_>> {
        None
    }

    fn label_views_checked<'a>(&'a self, account: &QueryAccounting) -> Vec<LabelRef<'a>> {
        let mut views = Vec::new();
        for index in 0..self.label_count() {
            account.work(1);
            views.push(self.label(index));
        }
        views
    }

    /// The first walk of a series' labels: validates them as the provider delivered them and returns the ones the
    /// engine uses. Evaluation and discovery accept a series before they read its labels in any other way.
    fn accept_labels<'a>(
        &'a self,
        account: &QueryAccounting,
    ) -> Result<Vec<LabelRef<'a>>, StorageError> {
        let labels = self.label_views_checked(account);
        validate_labels_checked(&labels, account)?;
        Ok(labels)
    }

    /// Open the bounded-point cursor that the series readers use.
    fn vector_cursor(
        &self,
        bounds: TimeBounds,
        control: &Control,
    ) -> Result<Self::Vector<'_>, StorageError>;
}

/// One bounded result from the C-owned disk-vector position.
#[doc(hidden)]
pub enum CursorNext<'a> {
    Point(crate::model::point::Point<'a>),
    BeforeNext,
    End,
}

/// Bounded-point cursor contract of the series readers (`eval::series`).
#[doc(hidden)]
pub trait VectorCursor {
    fn next(&mut self, until_ms: i64, control: &Control) -> Result<CursorNext<'_>, StorageError>;

    fn next_with(
        &mut self,
        until_ms: i64,
        row: &mut crate::model::point::Row,
    ) -> Result<CursorNext<'_>, StorageError> {
        let next = self.next(until_ms, row.control)?;
        if matches!(next, CursorNext::Point(_)) {
            row.sample_fetched();
        }
        Ok(next)
    }

    /// Retain positions at or after from_ms; backward release is a no-op and never rewinds either decoder.
    fn release(&mut self, from_ms: i64, control: &Control) -> Result<(), StorageError>;

    fn release_with(
        &mut self,
        from_ms: i64,
        row: &mut crate::model::point::Row,
    ) -> Result<(), StorageError> {
        self.release(from_ms, row.control)
    }

    fn window(&mut self, first_ms: i64, control: &Control) -> Result<(), StorageError>;

    fn window_with(
        &mut self,
        first_ms: i64,
        row: &mut crate::model::point::Row,
    ) -> Result<(), StorageError> {
        self.window(first_ms, row.control)
    }

    fn window_next(
        &mut self,
        until_ms: i64,
        control: &Control,
    ) -> Result<CursorNext<'_>, StorageError>;

    fn window_next_with(
        &mut self,
        until_ms: i64,
        row: &mut crate::model::point::Row,
    ) -> Result<CursorNext<'_>, StorageError> {
        let next = self.window_next(until_ms, row.control)?;
        if matches!(next, CursorNext::Point(_)) {
            row.sample_fetched();
        }
        Ok(next)
    }
}

#[cfg(test)]
pub fn validate_labels(labels: LabelsRef<'_>) -> Result<(), StorageError> {
    validate_labels_with(labels, None)
}

pub(crate) fn validate_labels_checked(
    labels: LabelsRef<'_>,
    account: &QueryAccounting,
) -> Result<(), StorageError> {
    validate_labels_with(labels, Some(account))
}

fn validate_labels_with(
    labels: LabelsRef<'_>,
    account: Option<&QueryAccounting>,
) -> Result<(), StorageError> {
    let step = || {
        if let Some(account) = account {
            account.work(1);
        }
    };
    // Preserve the provider validation phases before inspecting label order.
    for label in labels {
        step();
        if label.name.is_empty() {
            return Err(StorageError::Invalid("empty label name"));
        }
    }
    for label in labels {
        step();
        if !crate::model::label_encoding::fits(label.name.len())
            || !crate::model::label_encoding::fits(label.value.len())
        {
            return Err(StorageError::Invalid(
                crate::model::label_encoding::TOO_LONG,
            ));
        }
    }
    for pair in labels.windows(2) {
        step();
        let order = crate::model::label_sets::compare_with(pair[0].name, pair[1].name, account);
        if !order.is_lt() {
            return Err(StorageError::Invalid(
                "label names are not unique and sorted",
            ));
        }
    }
    Ok(())
}

#[derive(Clone, Copy)]
pub(crate) enum CursorAction {
    Next,
    Seek(i64),
    Stop,
}

pub(crate) fn validate_stream_sample(
    time_ms: i64,
    bounds: TimeBounds,
    previous: Option<i64>,
    row: &crate::model::point::Row,
) -> Result<(), crate::eval::execution::ExecutionError> {
    if time_ms < bounds.start_ms || time_ms > bounds.end_ms {
        return Err(StorageError::Invalid("sample outside cursor bounds").into());
    }
    if previous.is_some_and(|time| time_ms <= time) {
        return Err(StorageError::Invalid("sample timestamps are not strictly increasing").into());
    }
    row.work(1);
    Ok(())
}

#[cfg(test)]
mod tests {
    #[test]
    fn control_snapshot_samples_one_clock_and_preserves_cancellation_precedence() {
        let instant = Instant::now();
        for cancelled in [false, true] {
            for offset in [None, Some(-1_i32), Some(0), Some(1)] {
                let control = Control {
                    cancellation: Cancellation::default(),
                    deadline: offset.map(|offset| {
                        if offset < 0 {
                            instant - Duration::from_nanos(1)
                        } else {
                            instant + Duration::from_nanos(offset as u64)
                        }
                    }),
                };
                if cancelled {
                    control.cancellation.cancel();
                }
                let mut calls = 0;
                let actual = control.check_remaining_with(|| {
                    calls += 1;
                    instant
                });
                let remaining = offset.map(|offset| Duration::from_nanos(offset.max(0) as u64));
                let status = if cancelled {
                    Err(Interrupted::Cancelled)
                } else if offset.is_some_and(|offset| offset <= 0) {
                    Err(Interrupted::Deadline)
                } else {
                    Ok(())
                };
                assert_eq!(actual, (status, remaining));
                assert_eq!(calls, usize::from(offset.is_some()));
            }
        }
        let control = Control {
            cancellation: Cancellation::default(),
            deadline: Some(instant),
        };
        assert_eq!(
            control.check_remaining_with(|| {
                control.cancellation.cancel();
                instant
            }),
            (Err(Interrupted::Deadline), Some(Duration::ZERO))
        );
        assert_eq!(control.check(), Err(Interrupted::Cancelled));
    }

    use super::*;
    use crate::base::accounting::EngineAccounting;

    /// The control of a caller that went away and that of a caller whose time is over.
    fn stopped() -> [(Control, Interrupted); 2] {
        let cancelled = Control::default();
        cancelled.cancellation.cancel();
        let expired = Control {
            deadline: Some(Instant::now()),
            ..Control::default()
        };
        [
            (cancelled, Interrupted::Cancelled),
            (expired, Interrupted::Deadline),
        ]
    }

    #[test]
    fn a_stride_checks_once_per_1024_steps() {
        for (control, reason) in stopped() {
            let stride = ControlStride::new(&control);
            for _ in 0..3 {
                for _ in 1..CONTROL_STRIDE {
                    assert_eq!(stride.step(), Ok(()));
                }
                assert_eq!(stride.step(), Err(reason));
            }
        }
    }

    #[test]
    fn a_row_checks_when_it_begins_and_once_per_1024_points() {
        use crate::model::point::Row;
        let account = EngineAccounting::default().query();
        for (control, reason) in stopped() {
            assert!(matches!(
                Row::new(&control, &account).begin(),
                Err(crate::eval::execution::ExecutionError::Evaluation(
                    crate::plan::rules::EvaluationError::Interrupted(found)
                )) if found == reason
            ));
        }
        let control = Control::default();
        let row = Row::new(&control, &account);
        row.begin().unwrap();
        control.cancellation.cancel();
        for _ in 1..CONTROL_STRIDE {
            assert_eq!(row.tick(), Ok(()));
        }
        assert_eq!(row.tick(), Err(Interrupted::Cancelled));
        // The windows that a point is folded into count like points.
        let stride = CONTROL_STRIDE as usize;
        assert_eq!(row.tick_windows(stride - 1), Ok(()));
        assert_eq!(row.tick_windows(1), Err(Interrupted::Cancelled));
        assert_eq!(row.tick_windows(stride * 5), Err(Interrupted::Cancelled));
        row.end();
    }

    #[test]
    fn a_stopped_query_opens_no_cursor() {
        use crate::testing::test_storage::{GeneratedSeries, counter};
        let account = EngineAccounting::default().query();
        for (control, reason) in stopped() {
            let source = GeneratedSeries::new(16, 16, counter);
            let bounds = TimeBounds {
                start_ms: 1000,
                end_ms: 16_000,
            };
            let result = crate::eval::series::open_cursor(&source, bounds, &control, &account);
            assert!(matches!(result, Err(StorageError::Interrupted(found)) if found == reason));
            assert_eq!(source.counters.opened.load(Ordering::Relaxed), 0);
        }
    }
}
