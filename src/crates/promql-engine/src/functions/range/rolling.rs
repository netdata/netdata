// SPDX-License-Identifier: GPL-3.0-or-later
use crate::{
    functions::range::float::{RateKind, RateWindow},
    functions::range::reduce::FoldKind,
};

#[derive(Clone, Copy, PartialEq, Eq)]
pub(crate) enum RollingOperator {
    Extrapolated {
        kind: RateKind,
        start_timestamps: bool,
    },
    Numeric(FoldKind),
    Extended {
        kind: RateKind,
        smoothed: bool,
    },
}

#[derive(Clone, Copy)]
pub(crate) struct WindowSchedule {
    pub(crate) step_ms: i64,
    pub(crate) width: i64,
    pub(crate) range_ns: i64,
    pub(crate) max_windows: usize,
}

/// Earliest tick at or after a sample on the prepared grid from `first` through `last`.
pub(crate) fn first_window_tick(time: i64, first: i64, last: i64, step: i64) -> i64 {
    debug_assert!(step > 0 && first <= last && time <= last);
    if time <= first {
        first
    } else {
        time + (last - time) % step
    }
}

impl WindowSchedule {
    pub(crate) fn extended_window(self, physical_end: i64, smoothed: bool) -> RateWindow {
        let interior = self.range_ns / 1_000_000;
        // The physical span includes the same truncated lookback on both sides under smoothing.
        let right = if smoothed {
            (self.width - interior) / 2
        } else {
            0
        };
        let end_ms = physical_end - right;
        RateWindow {
            start_ms: end_ms - interior,
            end_ms,
            range_ns: self.range_ns,
            start_timestamps: false,
        }
    }

    pub(crate) fn rate_window(self, end_ms: i64, start_timestamps: bool) -> RateWindow {
        RateWindow {
            start_ms: end_ms - self.width,
            end_ms,
            range_ns: self.range_ns,
            start_timestamps,
        }
    }
}

#[derive(Default)]
pub(crate) struct WindowWork {
    pub(crate) folds: u64,
    pub(crate) max_windows: u64,
    pub(crate) max_resets: u64,
}
