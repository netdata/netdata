// SPDX-License-Identifier: GPL-3.0-or-later
//! One storage-independent streaming vector with permanent lower-bound release.
use super::*;
use std::ops::ControlFlow;

/// A single borrowed point; no provider time batch is exposed to the evaluator.
pub(crate) struct Point<'a> {
    pub(crate) sample: SampleRef<'a>,
    pub(crate) rollup_interval_s: u32,
}

/// Output-row context. Step 2 owns its aggregation/publication cadence.
pub(crate) struct Row<'a> {
    pub(crate) control: &'a Control,
    pub(crate) account: &'a QueryAccounting,
    pub(crate) work: u64,
    pub(crate) samples_read: u64,
}

impl<'a> Row<'a> {
    pub(crate) fn new(control: &'a Control, account: &'a QueryAccounting) -> Self {
        Self {
            control,
            account,
            work: 0,
            samples_read: 0,
        }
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
