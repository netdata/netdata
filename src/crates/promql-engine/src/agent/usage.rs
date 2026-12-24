// SPDX-License-Identifier: GPL-3.0-or-later
//! The figures of a request for `stats=all`. They belong to the store, because they are read after the query is closed.
use netdata_agent::{CursorUsage, TIERS};
use std::cell::RefCell;

/// What the search for series and the reads did. A context has instances, which are the charts, and an instance has
/// metrics, which are the dimensions. Everything counts again each time that the request comes to it.
#[derive(Clone, Copy, Debug, Default)]
pub(crate) struct SelectionUsage {
    /// Contexts that the search looked at.
    pub(crate) contexts_visited: u64,
    /// Contexts whose name can match.
    pub(crate) contexts_admitted: u64,
    /// Contexts of which at least one metric became a series.
    pub(crate) contexts_selected: u64,
    /// Instances that the search looked at.
    pub(crate) instances_visited: u64,
    /// Instances of which at least one metric became a series.
    pub(crate) instances_selected: u64,
    /// Metrics that the search looked at.
    pub(crate) metrics_visited: u64,
    /// Metrics that became a series.
    pub(crate) metrics_selected: u64,
    /// Series that were given under the name that Prometheus accepts: `system_cpu` for `system.cpu`.
    pub(crate) aliases_emitted: u64,
    pub(crate) cursors_opened: u64,
    /// Readers of the storage engine that the cursors opened, one for each tier that they needed.
    pub(crate) readers_opened: u64,
    /// Lookups in the main page cache.
    pub(crate) cache_lookups: u64,
    /// Pages that the storage engine gave to its readers.
    pub(crate) acquired_pages: u64,
    /// Points that were read again for a window.
    pub(crate) replay_points: u64,
    /// Points that were only decoded to reach a later point of a compressed page.
    pub(crate) codec_prefix: u64,
    /// Points that were only added up to get the value of a counter inside a page.
    pub(crate) counter_prefix: u64,
}

/// What a request used so far. The query statistics report it.
#[derive(Clone, Copy, Debug, Default)]
pub(crate) struct Usage {
    /// The pages that the cursors read, for each storage tier. A page counts again when a cursor comes back to it.
    pub(crate) pages: [u64; TIERS],
    /// The points that the cursors read, for each storage tier.
    pub(crate) points: [u64; TIERS],
    /// The points that were added up to rebuild the values of counters.
    pub(crate) reconstruction_points: u64,
    /// The steps of the search, and the bytes that it compared.
    pub(crate) work: u64,
    /// A count reached its maximum and stopped there.
    pub(crate) overflowed: bool,
    pub(crate) selection: SelectionUsage,
}

#[derive(Default)]
pub(super) struct Counters(RefCell<Usage>);

impl Counters {
    /// Adds to one figure. A figure that reaches its maximum stays there, and the usage says so.
    pub(super) fn add(&self, amount: u64, figure: impl FnOnce(&mut Usage) -> &mut u64) {
        let mut usage = self.0.borrow_mut();
        let figure = figure(&mut usage);
        let (sum, overflowed) = figure.overflowing_add(amount);
        *figure = if overflowed { u64::MAX } else { sum };
        usage.overflowed |= overflowed;
    }

    /// Adds the work of a cursor that is about to be closed.
    pub(super) fn add_cursor(&self, cursor: &CursorUsage) {
        for (tier, (points, pages)) in cursor.points.iter().zip(cursor.pages).enumerate() {
            self.add(*points, |usage| &mut usage.points[tier]);
            self.add(pages, |usage| &mut usage.pages[tier]);
        }
        self.add(cursor.folds, |usage| &mut usage.reconstruction_points);
        self.add(cursor.readers, |usage| &mut usage.selection.readers_opened);
        self.add(cursor.lookups, |usage| &mut usage.selection.cache_lookups);
        self.add(cursor.acquired_pages, |usage| {
            &mut usage.selection.acquired_pages
        });
        self.add(cursor.replayed, |usage| &mut usage.selection.replay_points);
        self.add(cursor.codec_prefix, |usage| {
            &mut usage.selection.codec_prefix
        });
        self.add(cursor.counter_prefix, |usage| {
            &mut usage.selection.counter_prefix
        });
    }

    pub(super) fn get(&self) -> Usage {
        *self.0.borrow()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn a_figure_stops_at_its_maximum() {
        let counters = Counters::default();
        counters.add(u64::MAX - 1, |usage| &mut usage.points[1]);
        counters.add(1, |usage| &mut usage.points[1]);
        assert_eq!(counters.get().points, [0, u64::MAX, 0, 0, 0]);
        assert!(!counters.get().overflowed);
        counters.add(1, |usage| &mut usage.points[1]);
        counters.add(3, |usage| &mut usage.selection.contexts_visited);
        let usage = counters.get();
        assert_eq!(usage.points, [0, u64::MAX, 0, 0, 0]);
        assert_eq!(usage.selection.contexts_visited, 3);
        assert!(usage.overflowed);
    }

    #[test]
    fn each_figure_of_a_cursor_has_its_place() {
        let counters = Counters::default();
        let cursor = CursorUsage {
            points: [1, 2, 3, 4, 5],
            pages: [6, 7, 8, 9, 10],
            folds: 11,
            readers: 12,
            lookups: 13,
            acquired_pages: 14,
            replayed: 15,
            codec_prefix: 16,
            counter_prefix: 17,
        };
        counters.add_cursor(&cursor);
        counters.add_cursor(&cursor);
        let usage = counters.get();
        assert_eq!(usage.points, [2, 4, 6, 8, 10]);
        assert_eq!(usage.pages, [12, 14, 16, 18, 20]);
        assert_eq!(usage.reconstruction_points, 22);
        let selection = usage.selection;
        assert_eq!(
            (selection.readers_opened, selection.cache_lookups),
            (24, 26)
        );
        assert_eq!(
            (selection.acquired_pages, selection.replay_points),
            (28, 30)
        );
        assert_eq!((selection.codec_prefix, selection.counter_prefix), (32, 34));
        assert_eq!(selection.cursors_opened, 0);
    }
}
