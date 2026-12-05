// SPDX-License-Identifier: GPL-3.0-or-later
//! Buffer completed float outputs only while their consumer can revisit them.
use super::*;
use crate::{
    accounting::MemoryLease, range_float::Point, statistics::OwnedSamples, value::SampleValueRef,
};
use std::collections::VecDeque;

pub type EmitFloat<'a> = dyn FnMut(i64, i64, f64) -> Result<(), ExecutionError> + 'a;

struct ComputedFloats<P> {
    produce: P,
    values: VecDeque<Point>,
    bytes: MemoryLease,
    samples: OwnedSamples,
}

/// The producer receives the next interval and publishes (time, start time, value).
/// Retained forward reads leave values for replay. Consuming reads never store them.
pub fn computed_floats<'a, P>(
    bounds: TimeBounds,
    account: &'a QueryAccounting,
    produce: P,
) -> Result<SeriesReader<'a, impl SeriesSource + 'a>, StorageError>
where
    P: FnMut(TimeBounds, &Control, &mut EmitFloat<'_>) -> Result<(), ExecutionError> + 'a,
{
    SeriesReader::new(
        ComputedFloats {
            produce,
            values: VecDeque::new(),
            bytes: account.hold(MemoryKind::Workspace, 0),
            samples: OwnedSamples::new(account, 0),
        },
        bounds,
        account,
    )
}

fn sample(point: Point) -> SampleRef<'static> {
    SampleRef {
        time_ms: point.time,
        start_time_ms: point.start,
        value: SampleValueRef::Float(point.value),
    }
}

impl<P: FnMut(TimeBounds, &Control, &mut EmitFloat<'_>) -> Result<(), ExecutionError>>
    ComputedFloats<P>
{
    fn forward(
        &mut self,
        bounds: TimeBounds,
        control: &Control,
        retain_for_replay: bool,
        mut emit: impl FnMut(Batch<'_>) -> ControlFlow<()>,
    ) -> Result<(), ExecutionError> {
        let mut stopped = false;
        (self.produce)(bounds, control, &mut |time, start, value| {
            // The reader owns the original error. Unwind any upstream operators.
            if stopped {
                return Err(ExecutionError::Internal);
            }
            let point = Point { time, start, value };
            if retain_for_replay {
                let capacity = self.values.capacity();
                self.values.push_back(point);
                if self.values.capacity() != capacity {
                    self.bytes
                        .resize((self.values.capacity() * size_of::<Point>()) as u64);
                }
                self.samples.resize(self.values.len() as u64);
            }
            stopped = emit(Batch::Computed(sample(point))).is_break();
            if stopped {
                Err(ExecutionError::Internal)
            } else {
                Ok(())
            }
        })
    }
}

impl<P: FnMut(TimeBounds, &Control, &mut EmitFloat<'_>) -> Result<(), ExecutionError>> SeriesSource
    for ComputedFloats<P>
{
    type Owner = crate::storage::TrackResources;

    fn resources(&self) -> ProviderResources {
        ProviderResources::default()
    }

    fn visit(
        &mut self,
        read: Read,
        bounds: TimeBounds,
        control: &Control,
        _account: &QueryAccounting,
        mut emit: impl FnMut(Batch<'_>) -> ControlFlow<()>,
    ) -> Result<(), ExecutionError> {
        if read == Read::Forward {
            return self.forward(bounds, control, true, emit);
        }
        let first = self
            .values
            .partition_point(|point| point.time < bounds.start_ms);
        for &point in self
            .values
            .range(first..)
            .take_while(|point| point.time <= bounds.end_ms)
        {
            if emit(Batch::Computed(sample(point))).is_break() {
                break;
            }
        }
        Ok(())
    }

    fn visit_consuming(
        &mut self,
        bounds: TimeBounds,
        control: &Control,
        _account: &QueryAccounting,
        emit: impl FnMut(Batch<'_>) -> ControlFlow<()>,
    ) -> Result<(), ExecutionError> {
        self.forward(bounds, control, false, emit)
    }

    fn release_through(
        &mut self,
        time_ms: i64,
        _: &Control,
        _account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        let expired = self.values.partition_point(|point| point.time <= time_ms);
        self.values.drain(..expired);
        self.samples.resize(self.values.len() as u64);
        Ok(())
    }
}
