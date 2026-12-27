// SPDX-License-Identifier: GPL-3.0-or-later
//! The floats of the current window in RAM, and the exact quantile that sorts them.
use crate::{
    eval::{execution::ExecutionError, series::Row},
    functions::range::quantile_rank::Plan,
    model::value::{SampleRef, SampleValueRef},
    storage::StorageError,
};
use go_std::sort::{Operation, Program};

/// A window with more floats is read again for each pass. These take 4 KiB for each function of a query.
pub(crate) const HELD_FLOATS: usize = 512;

/// The floats of a window in its order. Its first pass fills it, so that the later passes need no reads.
pub(crate) struct HeldWindow<'a> {
    floats: &'a mut Vec<u64>,
    whole: bool,
}

impl<'a> HeldWindow<'a> {
    /// Only ranks take a second pass. For another function the scratch stays as it is.
    pub(crate) fn new(ranks: bool, floats: &'a mut Vec<u64>) -> Self {
        if ranks {
            floats.clear();
        }
        Self {
            floats,
            whole: ranks,
        }
    }

    pub(crate) fn push(&mut self, value: SampleValueRef<'_>) {
        let SampleValueRef::Float(float) = value else {
            return;
        };
        if !self.whole || value.is_stale() {
            return;
        }
        if self.floats.len() == HELD_FLOATS {
            self.whole = false;
            return;
        }
        self.floats.push(float.to_bits());
    }

    /// Visits the floats as samples without a time, which no rank reads. Returns false when the window is not held.
    pub(crate) fn replay(
        &self,
        row: &Row,
        mut visit: impl FnMut(SampleRef<'_>) -> Result<(), ExecutionError>,
    ) -> Result<bool, ExecutionError> {
        if !self.whole {
            return Ok(false);
        }
        for &bits in self.floats.iter() {
            row.tick()?;
            visit(SampleRef {
                time_ms: 0,
                start_time_ms: 0,
                value: SampleValueRef::Float(f64::from_bits(bits)),
            })?;
        }
        Ok(true)
    }

    /// The floats for a sort. It changes their order, so the window is not held any more.
    pub(crate) fn for_sort(
        &mut self,
        count: u64,
        row: &Row,
        read: impl FnOnce(
            &mut dyn FnMut(SampleRef<'_>) -> Result<(), ExecutionError>,
        ) -> Result<(), ExecutionError>,
    ) -> Result<&mut [u64], ExecutionError> {
        const CHANGED: StorageError =
            StorageError::Invalid("temporary float replay membership changed");
        let count = usize::try_from(count)
            .map_err(|_| StorageError::Invalid("temporary float window exceeds address space"))?;
        if !std::mem::take(&mut self.whole) {
            self.floats.clear();
            self.floats.reserve(count);
            read(&mut |sample| {
                if let SampleValueRef::Float(float) = sample.value
                    && !sample.value.is_stale()
                {
                    if self.floats.len() == count {
                        return Err(CHANGED.into());
                    }
                    row.work(1);
                    self.floats.push(float.to_bits());
                }
                Ok(())
            })?;
        }
        if self.floats.len() != count {
            return Err(CHANGED.into());
        }
        Ok(self.floats)
    }
}

/// Exact current-window sorting uses RAM only after rank ambiguity requires raw float bits.
pub(crate) fn quantile_ram(
    plan: Plan,
    row: &Row,
    values: &mut [u64],
) -> Result<f64, ExecutionError> {
    let mut program = Box::new(Program::sort(values.len() as u64));
    let mut reply = None;
    loop {
        // The sort runs O(n log n) steps after the window's last replayed point.
        row.tick()?;
        row.work(1);
        match program.next(reply.take()) {
            Operation::Step => (),
            Operation::Less(a, b) => {
                let left = f64::from_bits(values[a as usize]);
                let right = f64::from_bits(values[b as usize]);
                reply = Some(left.is_nan() || left < right);
            }
            Operation::Swap(a, b) => values.swap(a as usize, b as usize),
            Operation::Done => break,
        }
    }
    Ok(plan.interpolate([
        f64::from_bits(values[plan.ordinals[0] as usize]),
        f64::from_bits(values[plan.ordinals[1] as usize]),
    ]))
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{base::accounting::QueryAccounting, storage::Control};

    #[test]
    fn current_window_ram_keeps_nan_and_zero_sort_semantics() {
        let bits = [
            0x8000_0000_0000_0000,
            0,
            0x7ff8_0000_0000_0001,
            0xfff8_0000_0000_0002,
            0x7ff0_0000_0000_0000,
            0xfff0_0000_0000_0000,
            0x3ff0_0000_0000_0000,
            0xbff0_0000_0000_0000,
            0x8000_0000_0000_0000,
            0,
            0x7ff8_0000_0000_0003,
            0xfff8_0000_0000_0004,
            0x4000_0000_0000_0000,
        ];
        let plan = Plan::new(0.5, bits.len() as u64);
        let account = QueryAccounting::default();
        let control = Control::default();
        let row = crate::eval::series::Row::new(&control, &account);
        let mut values = bits;
        let actual = quantile_ram(plan, &row, &mut values).unwrap();
        // The middle ranks are +0 and -0. Interpolation at the integral rank yields +0.
        assert_eq!(actual.to_bits(), 0.0f64.to_bits());
    }
}
