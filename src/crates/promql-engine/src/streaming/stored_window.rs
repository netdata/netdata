// SPDX-License-Identifier: GPL-3.0-or-later
//! Evaluate one physical matrix window and publish its result on the query clock.
use super::*;

use crate::{range_float::RateKind, streaming::MatrixInterval};

#[derive(Clone, Copy, PartialEq)]
pub(super) struct StoredWindow {
    pub(super) function: RangeFunction,
    pub(super) parameters: [f64; 2],
    pub(super) output: Grid,
    pub(super) invariant: bool,
    pub(super) request_maps: usize,
    pub(super) value_time_ms: i64,
    pub(super) source_end_ms: i64,
    pub(super) matrix: MatrixInterval,
    pub(super) extended_rate: Option<(RateKind, bool)>,
}

pub(super) fn matrix_interval(
    end: i64,
    range_ns: i64,
    lookback_ns: i64,
    smoothed: bool,
) -> Option<MatrixInterval> {
    let lower = end.checked_sub(range_ns.checked_add(lookback_ns)? / 1_000_000)?;
    if !smoothed {
        return Some(MatrixInterval::new(lower, end));
    }
    let end_ms = end.checked_add(lookback_ns / 1_000_000)?;
    // The pinned iterator rounds the doubled duration after multiplication only for its seek.
    let buffer_ms = (range_ns / 1_000_000).checked_add(lookback_ns.checked_mul(2)? / 1_000_000)?;
    Some(MatrixInterval {
        lower_ms: lower,
        end_ms,
        seek_ms: end_ms.checked_sub(buffer_ms)?,
    })
}

impl StoredWindow {
    pub(super) fn labels(self) -> LabelProjection {
        if matches!(self.function, RangeFunction::Fold(kind) if kind.preserves_name()) {
            LabelProjection::All
        } else {
            LabelProjection::DropReserved
        }
    }
}
