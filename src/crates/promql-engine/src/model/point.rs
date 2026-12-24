// SPDX-License-Identifier: GPL-3.0-or-later
//! The output-row context shared by every storage contract.
use crate::{
    base::accounting::QueryAccounting,
    eval::execution::ExecutionError,
    storage::{Control, ControlStride, Interrupted},
};
use std::cell::Cell;

/// What the engine keeps while it reads the samples of one output row. A cursor gets it with each call.
pub struct Row<'a> {
    pub(crate) control: &'a Control,
    pub(crate) account: &'a QueryAccounting,
    released: Cell<i64>,
    pub(crate) work: Cell<u64>,
    pub(crate) samples_read: Cell<u64>,
    provider_calls: Cell<u64>,
    samples_fetched: Cell<u64>,
    overflow: Cell<bool>,
    stride: ControlStride<'a>,
}

impl<'a> Row<'a> {
    pub(crate) fn new(control: &'a Control, account: &'a QueryAccounting) -> Self {
        Self {
            control,
            account,
            released: Cell::new(Self::KEEP),
            work: Cell::new(0),
            samples_read: Cell::new(0),
            provider_calls: Cell::new(0),
            samples_fetched: Cell::new(0),
            overflow: Cell::new(false),
            stride: ControlStride::new(control),
        }
    }

    /// `released` while a cursor must keep what it returns.
    const KEEP: i64 = -1;

    /// Runs `read`, in which nothing is read again, so a cursor may release each point as it returns it. Returns also the
    /// time through which it did.
    pub(crate) fn releasing<T>(&mut self, read: impl FnOnce(&mut Self) -> T) -> (T, Option<i64>) {
        self.released.set(0);
        let result = read(self);
        let through = self.released.replace(Self::KEEP);
        (result, (through > 0).then_some(through))
    }

    /// Whether nothing that a cursor returns now is read again, so that it may free each sample as it returns it. It may
    /// ignore this.
    #[inline]
    pub fn is_releasing(&self) -> bool {
        self.released.get() != Self::KEEP
    }

    /// A cursor that freed samples by itself tells the time of the last one, which is positive. Then the engine does not
    /// release them again. Means nothing when [`is_releasing`](Self::is_releasing) is false.
    #[inline]
    pub fn set_released(&self, time_ms: i64) {
        if self.is_releasing() {
            self.released.set(time_ms);
        }
    }

    pub(crate) fn released_through(&self, time_ms: i64) -> bool {
        time_ms > 0 && self.released.get() == time_ms
    }

    pub(crate) fn begin(&self) -> Result<(), ExecutionError> {
        debug_assert_eq!(self.work.get(), 0);
        debug_assert_eq!(self.samples_read.get(), 0);
        debug_assert_eq!(self.provider_calls.get(), 0);
        debug_assert_eq!(self.samples_fetched.get(), 0);
        self.control.check()?;
        Ok(())
    }

    /// One delivered or replayed point, or one lookup without a point.
    #[inline]
    pub(crate) fn tick(&self) -> Result<(), Interrupted> {
        self.stride.step()
    }

    /// The open windows that one point is about to be folded into: one for each step that sees it.
    #[inline]
    pub(crate) fn tick_windows(&self, live: usize) -> Result<(), Interrupted> {
        self.stride.steps(live)
    }

    #[inline]
    pub(crate) fn work(&self, amount: u64) {
        #[cfg(test)]
        crate::testing::test_storage::units_observed(amount);
        self.work
            .set(self.work.get().checked_add(amount).unwrap_or_else(|| {
                self.overflow.set(true);
                u64::MAX
            }));
    }

    #[inline]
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

    #[inline]
    fn add_provider_count(&self, counter: &Cell<u64>, amount: u64) {
        counter.set(counter.get().checked_add(amount).unwrap_or_else(|| {
            self.overflow.set(true);
            u64::MAX
        }));
    }

    #[inline]
    pub(crate) fn provider_call(&self) {
        self.add_provider_count(&self.provider_calls, 1);
    }

    #[inline]
    pub(crate) fn sample_fetched(&self) {
        self.add_provider_count(&self.samples_fetched, 1);
    }

    pub(crate) fn absorb(&self, other: &Row) {
        #[cfg(test)]
        let _transfer = crate::testing::test_storage::unit_transfer();
        self.work(other.work.take());
        self.samples_read(other.samples_read.take());
        self.add_provider_count(&self.provider_calls, other.provider_calls.take());
        self.add_provider_count(&self.samples_fetched, other.samples_fetched.take());
        if other.overflow.take() {
            self.overflow.set(true);
        }
    }

    pub(crate) fn end(&self) {
        self.flush();
    }

    /// `QueryAccounting::set_reads_unused` for the samples that the row reads from here on.
    pub(crate) fn set_reads_unused(&self, unused: bool) {
        if self.account.reads_unused() != unused {
            self.flush();
            self.account.set_reads_unused(unused);
        }
    }

    fn flush(&self) {
        #[cfg(test)]
        let _transfer = crate::testing::test_storage::unit_transfer();
        let work = self.work.take();
        if work != 0 {
            self.account.work(work);
        }
        self.account.row_observations(
            self.provider_calls.take(),
            self.samples_fetched.take(),
            self.samples_read.take(),
            self.overflow.take(),
        );
    }
}

impl Drop for Row<'_> {
    fn drop(&mut self) {
        self.flush();
    }
}
