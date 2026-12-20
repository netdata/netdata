// SPDX-License-Identifier: GPL-3.0-or-later
//! Exact quantile sorting in the current window’s accounted RAM scratch.
use crate::base::accounting::AccountedVec;
use crate::{
    base::accounting::{AccountedBox, AllocationContext, MemoryKind, QueryAccounting},
    functions::range::quantile_rank::Plan,
    storage::StorageError,
    support::go_sort_program::{Operation, Program},
};
pub(crate) struct RamWriter<'a> {
    values: &'a mut AccountedVec<u64>,
    count: usize,
}

impl RamWriter<'_> {
    pub(crate) fn push_with(
        &mut self,
        bits: u64,
        row: &crate::eval::streaming::Row,
    ) -> Result<(), StorageError> {
        if self.values.len() == self.count {
            return Err(StorageError::Invalid(
                "temporary float replay membership changed",
            ));
        }
        row.work(1);
        self.values.push(bits);
        Ok(())
    }
}

/// Exact current-window sorting uses RAM only after rank ambiguity requires raw float bits.
pub(crate) fn quantile_ram(
    count: u64,
    plan: Plan,
    row: &crate::eval::streaming::Row,
    account: &QueryAccounting,
    scratch: &mut AccountedVec<u64>,
    materialize: impl FnOnce(&mut RamWriter) -> Result<(), crate::eval::execution::ExecutionError>,
) -> Result<f64, crate::eval::execution::ExecutionError> {
    let count = usize::try_from(count)
        .map_err(|_| StorageError::Invalid("temporary float window exceeds address space"))?;
    scratch.clear();
    if scratch.capacity() < count {
        scratch.reserve(count);
    }
    let context = AllocationContext::new(account, MemoryKind::Workspace);
    let mut writer = RamWriter {
        values: scratch,
        count,
    };
    materialize(&mut writer)?;
    if writer.values.len() != count {
        return Err(StorageError::Invalid("temporary float replay membership changed").into());
    }
    let values = writer.values;
    let mut program = AccountedBox::new(Program::sort(count as u64), &context);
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
    use crate::{base::accounting::EngineAccounting, storage::Control};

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
        let engine = EngineAccounting::default();
        let account = engine.query();
        let control = Control::default();
        let row = crate::eval::streaming::Row::new(&control, &account);
        let mut scratch = AccountedVec::new(&account, MemoryKind::Workspace);
        let actual = quantile_ram(
            bits.len() as u64,
            plan,
            &row,
            &account,
            &mut scratch,
            |writer| {
                for bits in bits {
                    writer.push_with(bits, &row)?;
                }
                Ok(())
            },
        )
        .unwrap();
        // The middle ranks are +0 and -0. Interpolation at the integral rank yields +0.
        assert_eq!(actual.to_bits(), 0.0f64.to_bits());
        drop((row, scratch));
        let snapshot = account.snapshot();
        assert_eq!(snapshot.temporary_storage.stores.peak, 0);
        assert_eq!(snapshot.temporary_storage.extent.peak, 0);
        assert!(snapshot.memory[MemoryKind::Workspace as usize].peak >= bits.len() as u64 * 8);
        snapshot.assert_memory_released();
    }
}
