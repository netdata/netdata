// SPDX-License-Identifier: GPL-3.0-or-later
use crate::{functions::range::reduce::FoldKind, functions::range::rolling::RollingOperator};

#[derive(Clone, Copy, PartialEq, Eq)]
pub(crate) enum WindowOperator {
    Rolling(RollingOperator),
    SmoothedSelector,
    Count,
    Present,
    Last,
    Select(FoldKind),
    Transitions {
        kind: FoldKind,
        start_timestamps: bool,
        histogram_resets: bool,
        anchored: bool,
    },
    Instant {
        counter: bool,
        start_timestamps: bool,
    },
}

impl WindowOperator {
    /// Go counts no samples for a smoothed instant selector (engine.go smoothSeries).
    pub(crate) fn credits_reads(self) -> bool {
        self != Self::SmoothedSelector
    }
}
