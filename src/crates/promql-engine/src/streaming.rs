// SPDX-License-Identifier: GPL-3.0-or-later
//! Point-by-point access to stored and computed series.
use crate::{
    accounting::{MemoryKind, QueryAccounting},
    execution::ExecutionError,
    storage::{
        Control, CursorNext, ProviderResources, ResourceOwner, ResourcePolicy, StorageError,
        TimeBounds, validate_stream_sample,
    },
    value::SampleRef,
};
use std::ops::ControlFlow;

mod cursor;
pub(crate) use cursor::{CursorSource, discard_matrix, open_cursor};
pub(crate) use cursor::{
    MatrixInterval, MatrixStream, open_matrix, open_matrix_observed, open_window_cursor,
    read_matrix, visit_extended_once,
};
mod memory;
pub(crate) use memory::{DirectFloatReader, DirectValueReader, TickLanes, direct_floats, direct_values};
#[cfg(test)]
pub(crate) use memory::{TYPED_SLOT_BYTES, computed_floats};
mod scheduled;
pub(crate) use scheduled::{visit_once_row, visit_retained_histogram_row, visit_selected_row};
pub(crate) mod selector;
mod vector;
pub(crate) use crate::point::checked_point;
pub use crate::point::{Point, Row};
pub(crate) use vector::Vector;

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum Read {
    Forward,
    Replay,
}

#[derive(Default)]
pub(crate) struct Endpoint {
    pub(crate) next_sample_ms: Option<i64>,
    pub(crate) exhausted: bool,
}

/// One resumable vector. Stored points and replay decoders remain owned by the source.
pub(crate) trait SeriesSource {
    /// Second typed lane of the most recently replayed computed timestamp.
    fn window_companion(&self) -> Option<Point<'_>> {
        None
    }
    #[doc(hidden)]
    type Owner: ResourcePolicy;
    fn resources(&self) -> ProviderResources;
    fn sync_resources(&mut self) {}
    fn exhausted(&self) -> bool {
        false
    }
    fn next_point(
        &mut self,
        bounds: TimeBounds,
        row: &mut Row,
    ) -> Result<CursorNext<'_>, ExecutionError>;
    /// Let forward scans consume a borrowed point before returning through the adapters.
    #[inline(always)]
    fn map_next_point<'a, T>(
        &'a mut self,
        bounds: TimeBounds,
        row: &mut Row,
        map: impl FnOnce(&CursorNext<'a>, &Row) -> T,
    ) -> Result<T, ExecutionError> {
        let next = self.next_point(bounds, row)?;
        Ok(map(&next, row))
    }
    /// The first retained computed successor, if one exists. Disk successors remain C-owned.
    fn next_sample_ms(&self) -> Option<i64> {
        None
    }
    /// A computed producer finishes its interval before a scheduled Stop becomes visible.
    fn scheduled_terminal(&mut self) -> Option<ExecutionError> {
        None
    }
    fn release(&mut self, from_ms: i64, row: &mut Row) -> Result<(), ExecutionError>;
    fn window(&mut self, first_ms: i64, row: &mut Row) -> Result<(), ExecutionError>;
    fn window_next(
        &mut self,
        until_ms: i64,
        row: &mut Row,
    ) -> Result<CursorNext<'_>, ExecutionError>;
}

const SCANNED_TO_VALID: u8 = 1;
const RELEASED_THROUGH_VALID: u8 = 1 << 1;
const PREVIOUS_VALID: u8 = 1 << 2;

pub(crate) struct SeriesReader<S: SeriesSource> {
    source: Option<ResourceOwner<S, <S as SeriesSource>::Owner>>,
    bounds: TimeBounds,
    scanned_to: i64,
    released_through: i64,
    previous: i64,
    clock_valid: u8,
    eof: bool,
    failed: bool,
}

impl<S: SeriesSource> SeriesReader<S> {
    pub fn new(
        source: S,
        bounds: TimeBounds,
        account: &QueryAccounting,
    ) -> Result<Self, StorageError> {
        Self::at_position(source, bounds, None, None, account)
    }

    pub(crate) fn at_position(
        source: S,
        bounds: TimeBounds,
        scanned_to: Option<i64>,
        released_through: Option<i64>,
        account: &QueryAccounting,
    ) -> Result<Self, StorageError> {
        let resources = source.resources();
        let source = ResourceOwner::<S, S::Owner>::with_policy(source, resources, account);
        if bounds.start_ms > bounds.end_ms {
            return Err(StorageError::Invalid("invalid stream bounds"));
        }
        let mut reader = Self {
            source: Some(source),
            bounds,
            scanned_to: 0,
            released_through: 0,
            previous: 0,
            clock_valid: 0,
            eof: false,
            failed: false,
        };
        reader.set_scanned_to(scanned_to);
        reader.set_released_through(released_through);
        Ok(reader)
    }

    /// None means that even the first timestamp has yet to be examined.
    pub fn scanned_to(&self) -> Option<i64> {
        (self.clock_valid & SCANNED_TO_VALID != 0).then_some(self.scanned_to)
    }

    fn update_clock(value: Option<i64>, output: &mut i64, valid: &mut u8, mask: u8) {
        *output = value.unwrap_or(0);
        *valid = (*valid & !mask) | (u8::from(value.is_some()) * mask);
    }

    pub(crate) fn set_scanned_to(&mut self, value: Option<i64>) {
        Self::update_clock(
            value,
            &mut self.scanned_to,
            &mut self.clock_valid,
            SCANNED_TO_VALID,
        );
    }

    fn released_through(&self) -> Option<i64> {
        (self.clock_valid & RELEASED_THROUGH_VALID != 0).then_some(self.released_through)
    }

    fn set_released_through(&mut self, value: Option<i64>) {
        Self::update_clock(
            value,
            &mut self.released_through,
            &mut self.clock_valid,
            RELEASED_THROUGH_VALID,
        );
    }

    #[cfg(feature = "netdata-provider")]
    pub(crate) fn acknowledge_release(&mut self, through: i64) {
        // A later live point or a completed scan may already have advanced these clocks.
        // Even a failed read can have released a prefix before reaching the failure.
        if self.previous().is_none_or(|t| t < through) {
            self.set_previous(Some(through));
        }
        if self.scanned_to().is_none_or(|t| t < through) {
            self.set_scanned_to(Some(through));
        }
        if self.released_through().is_none_or(|t| t < through) {
            self.set_released_through(Some(through));
        }
    }

    fn previous(&self) -> Option<i64> {
        (self.clock_valid & PREVIOUS_VALID != 0).then_some(self.previous)
    }

    fn set_previous(&mut self, value: Option<i64>) {
        Self::update_clock(
            value,
            &mut self.previous,
            &mut self.clock_valid,
            PREVIOUS_VALID,
        );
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
        let result = if let Some(through) = self.scanned_to()
            && self.released_through() != Some(through)
        {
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
        self.released_through()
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
        self.advance(end_ms, true, control, account, visit)
            .map(|_| ())
    }

    #[cfg(test)]
    pub(crate) fn advance_to_endpoint(
        &mut self,
        end_ms: i64,
        control: &Control,
        account: &QueryAccounting,
        visit: impl FnMut(SampleRef<'_>, i64) -> Result<(), ExecutionError>,
    ) -> Result<Endpoint, ExecutionError> {
        self.advance(end_ms, false, control, account, visit)
    }

    #[cfg(test)]
    fn advance(
        &mut self,
        end_ms: i64,
        exhaust: bool,
        control: &Control,
        account: &QueryAccounting,
        mut visit: impl FnMut(SampleRef<'_>, i64) -> Result<(), ExecutionError>,
    ) -> Result<Endpoint, ExecutionError> {
        self.check_forward(end_ms, control, account)?;
        let mut row = Row::new(control, account);
        let result = (|| {
            while self.scanned_to() != Some(end_ms) {
                let Some(point) = self.next_until(end_ms, &mut row)? else {
                    break;
                };
                let interval_ms = i64::from(point.rollup_interval_s) * 1000;
                visit(point.sample, interval_ms)?;
            }
            // An exhaustive read at the opening endpoint still proves terminal exhaustion.
            if exhaust && end_ms == self.bounds.end_ms && !self.eof {
                let _ = self.next_until(end_ms, &mut row)?;
            }
            Ok(())
        })();
        self.finish(result, control, account)?;
        Ok(self.endpoint())
    }

    #[cfg(test)]
    pub(crate) fn advance_window(
        &mut self,
        end_ms: i64,
        control: &Control,
        account: &QueryAccounting,
        visit: impl FnMut(SampleRef<'_>, i64) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        let through = end_ms.max(self.bounds.start_ms).min(self.bounds.end_ms);
        if end_ms > self.bounds.end_ms {
            self.advance_to(through, control, account, visit)
        } else {
            self.advance_to_endpoint(through, control, account, visit)
                .map(|_| ())
        }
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
            || self.scanned_to().is_some_and(|last| end_ms < last)
        {
            return Err(StorageError::Invalid("forward time outside stream bounds").into());
        }
        Ok(())
    }

    #[cfg(test)]
    pub fn replay(
        &mut self,
        bounds: TimeBounds,
        control: &Control,
        account: &QueryAccounting,
        mut visit: impl FnMut(SampleRef<'_>, i64) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        self.check(control, account)?;
        if bounds.start_ms > bounds.end_ms
            || self.keep_from().is_none_or(|first| bounds.start_ms < first)
            || self.scanned_to().is_none_or(|last| bounds.end_ms > last)
        {
            return Err(StorageError::Invalid("replay outside retained stream interval").into());
        }
        let mut row = Row::new(control, account);
        let end_ms = bounds.end_ms;
        let result = self.window_row(bounds.start_ms, bounds.end_ms, &mut row, &mut |point| {
            if point.sample.time_ms > end_ms {
                return Ok(ControlFlow::Break(()));
            }
            visit(point.sample, i64::from(point.rollup_interval_s) * 1000)?;
            Ok(ControlFlow::Continue(()))
        });
        self.finish(result, control, account)
    }

    #[cfg(test)]
    pub fn release_through(
        &mut self,
        time_ms: i64,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        self.check(control, account)?;
        // Caller validation failures do not close an otherwise usable stream.
        if time_ms < self.bounds.start_ms
            || self.released_through().is_some_and(|old| time_ms <= old)
        {
            return Ok(());
        }
        if self.scanned_to().is_none_or(|last| time_ms > last) {
            return Err(StorageError::Invalid("release outside examined stream interval").into());
        }
        let mut row = Row::new(control, account);
        let result = self.release_inclusive_row(time_ms, &mut row);
        self.finish(result, control, account)
    }

    // Share these checks across the specialized window visitors.
    #[cfg_attr(feature = "netdata-provider", inline(never))]
    pub(crate) fn release_inclusive_row(
        &mut self,
        time_ms: i64,
        row: &mut Row,
    ) -> Result<(), ExecutionError> {
        if time_ms < self.bounds.start_ms
            || self.released_through().is_some_and(|old| time_ms <= old)
        {
            return Ok(());
        }
        if self.scanned_to().is_none_or(|last| time_ms > last) {
            return Err(StorageError::Invalid("release outside examined stream interval").into());
        }
        // A skipped stale marker can leave an older acknowledgement in this scan.
        #[cfg(feature = "netdata-provider")]
        if time_ms > 0 && row.callback.released_through.get() == time_ms {
            self.set_released_through(Some(time_ms));
            return Ok(());
        }
        self.release_at_source(time_ms, row)
    }

    // Keep callback errors and terminal cleanup out of the acknowledged point's frame.
    #[cfg_attr(feature = "netdata-provider", inline(never))]
    fn release_at_source(&mut self, time_ms: i64, row: &mut Row) -> Result<(), ExecutionError> {
        let from_ms = time_ms.saturating_add(1);
        let source = self.source.as_mut().expect("checked stream");
        if let Err(error) = source.value.release(from_ms, row) {
            self.failed = true;
            return Err(error);
        }
        self.set_released_through(Some(time_ms));
        if time_ms == i64::MAX {
            // Nothing can be replayed beyond the largest timestamp, so the retained input closes now.
            self.eof = true;
            self.source.take();
        }
        Ok(())
    }

    fn release_from_row(&mut self, from_ms: i64, row: &mut Row) -> Result<(), ExecutionError> {
        if from_ms <= self.bounds.start_ms {
            return Ok(());
        }
        self.release_inclusive_row(from_ms.saturating_sub(1), row)
    }

    pub(crate) fn window_row(
        &mut self,
        first_ms: i64,
        matrix_end_ms: i64,
        row: &mut Row,
        visit: &mut impl FnMut(Point<'_>) -> Result<ControlFlow<()>, ExecutionError>,
    ) -> Result<(), ExecutionError> {
        self.check_stream()?;
        if self.keep_from().is_none_or(|first| first_ms < first) {
            return Err(StorageError::Invalid("replay outside retained stream interval").into());
        }
        let Some(to) = self.scanned_to() else {
            return Ok(());
        };
        let to = to.min(matrix_end_ms);
        if first_ms > to {
            return Ok(());
        }
        let bounds = TimeBounds {
            start_ms: first_ms,
            end_ms: to,
        };
        let source = self.source.as_mut().expect("checked stream");
        source.value.window(first_ms, row)?;
        let mut previous = None;
        loop {
            let next = source.value.window_next(to, row);
            match next {
                Ok(CursorNext::Point(point)) => {
                    if point.sample.time_ms > to {
                        self.failed = true;
                        return Err(StorageError::Invalid("replay returned a non-member").into());
                    }
                    if let Err(error) =
                        validate_stream_sample(point.sample.time_ms, bounds, previous, row)
                    {
                        self.failed = true;
                        return Err(error);
                    }
                    previous = Some(point.sample.time_ms);
                    let at_end = point.sample.time_ms == to;
                    let take_companion = point.sample.time_ms < matrix_end_ms;
                    if visit(point)?.is_break() {
                        break;
                    }
                    // matrixIterSlice takes only the first lane at the exact upper endpoint.
                    if take_companion
                        && let Some(companion) = source.value.window_companion()
                        && visit(companion)?.is_break()
                    {
                        break;
                    }
                    if at_end {
                        break;
                    }
                }
                Ok(CursorNext::BeforeNext) => {
                    self.failed = true;
                    return Err(StorageError::Invalid("replay returned interior-empty").into());
                }
                Ok(CursorNext::End) => break,
                Err(error) => {
                    source.value.sync_resources();
                    source.lease.update(source.value.resources());
                    self.failed = true;
                    return Err(error);
                }
            }
        }
        Ok(())
    }

    pub(crate) fn next_until(
        &mut self,
        end_ms: i64,
        row: &mut Row,
    ) -> Result<Option<Point<'_>>, ExecutionError> {
        self.check_endpoint(end_ms)?;
        if self.scanned_to() == Some(end_ms) && end_ms != self.bounds.end_ms {
            return Ok(None);
        }
        let Some(bounds) = self.forward_bounds(end_ms)? else {
            return Ok(None);
        };
        self.read_next(bounds, self.previous(), row, |point, _| {
            Ok(Point {
                sample: point.sample,
                rollup_interval_s: point.rollup_interval_s,
            })
        })
    }

    pub(crate) fn visit_until(
        &mut self,
        end_ms: i64,
        row: &mut Row,
        mut visit: impl FnMut(&SampleRef<'_>, &Row) -> Result<Option<i64>, ExecutionError>,
    ) -> Result<(), ExecutionError> {
        if self.scanned_to() == Some(end_ms) {
            return Ok(());
        }
        // The endpoint is fixed for the scan. Drop the point borrow before every release.
        self.check_endpoint(end_ms)?;
        let Some(mut bounds) = self.forward_bounds(end_ms)? else {
            return Ok(());
        };
        let mut previous = self.previous();
        while let Some((time_ms, release)) = self.read_next(bounds, previous, row, |point, row| {
            Ok((point.sample.time_ms, visit(&point.sample, row)?))
        })? {
            if let Some(time) = release {
                self.release_inclusive_row(time, row)?;
            }
            if time_ms >= end_ms {
                if time_ms > end_ms {
                    return Err(StorageError::Invalid("forward time outside stream bounds").into());
                }
                break;
            }
            // Inside a visit the next lower bound proves strict order. Only
            // the first read can have a separate prior timestamp or EOF.
            bounds.start_ms = time_ms + 1;
            previous = None;
        }
        Ok(())
    }

    fn check_endpoint(&mut self, end_ms: i64) -> Result<(), ExecutionError> {
        self.check_stream()?;
        if end_ms < self.bounds.start_ms || end_ms > self.bounds.end_ms {
            return Err(StorageError::Invalid("forward time outside stream bounds").into());
        }
        Ok(())
    }

    #[inline(always)]
    fn forward_bounds(&mut self, end_ms: i64) -> Result<Option<TimeBounds>, ExecutionError> {
        if self.scanned_to().is_some_and(|last| end_ms < last) {
            return Err(StorageError::Invalid("forward time outside stream bounds").into());
        }
        if self.eof {
            self.set_scanned_to(Some(end_ms));
            return Ok(None);
        }
        let start = self
            .scanned_to()
            .map_or(self.bounds.start_ms, |last| last.saturating_add(1));
        Ok(Some(TimeBounds { start_ms: start, end_ms }))
    }

    #[inline(always)]
    fn read_next<'a, T>(
        &'a mut self,
        bounds: TimeBounds,
        previous: Option<i64>,
        row: &mut Row,
        mut consume: impl FnMut(&Point<'a>, &Row) -> Result<T, ExecutionError>,
    ) -> Result<Option<T>, ExecutionError> {
        let end_ms = bounds.end_ms;
        let source = self.source.as_mut().expect("checked stream");
        row.provider_call();
        let mut accept = |next: &CursorNext<'a>, row: &Row| match next {
            CursorNext::Point(point) => {
                let time_ms = point.sample.time_ms;
                let validation = validate_stream_sample(
                    time_ms,
                    TimeBounds {
                        start_ms: bounds.start_ms.min(end_ms),
                        end_ms: self.bounds.end_ms,
                    },
                    previous,
                    row,
                );
                if let Err(error) = validation {
                    self.failed = true;
                    return Err(error);
                }
                // A validated point advances both clocks while it still borrows the cursor.
                self.previous = time_ms;
                self.scanned_to = time_ms;
                self.clock_valid |= PREVIOUS_VALID | SCANNED_TO_VALID;
                consume(point, row).map(Some)
            }
            CursorNext::BeforeNext => {
                Self::update_clock(
                    Some(end_ms),
                    &mut self.scanned_to,
                    &mut self.clock_valid,
                    SCANNED_TO_VALID,
                );
                Ok(None)
            }
            CursorNext::End => {
                Self::update_clock(
                    Some(end_ms),
                    &mut self.scanned_to,
                    &mut self.clock_valid,
                    SCANNED_TO_VALID,
                );
                self.eof = true;
                Ok(None)
            }
        };
        match source.value.map_next_point(bounds, row, &mut accept) {
            Ok(result) => result,
            Err(error) => {
                self.failed = true;
                Err(error)
            }
        }
    }

    fn seek_to(&mut self, target: i64, row: &mut Row) -> Result<(), ExecutionError> {
        self.check_stream()?;
        if target < self.bounds.start_ms
            || target > self.bounds.end_ms
            || self.scanned_to().is_some_and(|last| target <= last)
        {
            return Err(StorageError::Invalid("invalid scheduled seek").into());
        }
        self.set_scanned_to(target.checked_sub(1));
        self.release_from_row(target, row)?;
        self.eof = self
            .source
            .as_ref()
            .expect("checked stream")
            .value
            .exhausted();
        Ok(())
    }

    fn seek_storage(&mut self, target: i64, row: &mut Row) -> Result<(), ExecutionError> {
        if target <= self.bounds.end_ms {
            return self.seek_to(target, row);
        }
        self.check_stream()?;
        if !self.eof {
            let source = self.source.as_mut().expect("checked stream");
            row.provider_call();
            match source.value.next_point(
                TimeBounds {
                    start_ms: self.bounds.end_ms.saturating_add(1),
                    end_ms: self.bounds.end_ms,
                },
                row,
            ) {
                Ok(CursorNext::End) => self.eof = true,
                Ok(CursorNext::BeforeNext) => {
                    self.failed = true;
                    return Err(StorageError::Invalid("missing terminal cursor proof").into());
                }
                Ok(CursorNext::Point(_)) => {
                    self.failed = true;
                    return Err(StorageError::Invalid("cursor point beyond opening bounds").into());
                }
                Err(error) => {
                    self.failed = true;
                    return Err(error);
                }
            }
        }
        self.set_scanned_to(Some(self.bounds.end_ms));
        Ok(())
    }

    pub(crate) fn endpoint(&self) -> Endpoint {
        Endpoint {
            next_sample_ms: self
                .source
                .as_ref()
                .and_then(|source| source.value.next_sample_ms()),
            exhausted: self.eof,
        }
    }

    fn check_stream(&mut self) -> Result<(), ExecutionError> {
        if self.failed {
            self.sync_resources();
            self.source.take();
            return Err(StorageError::Invalid("stream closed after failure").into());
        }
        if self.source.is_none() && !self.eof {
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
        self.check_stream()?;
        if let Some(source) = self.source.as_mut() {
            source.lease.update(source.value.resources());
        }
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
            self.source.take();
            // A closed stream retains no examined position.
            self.set_scanned_to(None);
            self.set_previous(None);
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
        if self.scanned_to().is_none_or(|last| last < through) {
            return self.seek_to(from_ms, row);
        }
        self.release_from_row(from_ms, row)
    }

    fn window(
        &mut self,
        first_ms: i64,
        row: &mut Row,
        visit: &mut impl FnMut(Point<'_>) -> Result<ControlFlow<()>, ExecutionError>,
    ) -> Result<(), ExecutionError> {
        self.window_row(first_ms, self.scanned_to().unwrap_or(first_ms), row, visit)
    }
}

#[cfg(test)]
mod tests;
