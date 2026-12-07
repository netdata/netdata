// SPDX-License-Identifier: GPL-3.0-or-later
//! One bounded point and the output-row context shared by every storage contract.
use crate::{
    accounting::QueryAccounting,
    execution::ExecutionError,
    storage::{Control, StorageError},
    value::SampleRef,
};
use std::cell::Cell;

/// A single borrowed point; no provider time batch is exposed to the evaluator.
#[doc(hidden)]
pub struct Point<'a> {
    pub sample: SampleRef<'a>,
    pub rollup_interval_s: u32,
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
