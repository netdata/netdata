// SPDX-License-Identifier: GPL-3.0-or-later
//! A consuming series walk whose operator can skip to its next required observation.
use super::*;
use crate::storage::{CursorAction, PageWalk};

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
            self.release_through(bounds.end_ms, control, account)?;
            return Ok(ControlFlow::Continue(()));
        }
        self.consume_schedule(bounds, seek, true, control, account, visit)
    }
}

impl<S: SeriesSource> SeriesReader<S> {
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
        let mut start = self
            .scanned_to
            .map_or(bounds.start_ms, |last| last.saturating_add(1));
        if start > bounds.end_ms {
            return Ok(ControlFlow::Continue(()));
        }
        // The logical visit ends at this tick, but validation still uses the cursor's full bounds
        // so the first successor remains available to the selector.
        let walk_bounds = TimeBounds {
            start_ms: start,
            end_ms: self.bounds.end_ms,
        };
        let mut walk = PageWalk::new(walk_bounds);
        if let Some(target) = initial_seek {
            if target < start || target > bounds.end_ms {
                return Err(StorageError::Invalid("invalid scheduled resume seek").into());
            }
            let through = target.saturating_sub(1);
            self.scanned_to = Some(through);
            self.release_through(through, control, account)?;
            let source = self.source.as_mut().expect("checked stream");
            let result = source.value.seek_consuming(target, control, account);
            source.lease.update(source.value.resources());
            self.finish(result, control, account)?;
            walk.after_seek(target);
            start = target;
        }
        loop {
            let source = self.source.as_mut().expect("checked stream");
            let maximum = source.value.max_page_samples();
            let mut action = CursorAction::Next;
            let mut yielded = None;
            let mut failure = None;
            let mut computed_previous = None;
            let mut stride = ControlStride::new(control);
            let mut receive = |batch: Batch<'_>| -> Result<Option<i64>, ExecutionError> {
                match batch {
                    Batch::Computed(sample) => {
                        validate_walk_sample::<ExecutionError>(
                            sample,
                            walk_bounds,
                            start,
                            None,
                            &mut computed_previous,
                            &mut stride,
                            account,
                        )?;
                        if matches!(action, CursorAction::Next)
                            || matches!(action, CursorAction::Seek(target) if target <= sample.time_ms)
                        {
                            action = visit(sample, 0)?;
                            if matches!(action, CursorAction::Seek(target) if target <= sample.time_ms)
                                || matches!(action, CursorAction::SeekInitial(_))
                            {
                                return Err(StorageError::Invalid("invalid scheduled seek").into());
                            }
                        }
                        // Complete the producer's interval so its own terminal error remains observable.
                    }
                    batch @ (Batch::Page(_) | Batch::CurrentPage(_)) => {
                        let (samples, range, acquired) = match batch {
                            Batch::Page(page) => {
                                source.lease.update(page.resources);
                                let samples = page.samples;
                                (samples, 0..samples.len(), true)
                            }
                            Batch::CurrentPage(page) => (page.samples, page.range, false),
                            Batch::Computed(_) => unreachable!(),
                        };
                        if samples.is_empty()
                            || samples.len() > maximum
                            || range.start >= range.end
                            || range.end > samples.len()
                        {
                            return Err(StorageError::Invalid("invalid stream page size").into());
                        }
                        if acquired && !matches!(samples, PageSamples::Adapted(_)) {
                            account.page(samples.len());
                        }
                        let mut borrow = account.hold(MemoryKind::BorrowedView, 0);
                        page_bytes(samples, account, &mut borrow)?;
                        control.check()?;
                        action = walk.visit_range(
                            samples,
                            range.clone(),
                            true,
                            control,
                            account,
                            |sample, _, interval| visit(sample, interval),
                        )?;
                        if matches!(action, CursorAction::SeekInitial(_)) {
                            return Err(StorageError::Invalid("invalid scheduled seek").into());
                        }
                        let last = samples.sample(range.end - 1).time_ms;
                        let through = if resumable {
                            match action {
                                CursorAction::Stop => Some(bounds.end_ms),
                                CursorAction::Seek(target) => {
                                    Some(target.saturating_sub(1).min(bounds.end_ms))
                                }
                                _ if last < bounds.end_ms => Some(last),
                                _ => None,
                            }
                        } else if last < bounds.end_ms || !matches!(action, CursorAction::Next) {
                            Some(last)
                        } else {
                            None
                        };
                        return Ok(through);
                    }
                }
                Ok(None)
            };
            let result = source.value.visit_consuming(
                TimeBounds {
                    start_ms: start,
                    end_ms: bounds.end_ms,
                },
                control,
                account,
                |batch| {
                    if failure.is_none() && yielded.is_none() {
                        match receive(batch) {
                            Ok(through) => yielded = through,
                            Err(error) => failure = Some(error),
                        }
                    }
                    if failure.is_some() || yielded.is_some() {
                        ControlFlow::Break(())
                    } else {
                        ControlFlow::Continue(())
                    }
                },
            );
            source.lease.update(source.value.resources());
            self.finish(failure.map_or(result, Err), control, account)?;
            let through = yielded.unwrap_or(bounds.end_ms);
            self.scanned_to = Some(through);
            self.release_through(through, control, account)?;
            if matches!(action, CursorAction::Stop) {
                return Ok(ControlFlow::Break(()));
            }
            if yielded.is_none() {
                return Ok(ControlFlow::Continue(()));
            }
            match action {
                CursorAction::Next => start = through + 1,
                CursorAction::Seek(target) => {
                    let source = self.source.as_mut().expect("checked stream");
                    let result = source.value.seek_consuming(target, control, account);
                    source.lease.update(source.value.resources());
                    self.finish(result, control, account)?;
                    if target > bounds.end_ms {
                        self.scanned_to = Some(bounds.end_ms);
                        self.release_through(bounds.end_ms, control, account)?;
                        return Ok(ControlFlow::Continue(()));
                    }
                    walk.after_seek(target);
                    start = target;
                }
                CursorAction::SeekInitial(_) | CursorAction::Stop => {
                    return Err(StorageError::Invalid("invalid scheduled seek").into());
                }
            }
        }
    }
}
