// SPDX-License-Identifier: GPL-3.0-or-later
//! What a data source implements, and what the engine gives it.
//!
//! A query opens the [`Provider`] once. Each selector of the expression then asks the [`QueryProvider`] for a
//! [`SeriesSelection`], and the samples of a [`Series`] come from a [`VectorCursor`]. Each of these values can hold what it
//! needs, and releases it when it is dropped. All calls of a query come from the thread that evaluates it.
pub(crate) mod bounded;

pub use crate::{
    frontend::{
        Span,
        ast::{MatchType, Matcher},
    },
    model::{
        annotations::Severity,
        point::Row,
        value::{SampleRef, SampleValueRef},
    },
};

use crate::base::accounting::QueryAccounting;
use std::{
    cell::Cell,
    sync::{
        Arc,
        atomic::{AtomicBool, Ordering},
    },
    time::Instant,
};

/// One label of a series. Names and values are bytes: the engine does not need UTF-8.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub struct LabelRef<'a> {
    pub name: &'a [u8],
    pub value: &'a [u8],
}

/// The labels of a series, in the order of their names.
pub type LabelsRef<'a> = &'a [LabelRef<'a>];

pub(crate) fn matches_checked(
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

/// Tells queries to stop. All clones have the same flag, which any thread can set.
#[derive(Clone, Debug)]
pub struct Cancellation(Flag);

#[derive(Clone, Debug)]
enum Flag {
    Own(Arc<AtomicBool>),
    Shared(&'static AtomicBool),
}

impl Default for Cancellation {
    fn default() -> Self {
        Self(Flag::Own(Default::default()))
    }
}

/// For a flag that the caller has already.
impl From<&'static AtomicBool> for Cancellation {
    fn from(flag: &'static AtomicBool) -> Self {
        Self(Flag::Shared(flag))
    }
}

impl Cancellation {
    pub fn cancel(&self) {
        self.flag().store(true, Ordering::Release);
    }

    pub fn cancelled(&self) -> bool {
        self.flag().load(Ordering::Acquire)
    }

    /// The flag, for a data source that has its own way to look at it.
    pub fn flag(&self) -> &AtomicBool {
        match &self.0 {
            Flag::Own(flag) => flag,
            Flag::Shared(flag) => flag,
        }
    }
}

/// When a query ends early. The default lets it run to its end.
#[derive(Clone, Debug, Default)]
pub struct Control {
    pub cancellation: Cancellation,
    pub deadline: Option<Instant>,
}

/// Why a query ended early.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum Interrupted {
    Cancelled,
    Deadline,
}

/// Steps of a long loop between two checks of the control.
pub(crate) const CONTROL_STRIDE: u32 = 1024;

impl Control {
    /// Whether the query goes on.
    // The rare places in the engine that call this are in CONTROL_POLLING.md; code below them computes and knows no
    // control.
    pub fn check(&self) -> Result<(), Interrupted> {
        #[cfg(test)]
        crate::testing::test_storage::control_checked();
        self.check_at(Instant::now)
    }

    /// `now` is asked at most once, after the flag.
    pub(crate) fn check_at(&self, now: impl FnOnce() -> Instant) -> Result<(), Interrupted> {
        if self.cancellation.cancelled() {
            Err(Interrupted::Cancelled)
        } else if self.deadline.is_some_and(|deadline| now() >= deadline) {
            Err(Interrupted::Deadline)
        } else {
            Ok(())
        }
    }
}

/// Checks the control once per `CONTROL_STRIDE` steps of a loop that can be long.
pub(crate) struct ControlStride<'a> {
    control: &'a Control,
    left: Cell<u32>,
}

impl<'a> ControlStride<'a> {
    pub fn new(control: &'a Control) -> Self {
        Self {
            control,
            left: Cell::new(CONTROL_STRIDE),
        }
    }

    #[inline]
    pub fn step(&self) -> Result<(), Interrupted> {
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

/// Why a data source gives no data.
#[derive(Debug, Eq, PartialEq)]
pub enum StorageError {
    /// The query ends early. A data source that waits or works long looks at the control and returns this.
    Interrupted(Interrupted),
    /// The data source broke a rule. The engine finds this itself.
    Invalid(&'static str),
    /// The data source failed. The message is for the reader of the query.
    Provider(Vec<u8>),
    /// A reached native operation's pinned evaluation error, separate from provider failures.
    #[doc(hidden)]
    Runtime { wrapped: bool, message: Vec<u8> },
}

impl From<Interrupted> for StorageError {
    fn from(value: Interrupted) -> Self {
        Self::Interrupted(value)
    }
}

/// A range of time in milliseconds since 1970, with both ends.
#[derive(Clone, Copy, Debug)]
pub struct TimeBounds {
    pub start_ms: i64,
    pub end_ms: i64,
}

#[derive(Clone, Copy, Debug, Default)]
pub(crate) struct SelectionHints<'a> {
    #[cfg_attr(
        not(any(test, feature = "fixtures")),
        expect(dead_code, reason = "read by helpers; no data source has a use for it")
    )]
    pub step_ms: i64,
    pub range_ms: i64,
    pub function: &'a str,
    #[cfg_attr(
        not(any(test, feature = "fixtures")),
        expect(dead_code, reason = "read by helpers; no data source has a use for it")
    )]
    pub by: bool,
    #[cfg_attr(
        not(any(test, feature = "fixtures")),
        expect(dead_code, reason = "read by helpers; no data source has a use for it")
    )]
    pub grouping: Option<&'a [Vec<u8>]>,
}

/// What a selector asks for.
#[derive(Clone, Copy, Debug)]
pub struct SelectionRequest<'a> {
    pub(crate) matchers: &'a [Option<Matcher>],
    /// The time of the samples that the selector can use. Series without a sample in it are not needed.
    pub bounds: TimeBounds,
}

impl<'a> SelectionRequest<'a> {
    /// What the labels of a series must match, all of it. A label that a series does not have counts as empty.
    pub fn matchers(&self) -> impl Iterator<Item = &'a Matcher> + use<'a> {
        self.matchers.iter().flatten()
    }
}

/// A source of series and samples.
pub trait Provider {
    type Query<'a>: QueryProvider
    where
        Self: 'a;

    /// Starts one query. All samples that it reads are in `bounds`.
    fn open<'a>(
        &'a self,
        bounds: TimeBounds,
        control: &'a Control,
    ) -> Result<Self::Query<'a>, StorageError>;
}

/// How coarse the samples of a range query may be, for a data source that also stores aggregated samples.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub struct TierPlan {
    /// The longest time between two samples with which each step still sees a new one.
    pub coarsest_ms: i64,
    /// The time of the last step.
    pub last_evaluation_ms: i64,
    /// The expression needs the last value of each interval, not its average.
    pub counter: bool,
    /// The expression needs the sum and count of each interval.
    pub average: bool,
}

/// The data source during one query.
pub trait QueryProvider {
    /// Whether the data source has a use for a [`TierPlan`].
    fn requests_tier_plan(&self) -> bool {
        false
    }

    /// Comes before the first `select`, when [`requests_tier_plan`](Self::requests_tier_plan) is true and the expression
    /// allows aggregated samples.
    fn set_tier_plan(&self, _plan: TierPlan) {}

    type Selection<'a>: SeriesSelection + 'a
    where
        Self: 'a;

    /// Starts the search for the series of one selector.
    fn select(
        &self,
        request: SelectionRequest<'_>,
        control: &Control,
    ) -> Result<Self::Selection<'_>, StorageError>;
}

/// The series of one selector.
pub trait SeriesSelection {
    type Series: Series;

    /// The next series, none after the last one. The engine checks the matchers again, so a selection may have more series
    /// than the request asks for. Series of one query with the same data must keep their order.
    fn next(&mut self, control: &Control) -> Result<Option<Self::Series>, StorageError>;

    /// The number of warnings about the selection. The engine asks after the last series or after an error.
    fn diagnostic_count(&self) -> usize {
        0
    }

    /// Calls `visit` with one of the warnings.
    fn diagnostic<R>(
        &self,
        _index: usize,
        _visit: impl for<'a> FnOnce(ProviderDiagnosticRef<'a>) -> R,
    ) -> R {
        panic!("selection has no diagnostics")
    }
}

/// A warning or an info that a data source adds to the answer.
#[derive(Clone, Copy, Debug)]
pub struct ProviderDiagnosticRef<'a> {
    pub message: &'a [u8],
    pub severity: Severity,
    /// The part of the expression that it is about.
    pub position: Option<Span>,
}

/// One series: its labels, and its samples through cursors.
pub trait Series {
    type Vector<'a>: VectorCursor
    where
        Self: 'a;

    /// The names of the labels are unique and in the order of their bytes, and they do not change while the series is
    /// open. A label with an empty value is allowed and counts as absent.
    fn label_count(&self) -> usize;

    fn label(&self, index: usize) -> LabelRef<'_>;

    /// Starts to read the samples in `bounds`. A series can have several cursors at a time.
    fn vector_cursor(
        &self,
        bounds: TimeBounds,
        control: &Control,
    ) -> Result<Self::Vector<'_>, StorageError>;
}

/// The labels of a series, for a reader that counts its work.
pub(crate) fn label_views<'a>(
    series: &'a impl Series,
    account: &QueryAccounting,
) -> Vec<LabelRef<'a>> {
    let mut views = Vec::new();
    for index in 0..series.label_count() {
        account.work(1);
        views.push(series.label(index));
    }
    views
}

/// What a cursor has at its position.
pub enum CursorNext<'a> {
    Point(SampleRef<'a>),
    /// The next sample is later than the time that was asked for.
    BeforeNext,
    /// There is no other sample in the bounds of the cursor, whatever time is asked for.
    End,
}

/// Reads the samples of a series, in the order of their times, which all differ.
///
/// A cursor has two positions. `next` goes forward and never back. `window` and `window_next` read again what `next` has
/// returned, for the windows of functions such as `max_over_time`. The time of `release` only grows, and no later call
/// asks for a sample before it, so a cursor can free those. All times are in the bounds with which the cursor was opened,
/// except that a release of everything is at one millisecond after them.
///
/// `row` belongs to the engine. A cursor needs nothing of it, but it can ask [`Row::is_releasing`].
pub trait VectorCursor {
    /// The next sample, if it is at `until_ms` or before.
    fn next(&mut self, until_ms: i64, row: &mut Row) -> Result<CursorNext<'_>, StorageError>;

    /// Samples before `from_ms` are not needed any more. `next` passes those that it did not return yet.
    fn release(&mut self, from_ms: i64, row: &mut Row) -> Result<(), StorageError>;

    /// Goes to the first sample at `first_ms` or later, to read again from there.
    fn window(&mut self, first_ms: i64, row: &mut Row) -> Result<(), StorageError>;

    /// The next sample to read again, if it is at `until_ms` or before. `End` after the last one that `next` returned, and
    /// also when the next one is later than `until_ms`.
    fn window_next(&mut self, until_ms: i64, row: &mut Row)
    -> Result<CursorNext<'_>, StorageError>;
}

#[cfg(any(test, feature = "fixtures"))]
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
    use super::*;
    use crate::base::accounting::QueryAccounting;
    use std::time::Duration;

    #[test]
    fn a_cancellation_wins_over_the_deadline() {
        let now = Instant::now();
        let (before, after) = (now - Duration::from_nanos(1), now + Duration::from_nanos(1));
        for cancelled in [false, true] {
            for (deadline, over) in [
                (None, false),
                (Some(before), true),
                (Some(now), true),
                (Some(after), false),
            ] {
                let control = Control {
                    deadline,
                    ..Control::default()
                };
                if cancelled {
                    control.cancellation.cancel();
                }
                let expected = match (cancelled, over) {
                    (true, _) => Err(Interrupted::Cancelled),
                    (false, true) => Err(Interrupted::Deadline),
                    (false, false) => Ok(()),
                };
                assert_eq!(control.check_at(|| now), expected);
            }
        }
    }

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
        let account = QueryAccounting::default();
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
        let account = QueryAccounting::default();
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
