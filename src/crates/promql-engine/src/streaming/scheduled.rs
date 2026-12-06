// SPDX-License-Identifier: GPL-3.0-or-later
//! A consuming series walk whose operator can skip to its next required observation.
use super::*;
use crate::storage::CursorAction;

impl<S: SeriesSource> crate::instant_select::ScheduledInput<ExecutionError> for SeriesReader<S> {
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
        if self.scanned_to.is_some() || seek.is_some() {
            return Err(StorageError::Invalid("schedule requires a fresh series reader").into());
        }
        let mut reader = self;
        reader.consume_schedule(bounds, None, false, control, account, visit)
    }
}

impl<S: SeriesSource> crate::instant_select::ScheduledInput<ExecutionError>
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
        if bounds.start_ms < self.bounds.start_ms {
            return Err(StorageError::Invalid("selector reader bounds changed").into());
        }
        let bounds = TimeBounds {
            start_ms: bounds.start_ms,
            end_ms: bounds.end_ms.min(self.bounds.end_ms),
        };
        if let Some(last) = self.scanned_to {
            if last > bounds.end_ms {
                return Err(StorageError::Invalid("selector reader moved backwards").into());
            }
            if last == bounds.end_ms {
                self.check(control, account)?;
                return Ok(ControlFlow::Continue(()));
            }
        }
        if bounds.start_ms > bounds.end_ms {
            self.check(control, account)?;
            return Ok(ControlFlow::Continue(()));
        }
        if self
            .source
            .as_ref()
            .expect("checked stream")
            .value
            .exhausted()
        {
            self.check(control, account)?;
            self.scanned_to = Some(bounds.end_ms);
            let mut row = Row::new(control, account);
            self.release(bounds.end_ms.saturating_add(1), &mut row)?;
            return Ok(ControlFlow::Continue(()));
        }
        self.consume_schedule(bounds, seek, true, control, account, visit)
    }
}

impl<S: SeriesSource> SeriesReader<S> {
    fn scheduled_terminal(
        &mut self,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        let terminal = self
            .source
            .as_mut()
            .expect("checked stream")
            .value
            .scheduled_terminal();
        if let Some(error) = terminal {
            self.finish(Err(error), control, account)?;
        }
        Ok(())
    }

    fn consume_schedule(
        &mut self,
        bounds: TimeBounds,
        initial_seek: Option<i64>,
        resumable: bool,
        control: &Control,
        account: &QueryAccounting,
        mut visit: impl FnMut(SampleRef<'_>, i64) -> Result<CursorAction, ExecutionError>,
    ) -> Result<ControlFlow<()>, ExecutionError> {
        self.check(control, account)?;
        let mut row = Row::new(control, account);
        if let Some(target) = initial_seek {
            let start = self
                .scanned_to
                .map_or(bounds.start_ms, |last| last.saturating_add(1));
            if target < start || target > bounds.end_ms {
                return Err(StorageError::Invalid("invalid scheduled resume seek").into());
            }
            self.seek_to(target, &mut row)?;
        }
        loop {
            let Some(point) = self.next_until(bounds.end_ms, &mut row)? else {
                self.release(bounds.end_ms.saturating_add(1), &mut row)?;
                self.scheduled_terminal(control, account)?;
                return Ok(ControlFlow::Continue(()));
            };
            let sample = point.sample;
            let sample_time = sample.time_ms;
            let interval_ms = i64::from(point.rollup_interval_s) * 1000;
            let action = visit(sample, interval_ms)?;
            drop(point);
            match action {
                CursorAction::Next => {
                    self.release(sample_time.saturating_add(1), &mut row)?;
                }
                CursorAction::Stop => {
                    if resumable {
                        self.scanned_to = Some(bounds.end_ms);
                        self.release(bounds.end_ms.saturating_add(1), &mut row)?;
                    } else {
                        self.release(sample_time.saturating_add(1), &mut row)?;
                    }
                    self.scheduled_terminal(control, account)?;
                    return Ok(ControlFlow::Break(()));
                }
                CursorAction::Seek(target) => {
                    if target <= sample_time {
                        return Err(StorageError::Invalid("nonadvancing cursor seek").into());
                    }
                    if target > bounds.end_ms {
                        self.scanned_to = Some(bounds.end_ms);
                        self.release(bounds.end_ms.saturating_add(1), &mut row)?;
                        self.seek_storage(target, &mut row)?;
                        self.scheduled_terminal(control, account)?;
                        return Ok(ControlFlow::Continue(()));
                    }
                    self.seek_to(target, &mut row)?;
                }
                CursorAction::SeekInitial(_) => {
                    return Err(StorageError::Invalid("invalid scheduled seek").into());
                }
            }
        }
    }
}
