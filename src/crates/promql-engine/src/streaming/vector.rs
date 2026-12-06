// SPDX-License-Identifier: GPL-3.0-or-later
//! One storage-independent streaming vector with permanent lower-bound release.
use super::*;
use std::{cell::Cell, ops::ControlFlow};

/// A single borrowed point; no provider time batch is exposed to the evaluator.
pub(crate) struct Point<'a> {
    pub(crate) sample: SampleRef<'a>,
    pub(crate) rollup_interval_s: u32,
}

/// Output-row context. Step 2 owns its aggregation/publication cadence.
#[doc(hidden)]
pub struct Row<'a> {
    pub(crate) control: &'a Control,
    pub(crate) account: &'a QueryAccounting,
    pub(crate) work: Cell<u64>,
    pub(crate) samples_read: Cell<u64>,
    overflow: Cell<bool>,
}

impl<'a> Row<'a> {
    pub(crate) fn new(control: &'a Control, account: &'a QueryAccounting) -> Self {
        Self {
            control,
            account,
            work: Cell::new(0),
            samples_read: Cell::new(0),
            overflow: Cell::new(false),
        }
    }

    pub(crate) fn begin(&self) -> Result<(), ExecutionError> {
        debug_assert_eq!(self.work.get(), 0);
        debug_assert_eq!(self.samples_read.get(), 0);
        self.control.check()?;
        Ok(())
    }

    pub(crate) fn work(&self, amount: u64) {
        self.work
            .set(self.work.get().checked_add(amount).unwrap_or_else(|| {
                self.overflow.set(true);
                u64::MAX
            }));
    }

    pub(crate) fn samples_read(&self, amount: u64) {
        self.samples_read.set(
            self.samples_read
                .get()
                .checked_add(amount)
                .unwrap_or_else(|| {
                    self.overflow.set(true);
                    u64::MAX
                }),
        );
    }

    pub(crate) fn absorb(&self, other: &Row) {
        self.work(other.work.take());
        self.samples_read(other.samples_read.take());
        if other.overflow.take() {
            self.overflow.set(true);
        }
    }

    pub(crate) fn end(&self) {
        self.flush();
    }

    fn flush(&self) {
        let work = self.work.take();
        if work != 0 {
            self.account.work(work);
        }
        let samples_read = self.samples_read.take();
        if samples_read != 0 {
            self.account.samples_read(samples_read);
        }
        if self.overflow.take() {
            self.account.statistics_overflow();
        }
    }
}

impl Drop for Row<'_> {
    fn drop(&mut self) {
        self.flush();
    }
}

pub(crate) fn checked_point(
    sample: SampleRef<'_>,
    interval_ms: i64,
) -> Result<Point<'_>, ExecutionError> {
    if interval_ms < 0 || interval_ms % 1000 != 0 {
        return Err(StorageError::Invalid("invalid vector rollup interval").into());
    }
    let rollup_interval_s = u32::try_from(interval_ms / 1000)
        .map_err(|_| StorageError::Invalid("vector rollup interval overflow"))?;
    Ok(Point {
        sample,
        rollup_interval_s,
    })
}

/// All stored and computed inputs expose the same permanent [from, to] anchors.
pub(crate) trait Vector {
    fn bounds(&self) -> TimeBounds;
    /// Advance `to` by one physical point, or prove the opening interval exhausted.
    fn next(&mut self, row: &mut Row) -> Result<Option<Point<'_>>, ExecutionError>;
    /// Permanently discard everything before from_ms; replay below it is invalid.
    fn release(&mut self, from_ms: i64, row: &mut Row) -> Result<(), ExecutionError>;
    /// Re-iterate the retained window from first_ms through the current `to` without moving either anchor.
    fn window(
        &mut self,
        first_ms: i64,
        row: &mut Row,
        visit: &mut impl FnMut(Point<'_>) -> Result<ControlFlow<()>, ExecutionError>,
    ) -> Result<(), ExecutionError>;
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::accounting::EngineAccounting;

    #[test]
    fn row_end_publishes_once_and_drop_does_not_repeat_it() {
        let account = EngineAccounting::default().query();
        let control = Control::default();
        let row = Row::new(&control, &account);
        row.begin().unwrap();
        row.work(3);
        row.samples_read(2);
        row.end();
        let observed = account.snapshot();
        assert_eq!(observed.work, 3);
        assert_eq!(observed.statistics.samples.samples_read, 2);
        row.end();
        drop(row);
        assert_eq!(account.snapshot().work, 3);
        assert_eq!(account.snapshot().statistics.samples.samples_read, 2);
    }

    #[test]
    fn unended_row_flushes_counters_on_drop() {
        let account = EngineAccounting::default().query();
        let control = Control::default();
        let row = Row::new(&control, &account);
        row.work(4);
        row.samples_read(1);
        drop(row);
        assert_eq!(account.snapshot().work, 4);
        assert_eq!(account.snapshot().statistics.samples.samples_read, 1);
    }
}
