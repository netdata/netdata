// SPDX-License-Identifier: GPL-3.0-or-later
//! One storage-independent streaming vector with permanent lower-bound release.
use super::*;
use crate::point::{Point, Row};
use std::ops::ControlFlow;

/// All stored and computed inputs expose the same permanent [from, to] anchors.
pub(crate) trait Vector {
    fn bounds(&self) -> TimeBounds;
    /// Advance `to` by one physical point, or prove the opening interval exhausted.
    fn next(&mut self, row: &mut Row) -> Result<Option<Point<'_>>, ExecutionError>;
    /// Permanently discard everything before from_ms; backward release is a no-op and replay below it is invalid.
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
