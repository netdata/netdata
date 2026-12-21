// SPDX-License-Identifier: GPL-3.0-or-later
//! A consuming series walk whose operator can skip to its next required observation.
use super::*;
use crate::storage::CursorAction;

/// Keep the latest live histogram on its own cursor until its consumer has folded it.
enum Retention<'a> {
    Eager,
    Histogram {
        selected: Option<i64>,
        exact: Option<&'a mut dyn FnMut(crate::model::value::SampleValueRef<'_>)>,
    },
}

impl Retention<'_> {
    fn from(&self, next: i64) -> i64 {
        match self {
            Self::Histogram {
                selected: Some(time),
                ..
            } => next.min(*time),
            _ => next,
        }
    }

    fn observe(&mut self, sample: SampleRef<'_>, action: CursorAction, end: i64) {
        if let Self::Histogram { selected, exact } = self {
            *selected = (!matches!(sample.value, crate::model::value::SampleValueRef::Float(_))
                && !sample.value.is_stale())
            .then_some(sample.time_ms);
            if selected.is_some()
                && sample.time_ms == end
                && matches!(action, CursorAction::Stop)
                && let Some(fold) = exact
            {
                fold(sample.value);
            }
        }
    }
}

struct RowScheduledInput<'r, 'row, 'control, 'fold, S: SeriesSource> {
    reader: &'r mut SeriesReader<S>,
    row: &'row mut Row<'control>,
    retention: Retention<'fold>,
}

impl<S: SeriesSource> crate::eval::instant_select::ScheduledInput<ExecutionError>
    for RowScheduledInput<'_, '_, '_, '_, S>
{
    fn walk(
        self,
        bounds: TimeBounds,
        seek: Option<i64>,
        _control: &Control,
        _account: &QueryAccounting,
        mut visit: impl for<'a> FnMut(SampleRef<'a>, i64) -> Result<CursorAction, ExecutionError>,
    ) -> Result<ControlFlow<()>, ExecutionError> {
        let Self {
            reader,
            row,
            retention,
        } = self;
        let mut delivered = false;
        let flow = walk_row(
            reader,
            row,
            retention,
            bounds,
            seek,
            |sample, interval_ms| {
                delivered = true;
                visit(sample, interval_ms)
            },
        )?;
        // Each delivered point checked as it was read. A lookup that re-uses its held point
        // delivers none; without this a step over many such members would never check.
        if !delivered {
            row.tick()?;
        }
        Ok(flow)
    }
}

fn walk_row<S: SeriesSource>(
    reader: &mut SeriesReader<S>,
    row: &mut Row,
    retention: Retention<'_>,
    bounds: TimeBounds,
    seek: Option<i64>,
    visit: impl for<'a> FnMut(SampleRef<'a>, i64) -> Result<CursorAction, ExecutionError>,
) -> Result<ControlFlow<()>, ExecutionError> {
    if bounds.start_ms < reader.bounds.start_ms {
        return Err(StorageError::Invalid("selector reader bounds changed").into());
    }
    let bounds = TimeBounds {
        start_ms: bounds.start_ms,
        end_ms: bounds.end_ms.min(reader.bounds.end_ms),
    };
    if let Some(last) = reader.scanned_to() {
        if last > bounds.end_ms {
            return Err(StorageError::Invalid("selector reader moved backwards").into());
        }
        if last == bounds.end_ms {
            reader.check_stream()?;
            return Ok(ControlFlow::Continue(()));
        }
    }
    if bounds.start_ms > bounds.end_ms {
        reader.check_stream()?;
        return Ok(ControlFlow::Continue(()));
    }
    if reader
        .source
        .as_ref()
        .expect("checked stream")
        .value
        .exhausted()
    {
        reader.check_stream()?;
        reader.set_scanned_to(Some(bounds.end_ms));
        reader.release(retention.from(bounds.end_ms.saturating_add(1)), row)?;
        return Ok(ControlFlow::Continue(()));
    }
    reader.consume_schedule(bounds, seek, true, retention, row, visit)
}

pub(crate) fn visit_once_row<
    S: SeriesSource,
    P: crate::eval::instant_select::Projector<Error = ExecutionError>,
>(
    reader: &mut SeriesReader<S>,
    window: crate::eval::instant_select::InstantWindow,
    row: &mut Row,
    projector: &mut P,
    seed: Option<(i64, crate::eval::instant_select::ProjectedSeed<P::Value>)>,
) -> Result<crate::eval::instant_select::ProjectedSeed<P::Value>, ExecutionError> {
    visit_once_with_retention(reader, window, row, projector, seed, Retention::Eager)
}

pub(crate) fn visit_retained_histogram_row<
    S: SeriesSource,
    P: crate::eval::instant_select::Projector<Error = ExecutionError>,
>(
    reader: &mut SeriesReader<S>,
    window: crate::eval::instant_select::InstantWindow,
    row: &mut Row,
    projector: &mut P,
    seed: Option<(i64, crate::eval::instant_select::ProjectedSeed<P::Value>)>,
    previous_histogram: Option<i64>,
    exact: Option<&mut dyn FnMut(crate::model::value::SampleValueRef<'_>)>,
) -> Result<crate::eval::instant_select::ProjectedSeed<P::Value>, ExecutionError> {
    visit_once_with_retention(
        reader,
        window,
        row,
        projector,
        seed,
        Retention::Histogram {
            selected: previous_histogram,
            exact,
        },
    )
}

fn visit_once_with_retention<
    S: SeriesSource,
    P: crate::eval::instant_select::Projector<Error = ExecutionError>,
>(
    reader: &mut SeriesReader<S>,
    window: crate::eval::instant_select::InstantWindow,
    row: &mut Row,
    projector: &mut P,
    seed: Option<(i64, crate::eval::instant_select::ProjectedSeed<P::Value>)>,
    retention: Retention<'_>,
) -> Result<crate::eval::instant_select::ProjectedSeed<P::Value>, ExecutionError> {
    let arithmetic = Row::new(row.control, row.account);
    let outcome = {
        let input = RowScheduledInput {
            reader,
            row,
            retention,
        };
        crate::eval::instant_select::visit_once_with(input, window, &arithmetic, projector, seed)
    };
    row.absorb(&arithmetic);
    outcome
}

/// A one-shot fixed lookup needs the selected source start, which a compact resume seed omits.
pub(crate) fn visit_selected_row<
    S: SeriesSource,
    P: crate::eval::instant_select::Projector<Error = ExecutionError>,
>(
    reader: &mut SeriesReader<S>,
    window: crate::eval::instant_select::InstantWindow,
    row: &mut Row,
    projector: &mut P,
) -> Result<Option<(i64, i64, P::Value)>, ExecutionError> {
    let arithmetic = Row::new(row.control, row.account);
    let outcome = {
        let input = RowScheduledInput {
            reader,
            row,
            retention: Retention::Eager,
        };
        crate::eval::instant_select::visit_selected_with(input, window, &arithmetic, projector)
    };
    row.absorb(&arithmetic);
    outcome
}

/// Test entry: `visit_selected_row` with a schedule of several lookups and a visitor at each one.
/// The operators look up one tick per call; only tests give `scheduled` a longer schedule.
#[cfg(test)]
pub(crate) fn visit_scheduled_row<
    S: SeriesSource,
    P: crate::eval::instant_select::Projector<Error = ExecutionError>,
>(
    reader: &mut SeriesReader<S>,
    window: crate::eval::instant_select::InstantWindow,
    row: &mut Row,
    projector: P,
    next_lookup: impl FnMut() -> Result<Option<i64>, StorageError>,
    visit: impl FnMut(i64, Option<(i64, i64, &P::Value)>) -> Result<bool, ExecutionError>,
) -> Result<Option<(i64, i64, P::Value)>, ExecutionError> {
    let arithmetic = Row::new(row.control, row.account);
    let outcome = {
        let input = RowScheduledInput {
            reader,
            row,
            retention: Retention::Eager,
        };
        crate::eval::instant_select::visit_scheduled_with(
            input,
            window,
            &arithmetic,
            projector,
            next_lookup,
            visit,
        )
    };
    row.absorb(&arithmetic);
    outcome
}

/// Test entry: open `series` over the window's data bounds and run `visit_scheduled_row` in one row.
/// Errors come back as the storage errors the tests name.
#[cfg(test)]
pub(crate) fn select_scheduled<
    S: crate::storage::Series,
    P: crate::eval::instant_select::Projector<Error = ExecutionError>,
>(
    series: &S,
    window: crate::eval::instant_select::InstantWindow,
    control: &Control,
    account: &QueryAccounting,
    projector: P,
    next_lookup: impl FnMut() -> Result<Option<i64>, StorageError>,
) -> Result<Option<(i64, i64, P::Value)>, StorageError> {
    let selected = (|| {
        let mut reader = super::open_cursor(series, window.data_bounds, control, account)?;
        let mut row = Row::new(control, account);
        row.begin()?;
        let selected = visit_scheduled_row(
            &mut reader,
            window,
            &mut row,
            projector,
            next_lookup,
            |_, _| Ok(false),
        );
        drop(reader);
        row.end();
        selected
    })();
    selected.map_err(|error| match error {
        ExecutionError::Evaluation(crate::plan::rules::EvaluationError::Storage(error)) => error,
        ExecutionError::Evaluation(crate::plan::rules::EvaluationError::Interrupted(error)) => {
            StorageError::Interrupted(error)
        }
        other => panic!("unexpected scheduled selection error: {other:?}"),
    })
}

impl<S: SeriesSource> SeriesReader<S> {
    fn scheduled_terminal(&mut self) -> Result<(), ExecutionError> {
        let terminal = self
            .source
            .as_mut()
            .expect("checked stream")
            .value
            .scheduled_terminal();
        if let Some(error) = terminal {
            self.failed = true;
            return Err(error);
        }
        Ok(())
    }

    fn consume_schedule(
        &mut self,
        bounds: TimeBounds,
        initial_seek: Option<i64>,
        resumable: bool,
        mut retention: Retention<'_>,
        row: &mut Row,
        mut visit: impl FnMut(SampleRef<'_>, i64) -> Result<CursorAction, ExecutionError>,
    ) -> Result<ControlFlow<()>, ExecutionError> {
        self.check_stream()?;
        if let Some(target) = initial_seek {
            let start = self
                .scanned_to()
                .map_or(bounds.start_ms, |last| last.saturating_add(1));
            if target < start {
                return Err(StorageError::Invalid("invalid scheduled resume seek").into());
            }
            // The deferred form of a seek past the end (below). An `@` selector in an unvisited
            // aggregation parameter moves its lookup with the step, past the reader's end.
            if target > bounds.end_ms {
                self.set_scanned_to(Some(bounds.end_ms));
                self.release(retention.from(bounds.end_ms.saturating_add(1)), row)?;
                self.seek_storage(target, row)?;
                self.scheduled_terminal()?;
                return Ok(ControlFlow::Continue(()));
            }
            self.seek_to(target, row)?;
        }
        loop {
            let Some(point) = self.next_until(bounds.end_ms, row)? else {
                self.release(retention.from(bounds.end_ms.saturating_add(1)), row)?;
                self.scheduled_terminal()?;
                return Ok(ControlFlow::Continue(()));
            };
            let sample = point.sample;
            let sample_time = sample.time_ms;
            let interval_ms = i64::from(point.rollup_interval_s) * 1000;
            let action = visit(sample, interval_ms)?;
            retention.observe(sample, action, bounds.end_ms);
            drop(point);
            match action {
                CursorAction::Next => {
                    self.release(retention.from(sample_time.saturating_add(1)), row)?;
                }
                CursorAction::Stop => {
                    if resumable {
                        self.set_scanned_to(Some(bounds.end_ms));
                        self.release(retention.from(bounds.end_ms.saturating_add(1)), row)?;
                    } else {
                        self.release(retention.from(sample_time.saturating_add(1)), row)?;
                    }
                    self.scheduled_terminal()?;
                    return Ok(ControlFlow::Break(()));
                }
                CursorAction::Seek(target) => {
                    if target <= sample_time {
                        return Err(StorageError::Invalid("nonadvancing cursor seek").into());
                    }
                    if target > bounds.end_ms {
                        self.set_scanned_to(Some(bounds.end_ms));
                        self.release(retention.from(bounds.end_ms.saturating_add(1)), row)?;
                        self.seek_storage(target, row)?;
                        self.scheduled_terminal()?;
                        return Ok(ControlFlow::Continue(()));
                    }
                    self.seek_to(target, row)?;
                }
            }
        }
    }
}
