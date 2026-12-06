// SPDX-License-Identifier: GPL-3.0-or-later
//! Fixed-capacity completed float outputs with rotational lower-bound release.
use super::*;
use crate::streaming::Point as VectorPoint;
use crate::{
    accounting::{AccountedVec, AllocationContext},
    range_float::Point,
    statistics::OwnedSamples,
    value::SampleValueRef,
};

pub type EmitFloat<'a> = dyn FnMut(i64, i64, f64) -> Result<(), ExecutionError> + 'a;

struct MemoryVector<P> {
    produce: P,
    values: AccountedVec<Point>,
    head: usize,
    len: usize,
    samples: OwnedSamples,
    position: usize,
    terminal: Option<ExecutionError>,
    terminal_at: usize,
    exhausted: bool,
}

/// The producer receives the next interval and publishes (time, start time, value).
/// The ring is allocated once from the consumer's prepared window capacity.
pub(crate) fn computed_floats<'a, P>(
    bounds: TimeBounds,
    capacity: usize,
    account: &'a QueryAccounting,
    produce: P,
) -> Result<SeriesReader<impl SeriesSource + 'a>, StorageError>
where
    P: FnMut(TimeBounds, &Control, &mut EmitFloat<'_>) -> Result<(), ExecutionError> + 'a,
{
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
            terminal: None,
            terminal_at: 0,
            exhausted: false,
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
    MemoryVector<P>
{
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

    fn forward(
        &mut self,
        bounds: TimeBounds,
        control: &Control,
        retain_for_replay: bool,
        mut emit: impl FnMut(Batch<'_>) -> ControlFlow<()>,
    ) -> Result<(), ExecutionError> {
        let mut stopped = false;
        let result = (self.produce)(bounds, control, &mut |time, start, value| {
            if stopped {
                return Err(ExecutionError::Internal);
            }
            let point = Point { time, start, value };
            if retain_for_replay {
                Self::push_parts(
                    &mut self.values,
                    self.head,
                    &mut self.len,
                    &mut self.samples,
                    point,
                )?;
            }
            stopped = emit(Batch::Computed(sample(point))).is_break();
            if stopped {
                Err(ExecutionError::Internal)
            } else {
                Ok(())
            }
        });
        if stopped { Ok(()) } else { result }
    }
}

impl<P: FnMut(TimeBounds, &Control, &mut EmitFloat<'_>) -> Result<(), ExecutionError>> SeriesSource
    for MemoryVector<P>
{
    type Owner = crate::storage::SelfAccounting;

    fn resources(&self) -> ProviderResources {
        ProviderResources::default()
    }

    fn exhausted(&self) -> bool {
        self.exhausted
    }

    fn next_point(
        &mut self,
        bounds: TimeBounds,
        row: &mut Row,
    ) -> Result<Option<VectorPoint<'_>>, ExecutionError> {
        if self.position == self.len {
            if self.position == self.terminal_at
                && let Some(error) = self.terminal.take()
            {
                self.exhausted = true;
                return Err(error);
            }
            if self.exhausted {
                return Ok(None);
            }
            if bounds.start_ms > bounds.end_ms {
                self.exhausted = true;
                return Ok(None);
            }
            let result = (self.produce)(bounds, row.control, &mut |time, start, value| {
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
                    self.exhausted = true;
                    return Err(error);
                }
                self.exhausted = true;
                return Ok(None);
            }
        }
        let point = self.point(self.position);
        if point.time > bounds.end_ms {
            return Ok(None);
        }
        self.position += 1;
        Ok(Some(VectorPoint {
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
        for index in 0..self.len {
            let point = self.point(index);
            if point.time < bounds.start_ms {
                continue;
            }
            if point.time > bounds.end_ms {
                break;
            }
            if emit(Batch::Computed(sample(point))).is_break() {
                break;
            }
        }
        Ok(())
    }

    fn release_through(
        &mut self,
        time_ms: i64,
        _: &Control,
        _account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        let mut expired = 0;
        while expired < self.len && self.point(expired).time <= time_ms {
            expired += 1;
        }
        self.head = (self.head + expired) % self.values.len();
        self.len -= expired;
        self.position = self.position.saturating_sub(expired);
        self.terminal_at = self.terminal_at.saturating_sub(expired);
        self.samples.resize(self.len as u64);
        Ok(())
    }
}
