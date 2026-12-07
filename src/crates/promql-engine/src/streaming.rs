// SPDX-License-Identifier: GPL-3.0-or-later
//! Qualification interface for one independent consumer of a stored or computed series.
#[cfg(test)]
use crate::storage::{ControlStride, validate_walk_sample};
use crate::{
    accounting::{MemoryKind, QueryAccounting},
    execution::ExecutionError,
    storage::{
        Control, PageSamples, ProviderResources, ResourceOwner, ResourcePolicy, SamplePage,
        StorageError, TimeBounds, page_bytes, validate_stream_sample,
    },
    value::SampleRef,
};
use std::ops::ControlFlow;

mod cursor;
pub(crate) use cursor::{CursorSource, open_cursor};
pub(crate) use cursor::{
    MatrixInterval, MatrixStream, open_matrix, open_window_cursor, read_matrix,
};
mod memory;
#[cfg(test)]
pub(crate) use memory::computed_floats;
pub(crate) use memory::{DirectFloatReader, direct_floats};
mod scheduled;
pub(crate) use scheduled::{visit_once_row, visit_selected_row};
pub(crate) mod selector;
mod vector;
pub(crate) use vector::{Point, Row, Vector, checked_point};

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum Read {
    Forward,
    Replay,
}

pub enum Batch<'a> {
    Page(SamplePage<'a>),
    CurrentPage(CurrentPage<'a>),
    Computed(SampleRef<'a>),
}

/// Positions from a page whose structure and storage cost were checked on acquisition.
pub struct CurrentPage<'a> {
    samples: PageSamples<'a>,
    range: std::ops::Range<usize>,
}

#[cfg(test)]
#[derive(Clone, Copy, PartialEq)]
enum Stop {
    Exhaust,
    AtEndpoint,
}

#[derive(Default)]
pub(crate) struct Endpoint {
    pub(crate) next_sample_ms: Option<i64>,
    pub(crate) exhausted: bool,
}

/// A successful visit examines the entire inclusive interval, including gaps.
/// A borrowed page may extend past the requested endpoint within the opening
/// bounds. The consumer charges the whole page and visits its requested prefix.
/// A break ends delivery immediately. The reader owns the consumer's error.
pub(crate) trait SeriesSource {
    #[doc(hidden)]
    type Owner: ResourcePolicy;
    fn resources(&self) -> ProviderResources;
    fn sync_resources(&mut self) {}
    /// True when the current position has reached the end of the opening bounds.
    fn exhausted(&self) -> bool {
        false
    }
    fn max_page_samples(&self) -> usize {
        1
    }
    /// Return the next point at or before bounds.end_ms. A later point remains unread.
    fn next_point(
        &mut self,
        bounds: TimeBounds,
        row: &mut Row,
    ) -> Result<Option<Point<'_>>, ExecutionError>;
    /// The first retained successor, if the last operation stopped at a logical endpoint.
    fn next_sample_ms(&self) -> Option<i64> {
        None
    }
    /// A computed producer finishes its interval before a scheduled Stop becomes visible.
    fn scheduled_terminal(&mut self) -> Option<ExecutionError> {
        None
    }
    fn visit(
        &mut self,
        read: Read,
        bounds: TimeBounds,
        control: &Control,
        account: &QueryAccounting,
        emit: impl FnMut(Batch<'_>) -> ControlFlow<()>,
    ) -> Result<(), ExecutionError>;
    fn visit_row(
        &mut self,
        read: Read,
        bounds: TimeBounds,
        row: &mut Row,
        emit: impl FnMut(Batch<'_>) -> ControlFlow<()>,
    ) -> Result<(), ExecutionError> {
        self.visit(read, bounds, row.control, row.account, emit)
    }
    /// Honor an explicit forward seek between released batches. A producer can start
    /// its next interval directly. Cursor-backed sources own any resulting seek error.
    fn seek_consuming(
        &mut self,
        _time_ms: i64,
        _control: &Control,
        _account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        Ok(())
    }
    fn seek_consuming_row(&mut self, time_ms: i64, row: &mut Row) -> Result<(), ExecutionError> {
        self.seek_consuming(time_ms, row.control, row.account)
    }
    /// The consumer permanently releases positions through this timestamp, inclusively.
    fn release_through(
        &mut self,
        time_ms: i64,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError>;
}

pub(crate) struct SeriesReader<S: SeriesSource> {
    source: Option<ResourceOwner<S, <S as SeriesSource>::Owner>>,
    bounds: TimeBounds,
    scanned_to: Option<i64>,
    released_through: Option<i64>,
    previous: Option<i64>,
    eof: bool,
    failed: bool,
}

impl<S: SeriesSource> SeriesReader<S> {
    pub fn new(
        source: S,
        bounds: TimeBounds,
        account: &QueryAccounting,
    ) -> Result<Self, StorageError> {
        let resources = source.resources();
        let source = ResourceOwner::<S, S::Owner>::with_policy(source, resources, account);
        if bounds.start_ms > bounds.end_ms || source.value.max_page_samples() == 0 {
            return Err(StorageError::Invalid("invalid stream bounds or page size"));
        }
        Ok(Self {
            source: Some(source),
            bounds,
            scanned_to: None,
            released_through: None,
            previous: None,
            eof: false,
            failed: false,
        })
    }

    /// None means that even the first timestamp has yet to be examined.
    pub fn scanned_to(&self) -> Option<i64> {
        self.scanned_to
    }

    pub(crate) fn sync_resources(&mut self) {
        let Some(source) = self.source.as_mut() else {
            return;
        };
        source.value.sync_resources();
        source.lease.update(source.value.resources());
    }

    /// Terminal publication must follow the producing cursor's release and destruction.
    pub(crate) fn close(&mut self, row: &Row) -> Result<(), ExecutionError> {
        self.sync_resources();
        let result = if let Some(through) = self.scanned_to {
            let mut release_row = Row::new(row.control, row.account);
            let result = self.release(through.saturating_add(1), &mut release_row);
            row.absorb(&release_row);
            result
        } else {
            Ok(())
        };
        self.sync_resources();
        drop(self.source.take());
        result
    }

    pub(crate) fn bounds(&self) -> TimeBounds {
        self.bounds
    }

    /// None is the position beyond the largest representable timestamp.
    pub fn keep_from(&self) -> Option<i64> {
        self.released_through
            .map_or(Some(self.bounds.start_ms), |time| time.checked_add(1))
    }

    #[cfg(test)]
    pub fn advance_to(
        &mut self,
        end_ms: i64,
        control: &Control,
        account: &QueryAccounting,
        visit: impl FnMut(SampleRef<'_>, i64) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        self.advance(end_ms, Stop::Exhaust, control, account, visit)
            .map(|_| ())
    }

    /// Once the endpoint has been examined, a selector has no reason to poll its successor.
    #[cfg(test)]
    pub(crate) fn advance_to_endpoint(
        &mut self,
        end_ms: i64,
        control: &Control,
        account: &QueryAccounting,
        visit: impl FnMut(SampleRef<'_>, i64) -> Result<(), ExecutionError>,
    ) -> Result<Endpoint, ExecutionError> {
        self.advance(end_ms, Stop::AtEndpoint, control, account, visit)
    }

    #[cfg(test)]
    fn window_end(&self, end_ms: i64) -> (i64, Stop) {
        if end_ms <= self.bounds.end_ms {
            (end_ms.max(self.bounds.start_ms), Stop::AtEndpoint)
        } else {
            (self.bounds.end_ms, Stop::Exhaust)
        }
    }

    /// Stop at an exact right endpoint or its first successor. A clipped window needs EOF.
    #[cfg(test)]
    pub(crate) fn advance_window(
        &mut self,
        end_ms: i64,
        control: &Control,
        account: &QueryAccounting,
        visit: impl FnMut(SampleRef<'_>, i64) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        let (through, stop) = self.window_end(end_ms);
        self.advance(through, stop, control, account, visit)
            .map(|_| ())
    }

    #[cfg(test)]
    pub(crate) fn replay_window(
        &mut self,
        start_ms: i64,
        end_ms: i64,
        control: &Control,
        account: &QueryAccounting,
        visit: impl FnMut(SampleRef<'_>, i64) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        let (end_ms, stop) = self.window_end(end_ms);
        self.revisit(
            TimeBounds { start_ms, end_ms },
            control,
            account,
            stop,
            visit,
        )
    }

    #[cfg(test)]
    fn check_forward(
        &mut self,
        end_ms: i64,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        self.check(control, account)?;
        if end_ms < self.bounds.start_ms
            || end_ms > self.bounds.end_ms
            || self.scanned_to.is_some_and(|last| end_ms < last)
        {
            return Err(StorageError::Invalid("forward time outside stream bounds").into());
        }
        Ok(())
    }

    #[cfg(test)]
    fn advance(
        &mut self,
        end_ms: i64,
        stop: Stop,
        control: &Control,
        account: &QueryAccounting,
        visit: impl FnMut(SampleRef<'_>, i64) -> Result<(), ExecutionError>,
    ) -> Result<Endpoint, ExecutionError> {
        self.check_forward(end_ms, control, account)?;
        if self.scanned_to != Some(end_ms) {
            // A previous endpoint is strictly less than end_ms, even at i64::MAX.
            let start_ms = self
                .scanned_to
                .map_or(self.bounds.start_ms, |last| last + 1);
            let (_, endpoint) = self.visit(
                Read::Forward,
                TimeBounds { start_ms, end_ms },
                control,
                account,
                stop,
                visit,
            )?;
            self.scanned_to = Some(end_ms);
            return Ok(endpoint);
        }
        Ok(Endpoint {
            next_sample_ms: None,
            exhausted: self
                .source
                .as_ref()
                .expect("checked stream")
                .value
                .exhausted(),
        })
    }

    #[cfg(test)]
    pub fn replay(
        &mut self,
        bounds: TimeBounds,
        control: &Control,
        account: &QueryAccounting,
        visit: impl FnMut(SampleRef<'_>, i64) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        self.revisit(bounds, control, account, Stop::Exhaust, visit)
    }

    #[cfg(test)]
    fn revisit(
        &mut self,
        bounds: TimeBounds,
        control: &Control,
        account: &QueryAccounting,
        stop: Stop,
        visit: impl FnMut(SampleRef<'_>, i64) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        self.check(control, account)?;
        if bounds.start_ms > bounds.end_ms
            || self.keep_from().is_none_or(|first| bounds.start_ms < first)
            || self.scanned_to.is_none_or(|last| bounds.end_ms > last)
        {
            return Err(StorageError::Invalid("replay outside retained stream interval").into());
        }
        self.visit(Read::Replay, bounds, control, account, stop, visit)
            .map(|_| ())
    }

    #[cfg(test)]
    pub fn release_through(
        &mut self,
        time_ms: i64,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        self.check(control, account)?;
        if time_ms < self.bounds.start_ms
            || self.scanned_to.is_none_or(|last| time_ms > last)
            || self.released_through.is_some_and(|old| time_ms < old)
        {
            return Err(StorageError::Invalid("release outside examined stream interval").into());
        }
        if self.released_through != Some(time_ms) {
            let source = self.source.as_mut().expect("checked stream");
            let result = source.value.release_through(time_ms, control, account);
            source.lease.update(source.value.resources());
            self.finish(result, control, account)?;
            self.released_through = Some(time_ms);
        }
        Ok(())
    }

    fn release_row(&mut self, time_ms: i64, row: &mut Row) -> Result<(), ExecutionError> {
        self.check_stream()?;
        if time_ms < self.bounds.start_ms
            || self.scanned_to.is_none_or(|last| time_ms > last)
            || self.released_through.is_some_and(|old| time_ms < old)
        {
            return Err(StorageError::Invalid("release outside examined stream interval").into());
        }
        if self.released_through != Some(time_ms) {
            let source = self.source.as_mut().expect("checked stream");
            if let Err(error) = source
                .value
                .release_through(time_ms, row.control, row.account)
            {
                self.failed = true;
                return Err(error);
            }
            self.released_through = Some(time_ms);
        }
        Ok(())
    }

    #[cfg(test)]
    fn visit(
        &mut self,
        read: Read,
        bounds: TimeBounds,
        control: &Control,
        account: &QueryAccounting,
        stop: Stop,
        mut visit: impl FnMut(SampleRef<'_>, i64) -> Result<(), ExecutionError>,
    ) -> Result<(i64, Endpoint), ExecutionError> {
        self.visit_until(read, bounds, control, account, stop, |s, interval| {
            visit(*s, interval)?;
            Ok(ControlFlow::Continue(()))
        })
    }

    #[cfg(test)]
    fn visit_until(
        &mut self,
        read: Read,
        bounds: TimeBounds,
        control: &Control,
        account: &QueryAccounting,
        stop: Stop,
        mut visit: impl FnMut(&SampleRef<'_>, i64) -> Result<ControlFlow<i64>, ExecutionError>,
    ) -> Result<(i64, Endpoint), ExecutionError> {
        let source = self.source.as_mut().expect("checked stream");
        let maximum = source.value.max_page_samples();
        let physical = TimeBounds {
            start_ms: bounds.start_ms,
            end_ms: self.bounds.end_ms,
        };
        let mut previous = None;
        let mut next_sample_ms = None;
        let mut stride = ControlStride::new(control);
        let mut deliver = |sample: &SampleRef<'_>, interval_ms, allowed| {
            validate_walk_sample::<ExecutionError>(
                *sample,
                allowed,
                bounds.start_ms,
                None,
                &mut previous,
                &mut stride,
                account,
            )?;
            if sample.time_ms <= bounds.end_ms {
                let progress = visit(sample, interval_ms)?;
                if let ControlFlow::Break(through) = progress
                    && !(bounds.start_ms..=sample.time_ms).contains(&through)
                {
                    return Err(StorageError::Invalid("invalid examined window position").into());
                }
                return Ok(progress);
            } else if stop == Stop::AtEndpoint && next_sample_ms.is_none() {
                next_sample_ms = Some(sample.time_ms);
            }
            Ok(ControlFlow::Continue(()))
        };
        let mut receive = |batch: Batch<'_>| -> Result<ControlFlow<i64>, ExecutionError> {
            let (samples, range) = match batch {
                Batch::Computed(sample) => return deliver(&sample, 0, bounds),
                Batch::Page(page) => {
                    source.lease.update(page.resources);
                    if page.samples.is_empty() || page.samples.len() > maximum {
                        return Err(StorageError::Invalid("invalid stream page size").into());
                    }
                    if !matches!(page.samples, PageSamples::Adapted(_)) {
                        account.page(page.samples.len());
                    }
                    (page.samples, 0..page.samples.len())
                }
                Batch::CurrentPage(page) => (page.samples, page.range),
            };
            let mut borrow = account.hold(MemoryKind::BorrowedView, 0);
            page_bytes(samples, account, &mut borrow)?;
            control.check()?;
            let interval_ms = samples.rollup_interval_ms();
            for index in range {
                if let ControlFlow::Break(through) =
                    deliver(&samples.sample(index), interval_ms, physical)?
                {
                    return Ok(ControlFlow::Break(through));
                }
            }
            Ok(ControlFlow::Continue(()))
        };
        let mut yielded = None;
        let mut consumer_error = None;
        let dispatch = |batch: Batch<'_>| {
            if consumer_error.is_none() && yielded.is_none() {
                let last = match &batch {
                    Batch::CurrentPage(p) if stop != Stop::Exhaust => {
                        Some(p.samples.sample(p.range.end - 1).time_ms)
                    }
                    Batch::Page(p)
                        if stop != Stop::Exhaust
                            && !p.samples.is_empty()
                            && p.samples.len() <= maximum =>
                    {
                        Some(p.samples.sample(p.samples.len() - 1).time_ms)
                    }
                    _ => None,
                };
                match receive(batch) {
                    Err(error) => consumer_error = Some(error),
                    Ok(ControlFlow::Break(through)) => yielded = Some(through),
                    Ok(ControlFlow::Continue(())) => {
                        yielded = match stop {
                            Stop::Exhaust => None,
                            Stop::AtEndpoint => {
                                last.filter(|t| *t >= bounds.end_ms).map(|_| bounds.end_ms)
                            }
                        };
                    }
                }
            }
            if consumer_error.is_some() || yielded.is_some() {
                ControlFlow::Break(())
            } else {
                ControlFlow::Continue(())
            }
        };
        let result = source.value.visit(read, bounds, control, account, dispatch);
        let exhausted = stop == Stop::AtEndpoint && source.value.exhausted();
        source.lease.update(source.value.resources());
        self.finish(consumer_error.map_or(result, Err), control, account)?;
        Ok((
            yielded.unwrap_or(bounds.end_ms),
            Endpoint {
                next_sample_ms,
                exhausted,
            },
        ))
    }

    fn window_row(
        &mut self,
        first_ms: i64,
        row: &mut Row,
        visit: &mut impl FnMut(Point<'_>) -> Result<ControlFlow<()>, ExecutionError>,
    ) -> Result<(), ExecutionError> {
        self.check_stream()?;
        if self.keep_from().is_none_or(|first| first_ms < first) {
            return Err(StorageError::Invalid("replay outside retained stream interval").into());
        }
        let Some(to) = self.scanned_to else {
            return Ok(());
        };
        if first_ms > to {
            return Ok(());
        }
        let bounds = TimeBounds {
            start_ms: first_ms,
            end_ms: to,
        };
        let physical = TimeBounds {
            start_ms: first_ms,
            end_ms: self.bounds.end_ms,
        };
        let control = row.control;
        let account = row.account;
        let mut source_row = Row::new(control, account);
        let source = self.source.as_mut().expect("checked stream");
        let maximum = source.value.max_page_samples();
        let mut previous = None;
        let mut failure = None;
        let mut stopped = false;
        let mut dispatch = |batch: Batch<'_>| -> ControlFlow<()> {
            if failure.is_some() || stopped {
                return ControlFlow::Break(());
            }
            let result = (|| -> Result<(), ExecutionError> {
                let (samples, range) = match batch {
                    Batch::Computed(sample) => {
                        if sample.time_ms > to {
                            stopped = true;
                            return Ok(());
                        }
                        validate_stream_sample(sample, bounds, first_ms, &mut previous, row)?;
                        let flow = visit(checked_point(sample, 0)?)?;
                        stopped = flow.is_break() || sample.time_ms == to;
                        return Ok(());
                    }
                    Batch::Page(page) => {
                        if page.samples.is_empty() || page.samples.len() > maximum {
                            return Err(StorageError::Invalid("invalid stream page size").into());
                        }
                        if !matches!(page.samples, PageSamples::Adapted(_)) {
                            account.page(page.samples.len());
                        }
                        (page.samples, 0..page.samples.len())
                    }
                    Batch::CurrentPage(page) => (page.samples, page.range),
                };
                let mut borrow = account.hold(MemoryKind::BorrowedView, 0);
                page_bytes(samples, account, &mut borrow)?;
                let interval_ms = samples.rollup_interval_ms();
                for index in range {
                    let sample = samples.sample(index);
                    if sample.time_ms > to {
                        stopped = true;
                        break;
                    }
                    validate_stream_sample(sample, physical, first_ms, &mut previous, row)?;
                    let flow = visit(checked_point(sample, interval_ms)?)?;
                    if flow.is_break() || sample.time_ms == to {
                        stopped = true;
                        break;
                    }
                }
                Ok(())
            })();
            if let Err(error) = result {
                failure = Some(error);
            }
            if failure.is_some() || stopped {
                ControlFlow::Break(())
            } else {
                ControlFlow::Continue(())
            }
        };
        let result = source
            .value
            .visit_row(Read::Replay, bounds, &mut source_row, &mut dispatch);
        row.absorb(&source_row);
        if let Err(error) = failure.map_or(result, Err) {
            source.value.sync_resources();
            source.lease.update(source.value.resources());
            self.failed = true;
            return Err(error);
        }
        Ok(())
    }

    pub(crate) fn next_until(
        &mut self,
        end_ms: i64,
        row: &mut Row,
    ) -> Result<Option<Point<'_>>, ExecutionError> {
        self.check_stream()?;
        if end_ms < self.bounds.start_ms
            || end_ms > self.bounds.end_ms
            || self.scanned_to.is_some_and(|last| end_ms < last)
        {
            return Err(StorageError::Invalid("forward time outside stream bounds").into());
        }
        let opening_end = end_ms == self.bounds.end_ms;
        if self.eof || (self.scanned_to == Some(end_ms) && !opening_end) {
            return Ok(None);
        }
        let start = self
            .scanned_to
            .map_or(self.bounds.start_ms, |last| last.saturating_add(1));
        let bounds = TimeBounds {
            start_ms: start,
            end_ms,
        };
        let source = self.source.as_mut().expect("checked stream");
        let result = source.value.next_point(bounds, row);
        let result = match result {
            Ok(result) => result,
            Err(error) => {
                self.failed = true;
                return Err(error);
            }
        };
        match result {
            Some(point) => {
                let time_ms = point.sample.time_ms;
                let validation = validate_stream_sample(
                    point.sample,
                    TimeBounds {
                        start_ms: start.min(end_ms),
                        end_ms: self.bounds.end_ms,
                    },
                    start.min(end_ms),
                    &mut self.previous,
                    row,
                );
                if let Err(error) = validation {
                    drop(point);
                    self.failed = true;
                    return Err(error);
                }
                self.scanned_to = Some(time_ms);
                self.eof = false;
                Ok(Some(point))
            }
            None => {
                self.scanned_to = Some(end_ms);
                self.eof = opening_end;
                Ok(None)
            }
        }
    }

    fn seek_to(&mut self, target: i64, row: &mut Row) -> Result<(), ExecutionError> {
        self.check_stream()?;
        if target < self.bounds.start_ms || self.scanned_to.is_some_and(|last| target <= last) {
            return Err(StorageError::Invalid("invalid scheduled seek").into());
        }
        self.scanned_to = target.checked_sub(1);
        if let Some(through) = target
            .checked_sub(1)
            .filter(|time| *time >= self.bounds.start_ms)
        {
            self.release_row(through, row)?;
        }
        self.seek_storage(target, row)
    }

    fn seek_storage(&mut self, target: i64, row: &mut Row) -> Result<(), ExecutionError> {
        let source = self.source.as_mut().expect("checked stream");
        let result = source.value.seek_consuming_row(target, row);
        if let Err(error) = result {
            self.failed = true;
            return Err(error);
        }
        self.eof = self
            .source
            .as_ref()
            .expect("checked stream")
            .value
            .exhausted();
        Ok(())
    }

    pub(crate) fn endpoint(&self) -> Endpoint {
        let source = self.source.as_ref().expect("checked stream");
        Endpoint {
            next_sample_ms: source.value.next_sample_ms(),
            exhausted: self.eof,
        }
    }

    fn check_stream(&mut self) -> Result<(), ExecutionError> {
        if self.failed {
            self.sync_resources();
            self.source.take();
            return Err(StorageError::Invalid("stream closed after failure").into());
        }
        if self.source.is_none() {
            return Err(StorageError::Invalid("stream closed after failure").into());
        }
        Ok(())
    }

    #[cfg(test)]
    fn check(
        &mut self,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        if self.failed {
            self.sync_resources();
            self.source.take();
            return Err(StorageError::Invalid("stream closed after failure").into());
        }
        if self.source.is_none() {
            return Err(StorageError::Invalid("stream closed after failure").into());
        }
        let source = self.source.as_mut().expect("checked stream");
        source.lease.update(source.value.resources());
        self.finish(Ok(()), control, account)
    }

    #[cfg(test)]
    fn finish(
        &mut self,
        result: Result<(), ExecutionError>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        let result = result.and_then(|()| control.check().map_err(ExecutionError::from));
        if result.is_err() {
            // A visitor may already have consumed part of a page. Retrying would duplicate it.
            self.source.take();
        }
        result.map_err(|error| match error {
            ExecutionError::Evaluation(crate::evaluator::EvaluationError::Storage(error)) => {
                error.accounted(account).into()
            }
            other => other,
        })
    }
}

impl<S: SeriesSource> Drop for SeriesReader<S> {
    fn drop(&mut self) {
        self.sync_resources();
    }
}

impl<S: SeriesSource> Vector for SeriesReader<S> {
    fn bounds(&self) -> TimeBounds {
        self.bounds
    }

    fn next(&mut self, row: &mut Row) -> Result<Option<Point<'_>>, ExecutionError> {
        self.next_until(self.bounds.end_ms, row)
    }

    fn release(&mut self, from_ms: i64, row: &mut Row) -> Result<(), ExecutionError> {
        self.check_stream()?;
        if from_ms <= self.bounds.start_ms {
            return Ok(());
        }
        let through = from_ms.saturating_sub(1);
        if self.scanned_to.is_none_or(|last| last < through) {
            return self.seek_to(from_ms, row);
        }
        self.release_row(through, row)
    }

    fn window(
        &mut self,
        first_ms: i64,
        row: &mut Row,
        visit: &mut impl FnMut(Point<'_>) -> Result<ControlFlow<()>, ExecutionError>,
    ) -> Result<(), ExecutionError> {
        self.window_row(first_ms, row, visit)
    }
}

#[cfg(test)]
mod tests;
