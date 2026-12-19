// SPDX-License-Identifier: GPL-3.0-or-later
//! Fixed-capacity completed float outputs with rotational lower-bound release.
use super::*;
#[cfg(test)]
use crate::range_float::Point;
use crate::streaming::Point as VectorPoint;
use crate::{
    accounting::{AccountedVec, AllocationContext},
    statistics::{OwnedSamples, ValueParts},
    value::SampleValueRef,
};

#[cfg(test)]
pub type EmitFloat<'a> = dyn FnMut(i64, i64, f64) -> Result<(), ExecutionError> + 'a;

#[cfg(test)]
pub(crate) trait ProduceFloat {
    fn produce(
        &mut self,
        bounds: TimeBounds,
        control: &Control,
        emit: &mut EmitFloat<'_>,
    ) -> Result<(), ExecutionError>;
}

#[cfg(test)]
impl<F> ProduceFloat for F
where
    F: FnMut(TimeBounds, &Control, &mut EmitFloat<'_>) -> Result<(), ExecutionError>,
{
    fn produce(
        &mut self,
        bounds: TimeBounds,
        control: &Control,
        emit: &mut EmitFloat<'_>,
    ) -> Result<(), ExecutionError> {
        self(bounds, control, emit)
    }
}

#[cfg(test)]
impl ProduceFloat for () {
    fn produce(
        &mut self,
        _bounds: TimeBounds,
        _control: &Control,
        _emit: &mut EmitFloat<'_>,
    ) -> Result<(), ExecutionError> {
        Ok(())
    }
}

#[cfg(test)]
pub(crate) struct MemoryVector<P> {
    produce: P,
    values: AccountedVec<Point>,
    head: usize,
    len: usize,
    samples: OwnedSamples,
    position: usize,
    replay: usize,
    terminal: Option<ExecutionError>,
    terminal_at: usize,
}

#[cfg(test)]
pub(crate) type DirectFloatReader = SeriesReader<MemoryVector<()>>;

/// The ring is allocated once from the consumer's prepared window capacity.
#[cfg(test)]
fn memory_vector<P: ProduceFloat>(
    bounds: TimeBounds,
    capacity: usize,
    account: &QueryAccounting,
    produce: P,
) -> Result<SeriesReader<MemoryVector<P>>, StorageError> {
    if capacity == 0 {
        return Err(StorageError::Invalid("zero computed vector ring capacity"));
    }
    let allocation = AllocationContext::new(account, MemoryKind::Workspace);
    let mut values = AccountedVec::with_capacity_in(capacity, Some(&allocation));
    values.resize(capacity, Point::default());
    SeriesReader::new(
        MemoryVector {
            produce,
            values,
            head: 0,
            len: 0,
            samples: OwnedSamples::new(account, 0),
            position: 0,
            replay: 0,
            terminal: None,
            terminal_at: 0,
        },
        bounds,
        account,
    )
}

/// The producer receives the next interval and publishes (time, start time, value).
#[cfg(test)]
pub(crate) fn computed_floats<'a, P>(
    bounds: TimeBounds,
    capacity: usize,
    account: &'a QueryAccounting,
    produce: P,
) -> Result<SeriesReader<impl SeriesSource + 'a>, StorageError>
where
    P: FnMut(TimeBounds, &Control, &mut EmitFloat<'_>) -> Result<(), ExecutionError> + 'a,
{
    memory_vector(bounds, capacity, account, produce)
}

/// A concrete reader type permits first-appearance rings to live in consumer-owned rows.
#[cfg(test)]
pub(crate) fn direct_floats(
    bounds: TimeBounds,
    capacity: usize,
    account: &QueryAccounting,
) -> Result<DirectFloatReader, StorageError> {
    memory_vector(bounds, capacity, account, ())
}

#[cfg(test)]
fn sample(point: Point) -> SampleRef<'static> {
    SampleRef {
        time_ms: point.time,
        start_time_ms: point.start,
        value: SampleValueRef::Float(point.value),
    }
}

#[cfg(test)]
impl<P: ProduceFloat> MemoryVector<P> {
    fn point(&self, index: usize) -> Point {
        self.values[(self.head + index) % self.values.len()]
    }

    fn push_parts(
        values: &mut AccountedVec<Point>,
        head: usize,
        len: &mut usize,
        samples: &mut OwnedSamples,
        point: Point,
    ) -> Result<(), ExecutionError> {
        if *len == values.len() {
            return Err(ExecutionError::Internal);
        }
        let slot = (head + *len) % values.len();
        values[slot] = point;
        *len += 1;
        samples.resize(*len as u64);
        Ok(())
    }
}

#[cfg(test)]
impl SeriesReader<MemoryVector<()>> {
    /// Feed one current computed tick without invoking a producer closure or growing the ring.
    pub(crate) fn produce(
        &mut self,
        time_ms: i64,
        value: Option<f64>,
        row: &mut Row,
    ) -> Result<(), ExecutionError> {
        if self.failed {
            return Err(ExecutionError::Internal);
        }
        let result = (|| {
            if self.scanned_to().is_some_and(|last| last >= time_ms) {
                return Err(StorageError::Invalid("computed vector moved backwards").into());
            }
            if let Some(value) = value {
                let source = self.source.as_mut().expect("open computed vector");
                MemoryVector::<()>::push_parts(
                    &mut source.value.values,
                    source.value.head,
                    &mut source.value.len,
                    &mut source.value.samples,
                    Point {
                        time: time_ms,
                        start: 0,
                        value,
                    },
                )?;
            }
            let point = self.next_until(time_ms, row)?;
            match (value, point) {
                (Some(_), Some(point)) if point.sample.time_ms == time_ms => {}
                (None, None) => {}
                _ => return Err(ExecutionError::Internal),
            }
            Ok(())
        })();
        if result.is_err() {
            self.failed = true;
        }
        result
    }
}

#[cfg(test)]
impl<P: ProduceFloat> SeriesSource for MemoryVector<P> {
    type Owner = crate::storage::SelfAccounting;

    fn resources(&self) -> ProviderResources {
        ProviderResources::default()
    }

    fn next_point(
        &mut self,
        bounds: TimeBounds,
        row: &mut Row,
    ) -> Result<CursorNext<'_>, ExecutionError> {
        if self.position == self.len {
            if self.position == self.terminal_at
                && let Some(error) = self.terminal.take()
            {
                return Err(error);
            }
            // An empty interval does not end a computed vector; its next tick may produce.
            if bounds.start_ms > bounds.end_ms {
                return Ok(CursorNext::BeforeNext);
            }
            let result = self
                .produce
                .produce(bounds, row.control, &mut |time, start, value| {
                    Self::push_parts(
                        &mut self.values,
                        self.head,
                        &mut self.len,
                        &mut self.samples,
                        Point { time, start, value },
                    )
                });
            self.terminal_at = self.len;
            if let Err(error) = result {
                self.terminal = Some(error);
            }
            if self.position == self.len {
                if self.position == self.terminal_at
                    && let Some(error) = self.terminal.take()
                {
                    return Err(error);
                }
                return Ok(CursorNext::BeforeNext);
            }
        }
        let point = self.point(self.position);
        if point.time > bounds.end_ms {
            return Ok(CursorNext::BeforeNext);
        }
        self.position += 1;
        Ok(CursorNext::Point(VectorPoint {
            sample: sample(point),
            rollup_interval_s: 0,
        }))
    }

    fn next_sample_ms(&self) -> Option<i64> {
        (self.position < self.len).then(|| self.point(self.position).time)
    }

    fn scheduled_terminal(&mut self) -> Option<ExecutionError> {
        self.position = self.terminal_at;
        self.terminal.take()
    }

    fn release(&mut self, from_ms: i64, _: &mut Row) -> Result<(), ExecutionError> {
        let mut expired = 0;
        while expired < self.len && self.point(expired).time < from_ms {
            expired += 1;
        }
        self.head = (self.head + expired) % self.values.len();
        self.len -= expired;
        self.position = self.position.saturating_sub(expired);
        self.replay = self.replay.saturating_sub(expired);
        self.terminal_at = self.terminal_at.saturating_sub(expired);
        self.samples.resize(self.len as u64);
        Ok(())
    }

    fn window(&mut self, first_ms: i64, _: &mut Row) -> Result<(), ExecutionError> {
        self.replay = 0;
        while self.replay < self.len && self.point(self.replay).time < first_ms {
            self.replay += 1;
        }
        Ok(())
    }

    fn window_next(
        &mut self,
        until_ms: i64,
        _: &mut Row,
    ) -> Result<CursorNext<'_>, ExecutionError> {
        if self.replay == self.len {
            return Ok(CursorNext::End);
        }
        let point = self.point(self.replay);
        if point.time > until_ms {
            return Ok(CursorNext::End);
        }
        self.replay += 1;
        Ok(CursorNext::Point(VectorPoint {
            sample: sample(point),
            rollup_interval_s: 0,
        }))
    }
}

// A matrix can contain a float and a histogram with the same labels and time.
pub(crate) enum TickLanes {
    Float {
        value: f64,
        _samples: Option<OwnedSamples>,
    },
    Histogram(crate::result::OwnedHistogram),
    Both {
        float: f64,
        float_start: i64,
        histogram: crate::result::OwnedHistogram,
    },
}

impl TickLanes {
    pub(crate) fn single(parts: ValueParts) -> Self {
        match parts.value {
            crate::result::OwnedValue::Float(value) => Self::Float {
                value,
                _samples: parts.float_samples,
            },
            crate::result::OwnedValue::Histogram(value) => Self::Histogram(value),
        }
    }

    pub(crate) fn kinds(&self) -> u8 {
        match self {
            Self::Float { .. } => 1,
            Self::Histogram(_) => 2,
            Self::Both { .. } => 3,
        }
    }

    pub(crate) fn pair(
        first: (i64, Self),
        second: (i64, Self),
    ) -> Result<(i64, Self), ExecutionError> {
        match (first, second) {
            (
                (float_start, Self::Float { value: float, .. }),
                (start, Self::Histogram(histogram)),
            )
            | (
                (start, Self::Histogram(histogram)),
                (float_start, Self::Float { value: float, .. }),
            ) => Ok((
                start,
                Self::Both {
                    float,
                    float_start,
                    histogram,
                },
            )),
            _ => Err(crate::evaluator::EvaluationError::Invalid(
                crate::histogram_call::DUPLICATE_LABELSET,
            )
            .into()),
        }
    }
}

struct TypedPoint {
    time_ms: i64,
    start_time_ms: i64,
    lanes: TickLanes,
}

impl TypedPoint {
    fn first(&self) -> SampleRef<'_> {
        let (start_time_ms, value) = match &self.lanes {
            TickLanes::Float { value, .. } => (self.start_time_ms, SampleValueRef::Float(*value)),
            TickLanes::Histogram(hist) => (
                self.start_time_ms,
                SampleValueRef::FloatHistogram(hist.as_ref()),
            ),
            TickLanes::Both {
                float, float_start, ..
            } => (*float_start, SampleValueRef::Float(*float)),
        };
        SampleRef {
            time_ms: self.time_ms,
            start_time_ms,
            value,
        }
    }

    fn companion(&self) -> Option<SampleRef<'_>> {
        let TickLanes::Both { histogram, .. } = &self.lanes else {
            return None;
        };
        Some(SampleRef {
            time_ms: self.time_ms,
            start_time_ms: self.start_time_ms,
            value: SampleValueRef::FloatHistogram(histogram.as_ref()),
        })
    }

    fn ring_units(&self) -> u64 {
        match &self.lanes {
            // The ring owns both the extra float and its sample charge alongside the histogram.
            TickLanes::Both { histogram, .. } => {
                crate::statistics::weight(SampleValueRef::FloatHistogram(histogram.as_ref())) + 2
            }
            _ => crate::statistics::weight(self.first().value),
        }
    }
}

#[cfg(target_pointer_width = "64")]
const _: () = assert!(size_of::<Option<TypedPoint>>() == 48);

#[cfg(test)]
pub(crate) const TYPED_SLOT_BYTES: u64 = size_of::<Option<TypedPoint>>() as u64;

pub(crate) struct TypedMemoryVector {
    values: AccountedVec<Option<TypedPoint>>,
    head: usize,
    len: usize,
    weight: u64,
    samples: OwnedSamples,
    position: usize,
    replay: usize,
}

pub(crate) type DirectValueReader = SeriesReader<TypedMemoryVector>;

pub(crate) fn direct_values(
    bounds: TimeBounds,
    capacity: usize,
    account: &QueryAccounting,
) -> Result<DirectValueReader, StorageError> {
    if capacity == 0 {
        return Err(StorageError::Invalid("zero computed vector ring capacity"));
    }
    let allocation = AllocationContext::new(account, MemoryKind::Workspace);
    let mut values = AccountedVec::with_capacity_in(capacity, Some(&allocation));
    for _ in 0..capacity {
        values.push(None);
    }
    SeriesReader::new(
        TypedMemoryVector {
            values,
            head: 0,
            len: 0,
            weight: 0,
            samples: OwnedSamples::new(account, 0),
            position: 0,
            replay: 0,
        },
        bounds,
        account,
    )
}

impl TypedMemoryVector {
    fn point(&self, index: usize) -> &TypedPoint {
        self.values[(self.head + index) % self.values.len()]
            .as_ref()
            .expect("occupied typed ring slot")
    }

    fn push(
        &mut self,
        time_ms: i64,
        start_time_ms: i64,
        lanes: TickLanes,
    ) -> Result<(), ExecutionError> {
        if self.len == self.values.len() {
            return Err(ExecutionError::Internal);
        }
        let point = TypedPoint {
            time_ms,
            start_time_ms,
            lanes,
        };
        let weight = point.ring_units();
        let slot = (self.head + self.len) % self.values.len();
        self.values[slot] = Some(point);
        self.len += 1;
        self.weight = self.weight.saturating_add(weight);
        self.samples.resize(self.weight);
        Ok(())
    }
}

impl SeriesReader<TypedMemoryVector> {
    pub(crate) fn produce(
        &mut self,
        time_ms: i64,
        start_time_ms: i64,
        value: Option<TickLanes>,
        row: &mut Row,
    ) -> Result<(), ExecutionError> {
        if self.failed {
            return Err(ExecutionError::Internal);
        }
        let result = (|| {
            if self.scanned_to().is_some_and(|last| last >= time_ms) {
                return Err(StorageError::Invalid("computed vector moved backwards").into());
            }
            let produced = value.is_some();
            if let Some(value) = value {
                self.source
                    .as_mut()
                    .expect("open typed vector")
                    .value
                    .push(time_ms, start_time_ms, value)?;
            }
            let point = self.next_until(time_ms, row)?;
            match (produced, point) {
                (true, Some(point)) if point.sample.time_ms == time_ms => {}
                (false, None) => {}
                _ => return Err(ExecutionError::Internal),
            }
            Ok(())
        })();
        if result.is_err() {
            self.failed = true;
        }
        result
    }

    pub(crate) fn produced_lanes(&self, time_ms: i64) -> impl Iterator<Item = SampleRef<'_>> {
        let source = &self.source.as_ref().expect("open typed vector").value;
        let point = source.len.checked_sub(1).map(|last| source.point(last));
        point
            .filter(|point| point.time_ms == time_ms)
            .into_iter()
            .flat_map(|point| std::iter::once(point.first()).chain(point.companion()))
    }
}

impl SeriesSource for TypedMemoryVector {
    type Owner = crate::storage::SelfAccounting;

    fn resources(&self) -> ProviderResources {
        ProviderResources::default()
    }

    fn next_point(
        &mut self,
        bounds: TimeBounds,
        _row: &mut Row,
    ) -> Result<CursorNext<'_>, ExecutionError> {
        let Self {
            values,
            head,
            len,
            position,
            ..
        } = self;
        if *position == *len {
            return Ok(CursorNext::BeforeNext);
        }
        let point = values[(*head + *position) % values.len()]
            .as_ref()
            .expect("occupied typed ring slot");
        if point.time_ms > bounds.end_ms {
            return Ok(CursorNext::BeforeNext);
        }
        *position += 1;
        Ok(CursorNext::Point(VectorPoint {
            sample: point.first(),
            rollup_interval_s: 0,
        }))
    }

    fn next_sample_ms(&self) -> Option<i64> {
        (self.position < self.len).then(|| self.point(self.position).time_ms)
    }

    fn release(&mut self, from_ms: i64, _: &mut Row) -> Result<(), ExecutionError> {
        let mut expired = 0;
        let mut weight = 0_u64;
        while expired < self.len {
            let point = self.values[(self.head + expired) % self.values.len()]
                .as_ref()
                .expect("occupied typed ring slot");
            if point.time_ms >= from_ms {
                break;
            }
            weight = weight.saturating_add(point.ring_units());
            expired += 1;
        }
        let capacity = self.values.len();
        for index in 0..expired {
            self.values[(self.head + index) % capacity] = None;
        }
        self.head = (self.head + expired) % self.values.len();
        self.len -= expired;
        self.position = self.position.saturating_sub(expired);
        self.replay = self.replay.saturating_sub(expired);
        self.weight = self.weight.saturating_sub(weight);
        self.samples.resize(self.weight);
        Ok(())
    }

    fn window(&mut self, first_ms: i64, _: &mut Row) -> Result<(), ExecutionError> {
        self.replay = 0;
        while self.replay < self.len && self.point(self.replay).time_ms < first_ms {
            self.replay += 1;
        }
        Ok(())
    }

    fn window_companion(&self) -> Option<VectorPoint<'_>> {
        let point = self.point(self.replay.checked_sub(1)?);
        Some(VectorPoint {
            sample: point.companion()?,
            rollup_interval_s: 0,
        })
    }

    fn window_next(
        &mut self,
        until_ms: i64,
        _: &mut Row,
    ) -> Result<CursorNext<'_>, ExecutionError> {
        let Self {
            values,
            head,
            len,
            replay,
            ..
        } = self;
        if *replay == *len {
            return Ok(CursorNext::End);
        }
        let point = values[(*head + *replay) % values.len()]
            .as_ref()
            .expect("occupied typed ring slot");
        if point.time_ms > until_ms {
            return Ok(CursorNext::End);
        }
        *replay += 1;
        Ok(CursorNext::Point(VectorPoint {
            sample: point.first(),
            rollup_interval_s: 0,
        }))
    }
}
