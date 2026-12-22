// SPDX-License-Identifier: GPL-3.0-or-later
//! What the engine reads from a provider: labels that have a value, and samples in the selector's own time range.
use crate::storage::*;
use std::cell::OnceCell;

pub(crate) struct BoundedQuery<Q> {
    value: Q,
}
impl<Q: QueryProvider> BoundedQuery<Q> {
    pub(crate) fn new(value: Q) -> Self {
        Self { value }
    }
}
pub(crate) struct BoundedSelection<S> {
    value: S,
    /// The selector's own time range.
    range: TimeBounds,
}
pub(crate) struct BoundedSeries<S> {
    value: S,
    /// The positions of the provider's labels that have a value, when some label has none (`accept_labels`).
    kept: OnceCell<Box<Vec<usize>>>,
    /// The selector's range, which a cursor of this series never leaves (`vector_cursor`).
    range: TimeBounds,
}
pub(crate) struct BoundedCursor<V> {
    /// None also while live, when the reader's bounds and the selector's range share no time.
    value: Option<V>,
    /// The current replay starts after the selector's range.
    replays_nothing: bool,
    range: TimeBounds,
}
impl<Q: QueryProvider> QueryProvider for BoundedQuery<Q> {
    fn requests_tier_plan(&self) -> bool {
        self.value.requests_tier_plan()
    }
    fn can_use_tier_lookback(&self) -> bool {
        self.value.can_use_tier_lookback()
    }
    fn set_tier_plan_with_lookback(
        &self,
        ceiling_ms: i64,
        last_ms: i64,
        counter: bool,
        average: bool,
        implicit_first_ms: i64,
    ) {
        self.value.set_tier_plan_with_lookback(
            ceiling_ms,
            last_ms,
            counter,
            average,
            implicit_first_ms,
        );
    }
    fn set_forward_range(&self, first_ms: i64, step_ms: i64, window_ms: i64) -> bool {
        self.value.set_forward_range(first_ms, step_ms, window_ms)
    }

    fn forward_range_work(&self, folds: u64, max_windows: u64, max_resets: u64) {
        self.value
            .forward_range_work(folds, max_windows, max_resets);
    }
    type Selection<'a>
        = BoundedSelection<Q::Selection<'a>>
    where
        Self: 'a;
    fn select(
        &self,
        request: SelectionRequest<'_>,
        control: &Control,
    ) -> Result<Self::Selection<'_>, StorageError> {
        let range = request.bounds;
        let value = self.value.select(request, control)?;
        Ok(BoundedSelection { value, range })
    }
}

impl<S: SeriesSelection> SeriesSelection for BoundedSelection<S> {
    type Series = BoundedSeries<S::Series>;
    fn next(&mut self, control: &Control) -> Result<Option<Self::Series>, StorageError> {
        let Some(value) = self.value.next(control)? else {
            return Ok(None);
        };
        let mut range = self.range;
        let span = value.native_selector_span();
        if span.widest_ms > 0 {
            // A record wider than the lookback can end before the range and still be the selected one.
            range.start_ms = range.start_ms.min(span.first_ms);
        }
        Ok(Some(BoundedSeries {
            value,
            kept: OnceCell::new(),
            range,
        }))
    }
    fn diagnostic_count(&self) -> usize {
        self.value.diagnostic_count()
    }
    fn diagnostic<R>(
        &self,
        index: usize,
        visit: impl for<'b> FnOnce(ProviderDiagnosticRef<'b>) -> R,
    ) -> R {
        self.value.diagnostic(index, visit)
    }
}
impl<S: Series> Series for BoundedSeries<S> {
    fn native_selector_span(&self) -> SelectorSpan {
        self.value.native_selector_span()
    }
    type Vector<'a>
        = BoundedCursor<S::Vector<'a>>
    where
        Self: 'a;
    /// Every series of an evaluation or a discovery is accepted here, so this is the one place that drops labels
    /// with an empty value. Prometheus's storage does so when it appends (tsdb/head_append.go, getOrCreate).
    fn accept_labels<'a>(
        &'a self,
        account: &QueryAccounting,
        control: &Control,
    ) -> Result<Vec<LabelRef<'a>>, StorageError> {
        let labels = self.label_views_checked(account, control)?;
        validate_labels_checked(&labels, account, control)?;
        let mut stride = ControlStride::new(control);
        let mut position = 0;
        while labels
            .get(position)
            .is_some_and(|label| !label.value.is_empty())
        {
            stride.tick()?;
            position += 1;
        }
        if position == labels.len() {
            return Ok(labels);
        }
        let mut kept = Vec::new();
        let mut views = Vec::new();
        for (position, &label) in labels.iter().enumerate() {
            stride.tick()?;
            if !label.value.is_empty() {
                kept.push(position);
                views.push(label);
            }
        }
        assert!(
            self.kept.set(Box::new(kept)).is_ok(),
            "accepted labels all have a value"
        );
        Ok(views)
    }
    fn label_count(&self) -> usize {
        if let Some(kept) = self.kept.get() {
            return kept.len();
        }
        self.value.label_count()
    }
    fn label(&self, index: usize) -> LabelRef<'_> {
        let index = self.kept.get().map_or(index, |kept| kept[index]);
        self.value.label(index)
    }
    fn borrowed_labels(&self) -> Option<LabelsRef<'_>> {
        if self.kept.get().is_some() {
            return None;
        }
        self.value.borrowed_labels()
    }
    /// The cursor serves only the samples in the selector's own range, as a TSDB does (tsdb/querier.go,
    /// selectSeriesSet). The readers open every series with the bounds of the whole query, and Prometheus's evaluator
    /// can look past the range of a selector: a fixed `@` below an aggregation's parameter moves with the step.
    fn vector_cursor(
        &self,
        bounds: TimeBounds,
        control: &Control,
    ) -> Result<Self::Vector<'_>, StorageError> {
        let bounds = TimeBounds {
            start_ms: bounds.start_ms.max(self.range.start_ms),
            end_ms: bounds.end_ms.min(self.range.end_ms),
        };
        let value = (bounds.start_ms <= bounds.end_ms)
            .then(|| self.value.vector_cursor(bounds, control))
            .transpose()?;
        Ok(BoundedCursor {
            value,
            replays_nothing: false,
            range: self.range,
        })
    }
}
impl<V: VectorCursor> VectorCursor for BoundedCursor<V> {
    fn next(&mut self, until_ms: i64, control: &Control) -> Result<CursorNext<'_>, StorageError> {
        match self.forward(until_ms) {
            Ok((value, until_ms)) => value.next(until_ms, control),
            Err(outside) => Ok(outside),
        }
    }

    fn next_with(
        &mut self,
        until_ms: i64,
        row: &mut crate::model::point::Row,
    ) -> Result<CursorNext<'_>, StorageError> {
        match self.forward(until_ms) {
            Ok((value, until_ms)) => value.next_with(until_ms, row),
            Err(outside) => Ok(outside),
        }
    }

    fn release(&mut self, from_ms: i64, control: &Control) -> Result<(), StorageError> {
        let from_ms = self.release_from(from_ms);
        self.value
            .as_mut()
            .map_or(Ok(()), |value| value.release(from_ms, control))
    }

    fn release_with(
        &mut self,
        from_ms: i64,
        row: &mut crate::model::point::Row,
    ) -> Result<(), StorageError> {
        let from_ms = self.release_from(from_ms);
        self.value
            .as_mut()
            .map_or(Ok(()), |value| value.release_with(from_ms, row))
    }

    fn window(&mut self, first_ms: i64, control: &Control) -> Result<(), StorageError> {
        match self.replay_from(first_ms) {
            Some((value, first_ms)) => value.window(first_ms, control),
            None => Ok(()),
        }
    }

    fn window_with(
        &mut self,
        first_ms: i64,
        row: &mut crate::model::point::Row,
    ) -> Result<(), StorageError> {
        match self.replay_from(first_ms) {
            Some((value, first_ms)) => value.window_with(first_ms, row),
            None => Ok(()),
        }
    }

    fn window_next(
        &mut self,
        until_ms: i64,
        control: &Control,
    ) -> Result<CursorNext<'_>, StorageError> {
        match self.replay(until_ms) {
            Some((value, until_ms)) => value.window_next(until_ms, control),
            None => Ok(CursorNext::End),
        }
    }

    fn window_next_with(
        &mut self,
        until_ms: i64,
        row: &mut crate::model::point::Row,
    ) -> Result<CursorNext<'_>, StorageError> {
        match self.replay(until_ms) {
            Some((value, until_ms)) => value.window_next_with(until_ms, row),
            None => Ok(CursorNext::End),
        }
    }
}
/// A reader's bounds can be wider than the selector's range. These turn its times into times of the provider's cursor;
/// what lies outside the range holds no sample.
impl<V: VectorCursor> BoundedCursor<V> {
    #[inline(always)]
    fn forward(&mut self, until_ms: i64) -> Result<(&mut V, i64), CursorNext<'static>> {
        let range = self.range;
        let Some(value) = self.value.as_mut() else {
            return Err(CursorNext::End);
        };
        if until_ms < range.start_ms {
            return Err(CursorNext::BeforeNext);
        }
        Ok((value, until_ms.min(range.end_ms)))
    }

    #[inline(always)]
    fn release_from(&self, from_ms: i64) -> i64 {
        from_ms.min(self.range.end_ms.saturating_add(1))
    }

    fn replay_from(&mut self, first_ms: i64) -> Option<(&mut V, i64)> {
        let range = self.range;
        self.replays_nothing = first_ms > range.end_ms;
        if self.replays_nothing {
            return None;
        }
        self.value
            .as_mut()
            .map(|value| (value, first_ms.max(range.start_ms)))
    }

    #[inline(always)]
    fn replay(&mut self, until_ms: i64) -> Option<(&mut V, i64)> {
        let range = self.range;
        if self.replays_nothing || until_ms < range.start_ms {
            return None;
        }
        self.value
            .as_mut()
            .map(|value| (value, until_ms.min(range.end_ms)))
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::model::value::{SampleRef, SampleValueRef};
    use crate::storage::Provider;

    /// Query, selection, series and cursor of a provider with one record at 0 and the given selector span.
    #[derive(Clone, Copy)]
    struct Wide(SelectorSpan);
    impl QueryProvider for Wide {
        type Selection<'a> = Wide;
        fn select(&self, _: SelectionRequest<'_>, _: &Control) -> Result<Wide, StorageError> {
            Ok(*self)
        }
    }
    impl SeriesSelection for Wide {
        type Series = Wide;
        fn next(&mut self, _: &Control) -> Result<Option<Wide>, StorageError> {
            Ok(Some(*self))
        }
    }
    impl Series for Wide {
        type Vector<'a> = Wide;
        fn label_count(&self) -> usize {
            0
        }
        fn label(&self, _: usize) -> LabelRef<'_> {
            unreachable!("a series without labels")
        }
        fn native_selector_span(&self) -> SelectorSpan {
            self.0
        }
        fn vector_cursor(&self, _: TimeBounds, _: &Control) -> Result<Wide, StorageError> {
            Ok(*self)
        }
    }
    impl VectorCursor for Wide {
        fn next(&mut self, _: i64, _: &Control) -> Result<CursorNext<'_>, StorageError> {
            Ok(CursorNext::Point(crate::model::point::Point {
                sample: SampleRef {
                    time_ms: 0,
                    start_time_ms: 0,
                    value: SampleValueRef::Float(1.0),
                },
                rollup_interval_s: 0,
            }))
        }
        fn release(&mut self, _: i64, _: &Control) -> Result<(), StorageError> {
            Ok(())
        }
        fn window(&mut self, _: i64, _: &Control) -> Result<(), StorageError> {
            Ok(())
        }
        fn window_next(&mut self, _: i64, _: &Control) -> Result<CursorNext<'_>, StorageError> {
            Ok(CursorNext::End)
        }
    }

    fn select_all<'a, Q: QueryProvider>(
        query: &'a BoundedQuery<Q>,
        bounds: TimeBounds,
        control: &Control,
    ) -> <BoundedQuery<Q> as QueryProvider>::Selection<'a> {
        query
            .select(
                SelectionRequest {
                    matchers: &[],
                    hints: Default::default(),
                    bounds,
                },
                control,
            )
            .unwrap()
    }

    #[test]
    fn a_cursor_with_wider_bounds_serves_only_the_range_of_its_selector() {
        fn times(mut read: impl FnMut() -> Option<i64>) -> Vec<i64> {
            std::iter::from_fn(&mut read).collect()
        }
        fn time(next: CursorNext<'_>) -> Option<i64> {
            match next {
                CursorNext::Point(point) => Some(point.sample.time_ms),
                CursorNext::BeforeNext | CursorNext::End => None,
            }
        }
        // The provider has a sample at each second and refuses a time outside the bounds of its cursor.
        let provider = crate::testing::test_storage::FixtureProvider::new(10, 1, 1);
        let control = Control::default();
        let wide = TimeBounds {
            start_ms: 1000,
            end_ms: 9000,
        };
        let query = BoundedQuery::new(provider.open(wide, &control).unwrap());
        let mut selection = select_all(
            &query,
            TimeBounds {
                start_ms: 3000,
                end_ms: 6000,
            },
            &control,
        );
        let series = selection.next(&control).unwrap().unwrap();
        let mut cursor = series.vector_cursor(wide, &control).unwrap();
        assert!(matches!(
            cursor.next(2999, &control).unwrap(),
            CursorNext::BeforeNext
        ));
        assert_eq!(
            times(|| time(cursor.next(9000, &control).unwrap())),
            [3000, 4000, 5000, 6000]
        );
        assert!(matches!(
            cursor.next(9000, &control).unwrap(),
            CursorNext::End
        ));
        for (first, until, expected) in [
            (1000, 9000, &[3000, 4000, 5000, 6000][..]),
            (1000, 2999, &[]),
            (5000, 9000, &[5000, 6000]),
            (6001, 9000, &[]),
            // A replay after the range leaves nothing behind for the next one.
            (4000, 4999, &[4000]),
        ] {
            cursor.window(first, &control).unwrap();
            assert_eq!(
                times(|| time(cursor.window_next(until, &control).unwrap())),
                expected,
                "{first}..{until}"
            );
        }
        cursor.release(8000, &control).unwrap();
        cursor.window(8000, &control).unwrap();
        assert!(matches!(
            cursor.window_next(9000, &control).unwrap(),
            CursorNext::End
        ));
        assert!(matches!(
            cursor.next(9000, &control).unwrap(),
            CursorNext::End
        ));
        drop(cursor);

        // Bounds that share no time with the range open nothing.
        let opened = || {
            provider.series[0]
                .source
                .counters
                .opened
                .load(std::sync::atomic::Ordering::Relaxed)
        };
        assert_eq!(opened(), 1);
        let late = TimeBounds {
            start_ms: 6001,
            end_ms: 9000,
        };
        let mut cursor = series.vector_cursor(late, &control).unwrap();
        assert!(matches!(
            cursor.next(9000, &control).unwrap(),
            CursorNext::End
        ));
        cursor.release(7000, &control).unwrap();
        cursor.window(7000, &control).unwrap();
        assert!(matches!(
            cursor.window_next(9000, &control).unwrap(),
            CursorNext::End
        ));
        assert_eq!(opened(), 1);
        drop(cursor);
        drop(series);
        drop(selection);
        drop(query);
        provider.assert_closed();
    }

    #[test]
    fn a_record_wider_than_the_lookback_is_served_before_the_range() {
        let control = Control::default();
        for (span, served) in [
            (SelectorSpan::default(), false),
            (
                SelectorSpan {
                    first_ms: 0,
                    widest_ms: 100,
                },
                true,
            ),
        ] {
            let query = BoundedQuery::new(Wide(span));
            let bounds = |start_ms| TimeBounds {
                start_ms,
                end_ms: 5,
            };
            let mut selection = select_all(&query, bounds(4), &control);
            let series = selection.next(&control).unwrap().unwrap();
            let mut cursor = series.vector_cursor(bounds(0), &control).unwrap();
            // The only record is at 0.
            assert_eq!(
                matches!(cursor.next(0, &control).unwrap(), CursorNext::Point(_)),
                served
            );
        }
    }
}
