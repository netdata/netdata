// SPDX-License-Identifier: GPL-3.0-or-later
//! A consuming series walk whose operator can skip to its next required observation.
use super::*;
use crate::storage::CursorAction;

impl<S: SeriesSource> crate::eval::instant_select::ScheduledInput<ExecutionError>
    for SeriesReader<S>
{
    fn walk(
        self,
        bounds: TimeBounds,
        seek: Option<i64>,
        control: &Control,
        account: &QueryAccounting,
        visit: impl for<'a> FnMut(SampleRef<'a>, i64) -> Result<CursorAction, ExecutionError>,
    ) -> Result<ControlFlow<()>, ExecutionError> {
        if self.bounds.start_ms != bounds.start_ms || self.bounds.end_ms != bounds.end_ms {
            return Err(StorageError::Invalid("selector reader bounds changed").into());
        }
        if self.scanned_to().is_some() || seek.is_some() {
            return Err(StorageError::Invalid("schedule requires a fresh series reader").into());
        }
        let mut reader = self;
        let mut row = Row::new(control, account);
        row.begin()?;
        let result =
            reader.consume_schedule(bounds, None, false, Retention::Eager, &mut row, visit);
        reader.sync_resources();
        row.end();
        result
    }
}

impl<S: SeriesSource> crate::eval::instant_select::ScheduledInput<ExecutionError>
    for &mut SeriesReader<S>
{
    fn walk(
        self,
        bounds: TimeBounds,
        seek: Option<i64>,
        control: &Control,
        account: &QueryAccounting,
        visit: impl for<'a> FnMut(SampleRef<'a>, i64) -> Result<CursorAction, ExecutionError>,
    ) -> Result<ControlFlow<()>, ExecutionError> {
        let mut row = Row::new(control, account);
        row.begin()?;
        if bounds.start_ms < self.bounds.start_ms {
            return Err(StorageError::Invalid("selector reader bounds changed").into());
        }
        let bounds = TimeBounds {
            start_ms: bounds.start_ms,
            end_ms: bounds.end_ms.min(self.bounds.end_ms),
        };
        if let Some(last) = self.scanned_to() {
            if last > bounds.end_ms {
                return Err(StorageError::Invalid("selector reader moved backwards").into());
            }
            if last == bounds.end_ms {
                self.check_stream()?;
                return Ok(ControlFlow::Continue(()));
            }
        }
        if bounds.start_ms > bounds.end_ms {
            self.check_stream()?;
            return Ok(ControlFlow::Continue(()));
        }
        if self
            .source
            .as_ref()
            .expect("checked stream")
            .value
            .exhausted()
        {
            self.check_stream()?;
            self.set_scanned_to(Some(bounds.end_ms));
            self.release(bounds.end_ms.saturating_add(1), &mut row)?;
            return Ok(ControlFlow::Continue(()));
        }
        let result = self.consume_schedule(bounds, seek, true, Retention::Eager, &mut row, visit);
        self.sync_resources();
        row.end();
        result
    }
}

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
                CursorAction::SeekInitial(_) => {
                    return Err(StorageError::Invalid("invalid scheduled seek").into());
                }
            }
        }
    }
}
