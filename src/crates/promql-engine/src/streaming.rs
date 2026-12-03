// SPDX-License-Identifier: GPL-3.0-or-later
//! Qualification interface for one independent consumer of a stored or computed series.
use crate::{
    accounting::{MemoryKind, QueryAccounting},
    execution::ExecutionError,
    storage::{
        Control, ControlStride, PageSamples, ProviderResources, ResourceOwner, SamplePage,
        StorageError, TimeBounds, page_bytes, validate_walk_sample,
    },
    value::SampleRef,
};
use std::ops::ControlFlow;

mod cursor;
pub use cursor::open_cursor;
pub(crate) use cursor::read_matrix;
mod computed;
pub use computed::computed_floats;
pub(crate) mod selector;

/// DBengine owns the retained pages. The lower anchor is independent of each visit's start.
#[cfg(feature = "qualification")]
pub(crate) struct RetainedSource<'a> {
    reader: &'a mut dyn crate::storage::RetainedGauge,
    keep_from_ms: i64,
}

#[cfg(feature = "qualification")]
impl<'a> RetainedSource<'a> {
    pub(crate) fn new(reader: &'a mut dyn crate::storage::RetainedGauge, first_ms: i64) -> Self {
        Self {
            reader,
            keep_from_ms: first_ms,
        }
    }
}

#[cfg(feature = "qualification")]
impl SeriesSource for RetainedSource<'_> {
    fn resources(&self) -> ProviderResources {
        self.reader.resources()
    }
    fn max_page_samples(&self) -> usize {
        self.reader.max_page_samples()
    }
    fn visit(
        &mut self,
        read: Read,
        bounds: TimeBounds,
        control: &Control,
        mut receive: impl FnMut(Batch<'_>) -> ControlFlow<()>,
    ) -> Result<(), ExecutionError> {
        self.reader
            .visit_pages(read, self.keep_from_ms, bounds, control, &mut |page| {
                receive(Batch::Page(page))
            })?;
        Ok(())
    }
    fn release_through(&mut self, time_ms: i64, control: &Control) -> Result<(), ExecutionError> {
        self.reader.release_through(time_ms, control)?;
        self.keep_from_ms = time_ms.saturating_add(1);
        Ok(())
    }
}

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

#[derive(Clone, Copy, PartialEq)]
enum Stop {
    Exhaust,
    AfterPage,
    AtEndpoint,
    Consume,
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
pub trait SeriesSource {
    fn resources(&self) -> ProviderResources;
    /// True when the current position has reached the end of the opening bounds.
    fn exhausted(&self) -> bool {
        false
    }
    fn max_page_samples(&self) -> usize {
        1
    }
    fn visit(
        &mut self,
        read: Read,
        bounds: TimeBounds,
        control: &Control,
        emit: impl FnMut(Batch<'_>) -> ControlFlow<()>,
    ) -> Result<(), ExecutionError>;
    /// The consumer advances both anchors together and will never replay this interval.
    fn visit_consuming(
        &mut self,
        bounds: TimeBounds,
        control: &Control,
        emit: impl FnMut(Batch<'_>) -> ControlFlow<()>,
    ) -> Result<(), ExecutionError> {
        self.visit(Read::Forward, bounds, control, emit)
    }
    /// The consumer permanently releases positions through this timestamp, inclusively.
    fn release_through(&mut self, time_ms: i64, control: &Control) -> Result<(), ExecutionError>;
}

pub struct SeriesReader<'a, S> {
    source: Option<ResourceOwner<S>>,
    account: &'a QueryAccounting,
    bounds: TimeBounds,
    scanned_to: Option<i64>,
    released_through: Option<i64>,
}

impl<'a, S: SeriesSource> SeriesReader<'a, S> {
    pub fn new(
        source: S,
        bounds: TimeBounds,
        account: &'a QueryAccounting,
    ) -> Result<Self, StorageError> {
        let resources = source.resources();
        let source = ResourceOwner::new(source, resources, account);
        if bounds.start_ms > bounds.end_ms || source.value.max_page_samples() == 0 {
            return Err(StorageError::Invalid("invalid stream bounds or page size"));
        }
        Ok(Self {
            source: Some(source),
            account,
            bounds,
            scanned_to: None,
            released_through: None,
        })
    }

    /// None means that even the first timestamp has yet to be examined.
    pub fn scanned_to(&self) -> Option<i64> {
        self.scanned_to
    }

    /// None is the position beyond the largest representable timestamp.
    pub fn keep_from(&self) -> Option<i64> {
        self.released_through
            .map_or(Some(self.bounds.start_ms), |time| time.checked_add(1))
    }

    pub fn advance_to(
        &mut self,
        end_ms: i64,
        control: &Control,
        visit: impl FnMut(SampleRef<'_>, i64) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        self.advance(end_ms, Stop::Exhaust, control, visit)
            .map(|_| ())
    }

    /// Once the endpoint has been examined, a selector has no reason to poll its successor.
    pub(crate) fn advance_to_endpoint(
        &mut self,
        end_ms: i64,
        control: &Control,
        visit: impl FnMut(SampleRef<'_>, i64) -> Result<(), ExecutionError>,
    ) -> Result<Endpoint, ExecutionError> {
        self.advance(end_ms, Stop::AtEndpoint, control, visit)
    }

    pub(crate) fn consume_to_endpoint(
        &mut self,
        end_ms: i64,
        control: &Control,
        mut visit: impl FnMut(SampleRef<'_>, i64) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        self.check_forward(end_ms, control)?;
        while self.scanned_to != Some(end_ms) {
            let start_ms = self
                .scanned_to
                .map_or(self.bounds.start_ms, |last| last + 1);
            let (through, _) = self.visit(
                Read::Forward,
                TimeBounds { start_ms, end_ms },
                control,
                Stop::Consume,
                &mut visit,
            )?;
            self.scanned_to = Some(through);
            self.release_through(through, control)?;
        }
        self.release_through(end_ms, control)
    }

    fn check_forward(&mut self, end_ms: i64, control: &Control) -> Result<(), ExecutionError> {
        self.check(control)?;
        if end_ms < self.bounds.start_ms
            || end_ms > self.bounds.end_ms
            || self.scanned_to.is_some_and(|last| end_ms < last)
        {
            return Err(StorageError::Invalid("forward time outside stream bounds").into());
        }
        Ok(())
    }

    fn advance(
        &mut self,
        end_ms: i64,
        stop: Stop,
        control: &Control,
        visit: impl FnMut(SampleRef<'_>, i64) -> Result<(), ExecutionError>,
    ) -> Result<Endpoint, ExecutionError> {
        self.check_forward(end_ms, control)?;
        if self.scanned_to != Some(end_ms) {
            // A previous endpoint is strictly less than end_ms, even at i64::MAX.
            let start_ms = self
                .scanned_to
                .map_or(self.bounds.start_ms, |last| last + 1);
            let (_, endpoint) = self.visit(
                Read::Forward,
                TimeBounds { start_ms, end_ms },
                control,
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

    /// Yield after one full stored page so other consumers can advance on the same clock.
    /// A final read through the opening end also observes terminal provider errors.
    pub(crate) fn advance_page(
        &mut self,
        control: &Control,
        visit: impl FnMut(SampleRef<'_>, i64) -> Result<(), ExecutionError>,
    ) -> Result<i64, ExecutionError> {
        self.check(control)?;
        if self.scanned_to == Some(self.bounds.end_ms) {
            return Ok(self.bounds.end_ms);
        }
        let start_ms = self.scanned_to.map_or(self.bounds.start_ms, |t| t + 1);
        let (through, _) = self.visit(
            Read::Forward,
            TimeBounds {
                start_ms,
                end_ms: self.bounds.end_ms,
            },
            control,
            Stop::AfterPage,
            visit,
        )?;
        self.scanned_to = Some(through);
        Ok(through)
    }

    pub fn replay(
        &mut self,
        bounds: TimeBounds,
        control: &Control,
        visit: impl FnMut(SampleRef<'_>, i64) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        self.check(control)?;
        if bounds.start_ms > bounds.end_ms
            || self.keep_from().is_none_or(|first| bounds.start_ms < first)
            || self.scanned_to.is_none_or(|last| bounds.end_ms > last)
        {
            return Err(StorageError::Invalid("replay outside retained stream interval").into());
        }
        self.visit(Read::Replay, bounds, control, Stop::Exhaust, visit)
            .map(|_| ())
    }

    pub fn release_through(
        &mut self,
        time_ms: i64,
        control: &Control,
    ) -> Result<(), ExecutionError> {
        self.check(control)?;
        if time_ms < self.bounds.start_ms
            || self.scanned_to.is_none_or(|last| time_ms > last)
            || self.released_through.is_some_and(|old| time_ms < old)
        {
            return Err(StorageError::Invalid("release outside examined stream interval").into());
        }
        if self.released_through != Some(time_ms) {
            let source = self.source.as_mut().expect("checked stream");
            let result = source.value.release_through(time_ms, control);
            source.lease.update(source.value.resources());
            self.finish(result, control)?;
            self.released_through = Some(time_ms);
        }
        Ok(())
    }

    fn visit(
        &mut self,
        read: Read,
        bounds: TimeBounds,
        control: &Control,
        stop: Stop,
        mut visit: impl FnMut(SampleRef<'_>, i64) -> Result<(), ExecutionError>,
    ) -> Result<(i64, Endpoint), ExecutionError> {
        let source = self.source.as_mut().expect("checked stream");
        let maximum = source.value.max_page_samples();
        let account = self.account;
        let physical = TimeBounds {
            start_ms: bounds.start_ms,
            end_ms: self.bounds.end_ms,
        };
        let mut previous = None;
        let mut next_sample_ms = None;
        let mut stride = ControlStride::new(control);
        let mut deliver = |sample: SampleRef<'_>, interval_ms, allowed| {
            validate_walk_sample::<ExecutionError>(
                sample,
                allowed,
                bounds.start_ms,
                None,
                &mut previous,
                &mut stride,
                account,
            )?;
            if sample.time_ms <= bounds.end_ms {
                visit(sample, interval_ms)?;
            } else if stop == Stop::AtEndpoint && next_sample_ms.is_none() {
                next_sample_ms = Some(sample.time_ms);
            }
            Ok(())
        };
        let mut receive = |batch: Batch<'_>| -> Result<(), ExecutionError> {
            let (samples, range) = match batch {
                Batch::Computed(sample) => return deliver(sample, 0, bounds),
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
                deliver(samples.sample(index), interval_ms, physical)?;
            }
            Ok(())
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
                consumer_error = receive(batch).err();
                yielded = match stop {
                    Stop::Exhaust => None,
                    Stop::AfterPage => last.filter(|t| *t < bounds.end_ms),
                    Stop::AtEndpoint => last.filter(|t| *t >= bounds.end_ms).map(|_| bounds.end_ms),
                    Stop::Consume => last.map(|t| t.min(bounds.end_ms)),
                };
            }
            if consumer_error.is_some() || yielded.is_some() {
                ControlFlow::Break(())
            } else {
                ControlFlow::Continue(())
            }
        };
        let result = if stop == Stop::Consume {
            source.value.visit_consuming(bounds, control, dispatch)
        } else {
            source.value.visit(read, bounds, control, dispatch)
        };
        let exhausted = stop == Stop::AtEndpoint && source.value.exhausted();
        source.lease.update(source.value.resources());
        self.finish(consumer_error.map_or(result, Err), control)?;
        Ok((
            yielded.unwrap_or(bounds.end_ms),
            Endpoint {
                next_sample_ms,
                exhausted,
            },
        ))
    }

    fn check(&mut self, control: &Control) -> Result<(), ExecutionError> {
        if self.source.is_none() {
            return Err(StorageError::Invalid("stream closed after failure").into());
        }
        self.finish(Ok(()), control)
    }

    fn finish(
        &mut self,
        result: Result<(), ExecutionError>,
        control: &Control,
    ) -> Result<(), ExecutionError> {
        let result = result.and_then(|()| control.check().map_err(ExecutionError::from));
        if result.is_err() {
            // A visitor may already have consumed part of a page. Retrying would duplicate it.
            self.source.take();
        }
        result.map_err(|error| match error {
            ExecutionError::Evaluation(crate::evaluator::EvaluationError::Storage(error)) => {
                error.accounted(self.account).into()
            }
            other => other,
        })
    }
}

#[cfg(test)]
mod tests;
