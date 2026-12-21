// SPDX-License-Identifier: GPL-3.0-or-later
//! Reconcile owner snapshots at callbacks and releases without inventing transfer peaks.
use crate::{
    base::accounting::{
        AccountedBox, AccountedVec, AllocationContext, MemoryKind, QueryAccounting,
    },
    base::shared::Strong,
    storage::*,
};
use std::cell::{OnceCell, RefCell};

pub(crate) struct ObservedQuery<Q: QueryProvider> {
    value: Q,
    lease: RefCell<ResourceLease>,
    account: QueryAccounting,
}
impl<Q: QueryProvider> ObservedQuery<Q> {
    pub(crate) fn new(value: Q, account: &QueryAccounting) -> Self {
        let resources = value.resources();
        Self {
            value,
            lease: RefCell::new(ResourceLease::new(account, resources)),
            account: account.clone(),
        }
    }
    fn pair(&self, lease: &RefCell<ResourceLease>, resources: ProviderResources) {
        let query_resources = self.value.resources();
        ResourceLease::pair(
            &mut self.lease.borrow_mut(),
            query_resources,
            &mut lease.borrow_mut(),
            resources,
        );
    }
    fn triple(
        &self,
        a: &RefCell<ResourceLease>,
        ar: ProviderResources,
        b: &RefCell<ResourceLease>,
        br: ProviderResources,
    ) {
        let query_resources = self.value.resources();
        ResourceLease::triple(
            &mut self.lease.borrow_mut(),
            query_resources,
            &mut a.borrow_mut(),
            ar,
            &mut b.borrow_mut(),
            br,
        );
    }
    fn four(
        &self,
        a: (&RefCell<ResourceLease>, ProviderResources),
        b: (&RefCell<ResourceLease>, ProviderResources),
        c: (&RefCell<ResourceLease>, ProviderResources),
    ) {
        let query_resources = self.value.resources();
        ResourceLease::quartet(
            (&mut self.lease.borrow_mut(), query_resources),
            (&mut a.0.borrow_mut(), a.1),
            (&mut b.0.borrow_mut(), b.1),
            (&mut c.0.borrow_mut(), c.1),
        );
    }
}
trait SelectionObservation {
    fn snapshot(&self) -> (&RefCell<ResourceLease>, ProviderResources);
}
struct SelectionOwner<S> {
    value: RefCell<Option<S>>,
    lease: RefCell<ResourceLease>,
}
impl<S: SeriesSelection> SelectionObservation for SelectionOwner<S> {
    fn snapshot(&self) -> (&RefCell<ResourceLease>, ProviderResources) {
        (
            &self.lease,
            self.value
                .borrow()
                .as_ref()
                .map_or_else(ProviderResources::default, SeriesSelection::resources),
        )
    }
}
pub(crate) struct ObservedSelection<'a, Q: QueryProvider, S> {
    owner: Strong<SelectionOwner<S>>,
    /// The selector's own time range.
    range: TimeBounds,
    query: &'a ObservedQuery<Q>,
}
pub(crate) struct ObservedSeries<'a, Q: QueryProvider, S, P: SeriesSelection> {
    value: Option<S>,
    /// The positions of the provider's labels that have a value, when some label has none (`accept_labels`).
    kept: OnceCell<AccountedBox<AccountedVec<usize>>>,
    /// The selector's range, which a cursor of this series never leaves (`vector_cursor`).
    range: TimeBounds,
    lease: RefCell<ResourceLease>,
    query: &'a ObservedQuery<Q>,
    parent: Strong<SelectionOwner<P>>,
}
pub(crate) struct ObservedVectorCursor<'a, 'q, Q, S, P, V>
where
    Q: QueryProvider,
    S: Series,
    P: SeriesSelection,
    V: VectorCursor,
{
    /// None also while live, when the reader's bounds and the selector's range share no time.
    value: Option<V>,
    /// The current replay starts after the selector's range.
    replays_nothing: bool,
    lease: RefCell<ResourceLease>,
    parent: &'a ObservedSeries<'q, Q, S, P>,
}
impl<Q: QueryProvider> QueryProvider for ObservedQuery<Q> {
    fn needs_row_snapshots(&self) -> bool {
        self.value.needs_row_snapshots()
    }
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
        = ObservedSelection<'a, Q, Q::Selection<'a>>
    where
        Self: 'a;
    // These adapters already own their charges; external scan owners must not duplicate them.
    fn resources(&self) -> ProviderResources {
        ProviderResources::default()
    }
    fn select(
        &self,
        request: SelectionRequest<'_>,
        control: &Control,
    ) -> Result<Self::Selection<'_>, StorageError> {
        let result = self
            .value
            .select(
                SelectionRequest {
                    accounting: Some(&self.account),
                    ..request
                },
                control,
            )
            .map_err(|error| error.accounted(&self.account));
        match result {
            Ok(value) => {
                let resources = value.resources();
                let selection = ObservedSelection {
                    owner: Strong::new_in(
                        SelectionOwner {
                            value: RefCell::new(Some(value)),
                            lease: RefCell::new(ResourceLease::new(
                                &self.account,
                                ProviderResources::default(),
                            )),
                        },
                        Some(&AllocationContext::new(
                            &self.account,
                            MemoryKind::Workspace,
                        )),
                    ),
                    range: request.bounds,
                    query: self,
                };
                self.pair(&selection.owner.lease, resources);
                Ok(selection)
            }
            Err(error) => {
                let resources = self.value.resources();
                self.lease.borrow_mut().update(resources);
                Err(error)
            }
        }
    }
}

impl<'a, Q: QueryProvider, S: SeriesSelection + 'a> SeriesSelection
    for ObservedSelection<'a, Q, S>
{
    type Owner = SelfAccounting;
    type Series = ObservedSeries<'a, Q, S::Series, S>;
    fn resources(&self) -> ProviderResources {
        ProviderResources::default()
    }
    fn next(&mut self, control: &Control) -> Result<Option<Self::Series>, StorageError> {
        let result = self
            .owner
            .value
            .borrow_mut()
            .as_mut()
            .expect("live selection")
            .next(control)
            .map_err(|error| error.accounted(&self.query.account));
        let (_, selection_resources) = self.owner.snapshot();
        match result {
            Ok(Some(value)) => {
                let resources = value.resources();
                let mut range = self.range;
                let span = value.native_selector_span();
                if span.widest_ms > 0 {
                    // A record wider than the lookback can end before the range and still be the selected one.
                    range.start_ms = range.start_ms.min(span.first_ms);
                }
                let series = ObservedSeries {
                    value: Some(value),
                    kept: OnceCell::new(),
                    range,
                    lease: RefCell::new(ResourceLease::new(
                        &self.query.account,
                        ProviderResources::default(),
                    )),
                    query: self.query,
                    parent: self.owner.clone(),
                };
                self.query.triple(
                    &self.owner.lease,
                    selection_resources,
                    &series.lease,
                    resources,
                );
                Ok(Some(series))
            }
            other => {
                self.query.pair(&self.owner.lease, selection_resources);
                other.map(|_| None)
            }
        }
    }
    fn diagnostic_count(&self) -> usize {
        let result = self
            .owner
            .value
            .borrow()
            .as_ref()
            .expect("live selection")
            .diagnostic_count();
        let (_, resources) = self.owner.snapshot();
        self.query.pair(&self.owner.lease, resources);
        result
    }
    fn diagnostic<R>(
        &self,
        index: usize,
        visit: impl for<'b> FnOnce(ProviderDiagnosticRef<'b>) -> R,
    ) -> R {
        let result = self
            .owner
            .value
            .borrow()
            .as_ref()
            .expect("live selection")
            .diagnostic(index, |diagnostic| {
                let (_, resources) = self.owner.snapshot();
                self.query.pair(&self.owner.lease, resources);
                visit(diagnostic)
            });
        let (_, resources) = self.owner.snapshot();
        self.query.pair(&self.owner.lease, resources);
        result
    }
}
impl<Q: QueryProvider, S: Series, P: SeriesSelection> ObservedSeries<'_, Q, S, P> {
    fn observe(&self) {
        let (parent, resources) = self.parent.snapshot();
        self.query.triple(
            parent,
            resources,
            &self.lease,
            self.value.as_ref().expect("live series").resources(),
        );
    }
    fn reconcile(&self, cursor: &RefCell<ResourceLease>, resources: ProviderResources) {
        let selection = self.parent.snapshot();
        self.query.four(
            selection,
            (
                &self.lease,
                self.value.as_ref().expect("live series").resources(),
            ),
            (cursor, resources),
        );
    }
}
impl<'q, Q: QueryProvider, S: Series, P: SeriesSelection> Series for ObservedSeries<'q, Q, S, P> {
    type Owner = SelfAccounting;

    fn native_selector_span(&self) -> SelectorSpan {
        self.value
            .as_ref()
            .expect("live series")
            .native_selector_span()
    }
    #[cfg(feature = "qualification")]
    fn qualification_handle(&self) -> *const std::ffi::c_void {
        self.value
            .as_ref()
            .expect("live series")
            .qualification_handle()
    }

    type Vector<'a>
        = ObservedVectorCursor<'a, 'q, Q, S, P, S::Vector<'a>>
    where
        Self: 'a;
    fn resources(&self) -> ProviderResources {
        ProviderResources::default()
    }
    /// Every series of an evaluation or a discovery is accepted here, so this is the one place that drops labels
    /// with an empty value. Prometheus's storage does so when it appends (tsdb/head_append.go, getOrCreate).
    fn accept_labels<'a>(
        &'a self,
        account: &QueryAccounting,
        control: &Control,
    ) -> Result<AccountedVec<LabelRef<'a>>, StorageError> {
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
        let context = AllocationContext::new(account, MemoryKind::Workspace);
        let mut kept = AccountedVec::new(account, MemoryKind::Workspace);
        let mut views = AccountedVec::new(account, MemoryKind::Workspace);
        for (position, &label) in labels.iter().enumerate() {
            stride.tick()?;
            if !label.value.is_empty() {
                kept.push(position);
                views.push(label);
            }
        }
        assert!(
            self.kept.set(AccountedBox::new(kept, &context)).is_ok(),
            "accepted labels all have a value"
        );
        Ok(views)
    }
    fn label_count(&self) -> usize {
        if let Some(kept) = self.kept.get() {
            return kept.len();
        }
        let count = self.value.as_ref().expect("live series").label_count();
        self.observe();
        count
    }
    fn label(&self, index: usize) -> LabelRef<'_> {
        let index = self.kept.get().map_or(index, |kept| kept[index]);
        let label = self.value.as_ref().expect("live series").label(index);
        self.observe();
        label
    }
    fn borrowed_labels(&self) -> Option<LabelsRef<'_>> {
        if self.kept.get().is_some() {
            return None;
        }
        let labels = self
            .value
            .as_ref()
            .expect("live series")
            .borrowed_labels()?;
        self.observe();
        Some(labels)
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
        let result = (bounds.start_ms <= bounds.end_ms)
            .then(|| {
                self.value
                    .as_ref()
                    .expect("live series")
                    .vector_cursor(bounds, control)
            })
            .transpose()
            .map_err(|error| error.accounted(&self.query.account));
        match result {
            Ok(value) => {
                let resources = value
                    .as_ref()
                    .map_or_else(ProviderResources::default, VectorCursor::resources);
                let cursor = ObservedVectorCursor {
                    value,
                    replays_nothing: false,
                    lease: RefCell::new(ResourceLease::new(
                        &self.query.account,
                        ProviderResources::default(),
                    )),
                    parent: self,
                };
                self.reconcile(&cursor.lease, resources);
                Ok(cursor)
            }
            Err(error) => {
                self.observe();
                Err(error)
            }
        }
    }
}
impl<Q: QueryProvider, S: Series, P: SeriesSelection, V: VectorCursor> VectorCursor
    for ObservedVectorCursor<'_, '_, Q, S, P, V>
{
    type Owner = SelfAccounting;

    fn resources(&self) -> ProviderResources {
        self.parent.reconcile(
            &self.lease,
            self.value
                .as_ref()
                .map_or_else(ProviderResources::default, VectorCursor::resources),
        );
        ProviderResources::default()
    }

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
impl<Q: QueryProvider, S: Series, P: SeriesSelection, V: VectorCursor>
    ObservedVectorCursor<'_, '_, Q, S, P, V>
{
    #[inline(always)]
    fn forward(&mut self, until_ms: i64) -> Result<(&mut V, i64), CursorNext<'static>> {
        let range = self.parent.range;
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
        from_ms.min(self.parent.range.end_ms.saturating_add(1))
    }

    fn replay_from(&mut self, first_ms: i64) -> Option<(&mut V, i64)> {
        let range = self.parent.range;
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
        let range = self.parent.range;
        if self.replays_nothing || until_ms < range.start_ms {
            return None;
        }
        self.value
            .as_mut()
            .map(|value| (value, until_ms.min(range.end_ms)))
    }
}
impl<Q: QueryProvider, S> Drop for ObservedSelection<'_, Q, S> {
    fn drop(&mut self) {
        let value = self.owner.value.borrow_mut().take();
        drop(value);
        if !std::thread::panicking() {
            self.query
                .pair(&self.owner.lease, ProviderResources::default());
        }
    }
}
impl<Q: QueryProvider, S, P: SeriesSelection> Drop for ObservedSeries<'_, Q, S, P> {
    fn drop(&mut self) {
        drop(self.value.take());
        if !std::thread::panicking() {
            let (parent, resources) = self.parent.snapshot();
            self.query
                .triple(parent, resources, &self.lease, ProviderResources::default());
        }
    }
}
impl<Q: QueryProvider, S: Series, P: SeriesSelection, V: VectorCursor> Drop
    for ObservedVectorCursor<'_, '_, Q, S, P, V>
{
    fn drop(&mut self) {
        drop(self.value.take());
        if !std::thread::panicking() {
            self.parent
                .reconcile(&self.lease, ProviderResources::default());
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::testing::samples::{Sample, SampleValue};
    use crate::{
        base::accounting::{EngineAccounting, MemoryKind},
        storage::Provider,
    };
    use std::{cell::Cell, rc::Rc, sync::OnceLock};
    #[derive(Clone, Copy, Default)]
    struct Mode {
        lazy: bool,
        transfer_next: bool,
        transfer_drop: bool,
        fail_seek: bool,
        fail_next: bool,
        named: bool,
        pool: bool,
        span: SelectorSpan,
    }
    struct Source {
        held: RefCell<Vec<u8>>,
        mode: Mode,
    }
    struct SourceProvider(Mode);
    impl Provider for SourceProvider {
        type Query<'a> = Source;
        fn open(&self, _: TimeBounds, _: &Control) -> Result<Source, StorageError> {
            Ok(Source {
                held: RefCell::new(vec![]),
                mode: self.0,
            })
        }
    }
    struct Selection<'a> {
        query: &'a Source,
        returned: bool,
        pool: Rc<Pool>,
    }
    struct Pool {
        held: RefCell<Vec<u8>>,
        closed: Cell<bool>,
        calls: Cell<usize>,
        closes: Cell<usize>,
    }
    struct Handle<'a> {
        query: &'a Source,
        metadata: OnceLock<Vec<u8>>,
        pool: Rc<Pool>,
        held: Vec<u8>,
    }
    struct Cursor<'a> {
        query: &'a Source,
        held: Vec<u8>,
        returned: bool,
        samples: [Sample; 1],
    }
    impl QueryProvider for Source {
        type Selection<'a> = Selection<'a>;
        fn resources(&self) -> ProviderResources {
            ProviderResources {
                held_bytes: self.held.borrow().capacity() as u64,
                ..ProviderResources::default()
            }
        }
        fn select(
            &self,
            _: SelectionRequest<'_>,
            _: &Control,
        ) -> Result<Self::Selection<'_>, StorageError> {
            Ok(Selection {
                query: self,
                returned: false,
                pool: Rc::new(Pool {
                    held: RefCell::new(if self.mode.pool { vec![0; 16] } else { vec![] }),
                    closed: Cell::new(false),
                    calls: Cell::new(0),
                    closes: Cell::new(0),
                }),
            })
        }
    }
    impl<'a> SeriesSelection for Selection<'a> {
        type Owner = crate::storage::TrackResources;
        type Series = Handle<'a>;
        fn resources(&self) -> ProviderResources {
            assert!(!self.pool.closed.get());
            self.pool.calls.set(self.pool.calls.get() + 1);
            ProviderResources {
                held_bytes: self.pool.held.borrow().capacity() as u64,
                ..ProviderResources::default()
            }
        }
        fn next(&mut self, _: &Control) -> Result<Option<Self::Series>, StorageError> {
            if self.returned {
                return Ok(None);
            }
            self.returned = true;
            Ok(Some(Handle {
                query: self.query,
                metadata: OnceLock::new(),
                pool: self.pool.clone(),
                held: std::mem::take(&mut *self.pool.held.borrow_mut()),
            }))
        }
    }
    impl Series for Handle<'_> {
        type Owner = crate::storage::TrackResources;
        type Vector<'a>
            = Cursor<'a>
        where
            Self: 'a;
        fn label_count(&self) -> usize {
            if self.query.mode.lazy {
                self.metadata.get_or_init(|| vec![0; 37]);
            }
            usize::from(self.query.mode.named)
        }
        fn label(&self, _: usize) -> LabelRef<'_> {
            assert!(self.query.mode.named);
            LabelRef {
                name: b"__name__",
                value: b"m",
            }
        }
        fn resources(&self) -> ProviderResources {
            ProviderResources {
                held_bytes: (self.metadata.get().map_or(0, |v| v.capacity()) + self.held.capacity())
                    as u64,
                ..ProviderResources::default()
            }
        }
        fn native_selector_span(&self) -> SelectorSpan {
            self.query.mode.span
        }
        fn vector_cursor(
            &self,
            _: TimeBounds,
            _: &Control,
        ) -> Result<Self::Vector<'_>, StorageError> {
            Ok(Cursor {
                query: self.query,
                held: vec![0; 16],
                returned: false,
                samples: [Sample {
                    time_ms: 0,
                    start_time_ms: 0,
                    value: SampleValue::Float(1.0),
                }],
            })
        }
    }
    impl Drop for Selection<'_> {
        fn drop(&mut self) {
            assert!(!self.pool.closed.replace(true));
            self.pool.closes.set(self.pool.closes.get() + 1);
            *self.pool.held.borrow_mut() = vec![];
        }
    }
    impl Drop for Handle<'_> {
        fn drop(&mut self) {
            if !self.pool.closed.get() {
                *self.pool.held.borrow_mut() = std::mem::take(&mut self.held);
            }
        }
    }
    impl Cursor<'_> {
        fn transfer(&mut self) {
            if !self.held.is_empty() {
                *self.query.held.borrow_mut() = std::mem::take(&mut self.held);
            }
        }
    }
    impl VectorCursor for Cursor<'_> {
        type Owner = crate::storage::TrackResources;
        fn resources(&self) -> ProviderResources {
            ProviderResources {
                held_bytes: self.held.capacity() as u64,
                ..ProviderResources::default()
            }
        }
        fn next(&mut self, _: i64, _: &Control) -> Result<CursorNext<'_>, StorageError> {
            if self.query.mode.transfer_next {
                self.transfer();
            }
            if self.query.mode.fail_next {
                return Err(StorageError::Provider(vec![2].into()));
            }
            if self.returned {
                self.query.held.borrow_mut().resize(128, 0);
                return Ok(CursorNext::End);
            }
            self.returned = true;
            Ok(CursorNext::Point(crate::model::point::Point {
                sample: self.samples[0].as_ref(),
                rollup_interval_s: 0,
            }))
        }
        fn release(&mut self, _: i64, _: &Control) -> Result<(), StorageError> {
            if self.query.mode.fail_seek {
                self.query.held.borrow_mut().resize(128, 0);
                return Err(StorageError::Provider(vec![1].into()));
            }
            Ok(())
        }
        fn window(&mut self, _: i64, _: &Control) -> Result<(), StorageError> {
            Ok(())
        }
        fn window_next(&mut self, _: i64, _: &Control) -> Result<CursorNext<'_>, StorageError> {
            Ok(CursorNext::End)
        }
    }
    impl Drop for Cursor<'_> {
        fn drop(&mut self) {
            if self.query.mode.transfer_drop {
                self.transfer();
            }
        }
    }
    fn held(account: &QueryAccounting) -> u64 {
        account.snapshot().memory[MemoryKind::ProviderHeld as usize].current
    }

    #[test]
    fn observed_owner_policies_keep_real_cursor_charges_and_drop_transfers() {
        fn self_selection<T: SeriesSelection<Owner = SelfAccounting>>() {}
        fn self_series<T: Series<Owner = SelfAccounting>>() {}
        fn self_cursor<T: VectorCursor<Owner = SelfAccounting>>() {}
        self_selection::<ObservedSelection<'static, ObservedQuery<Source>, Selection<'static>>>();
        self_series::<
            ObservedSeries<'static, ObservedQuery<Source>, Handle<'static>, Selection<'static>>,
        >();
        type TestCursor<'a> = ObservedVectorCursor<
            'a,
            'static,
            ObservedQuery<Source>,
            Handle<'static>,
            Selection<'static>,
            Cursor<'a>,
        >;
        self_cursor::<TestCursor<'static>>();
        assert_eq!(std::mem::size_of::<SelfAccounting>(), 0);
        assert_eq!(
            std::mem::size_of::<TrackResources>(),
            std::mem::size_of::<ResourceLease>()
        );
        assert_eq!(
            std::mem::size_of::<ResourceOwner<TestCursor<'static>, TrackResources>>()
                - std::mem::size_of::<ResourceOwner<TestCursor<'static>, SelfAccounting>>(),
            std::mem::size_of::<ResourceLease>()
        );

        for transfer_drop in [false, true] {
            let engine = EngineAccounting::default();
            let account = engine.query();
            let control = Control::default();
            let bounds = TimeBounds {
                start_ms: 0,
                end_ms: 0,
            };
            let raw = SourceProvider(Mode {
                transfer_drop,
                ..Mode::default()
            })
            .open(bounds, &control)
            .unwrap();
            let query = ObservedQuery::new(raw, &account);
            let mut selection = query
                .select(
                    SelectionRequest {
                        matchers: &[],
                        bounds,
                        hints: SelectionHints::default(),
                        accounting: Some(&account),
                    },
                    &control,
                )
                .unwrap();
            let series = selection.next(&control).unwrap().unwrap();
            let reader =
                crate::eval::series::open_cursor(&series, bounds, &control, &account).unwrap();
            assert_eq!(held(&account), 16);
            drop(reader);
            assert_eq!(held(&account), if transfer_drop { 16 } else { 0 });
            drop((series, selection));
            drop(query);
            account.snapshot().assert_memory_released();
            drop(account);
            engine.snapshot().assert_memory_released();
        }
    }

    struct ResourceProbe<'a>(&'a Cell<Option<&'a dyn Fn()>>);
    impl QueryProvider for ResourceProbe<'_> {
        type Selection<'a>
            = crate::testing::test_storage::FixtureSelection<'a>
        where
            Self: 'a;
        fn resources(&self) -> ProviderResources {
            if let Some(probe) = self.0.get() {
                probe();
            }
            ProviderResources::default()
        }
        fn select(
            &self,
            _: SelectionRequest<'_>,
            _: &Control,
        ) -> Result<Self::Selection<'_>, StorageError> {
            Err(StorageError::Invalid("injected selection failure"))
        }
    }
    #[test]
    fn provider_resource_callbacks_run_without_accounting_borrows() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let hook = Cell::new(None);
        let calls = Cell::new(0);
        let query = ObservedQuery::new(ResourceProbe(&hook), &account);
        let probe = || {
            assert!(query.lease.try_borrow_mut().is_ok());
            calls.set(calls.get() + 1);
        };
        hook.set(Some(&probe));
        let a = RefCell::new(ResourceLease::new(&account, ProviderResources::default()));
        let b = RefCell::new(ResourceLease::new(&account, ProviderResources::default()));
        let c = RefCell::new(ResourceLease::new(&account, ProviderResources::default()));
        query.pair(&a, ProviderResources::default());
        query.triple(
            &a,
            ProviderResources::default(),
            &b,
            ProviderResources::default(),
        );
        query.four(
            (&a, ProviderResources::default()),
            (&b, ProviderResources::default()),
            (&c, ProviderResources::default()),
        );
        let control = Control::default();
        assert!(matches!(
            query.select(
                SelectionRequest {
                    accounting: None,
                    matchers: &[],
                    bounds: TimeBounds {
                        start_ms: 0,
                        end_ms: 0
                    },
                    hints: Default::default(),
                },
                &control,
            ),
            Err(StorageError::Invalid("injected selection failure"))
        ));
        assert_eq!(calls.get(), 4);
        hook.set(None);
    }
    #[test]
    fn selection_pool_transfers_and_release_with_live_descendants_keep_owner_timing() {
        for close_first in [false, true] {
            let engine = EngineAccounting::default();
            let account = engine.query();
            let query = ObservedQuery::new(
                Source {
                    held: RefCell::new(vec![]),
                    mode: Mode {
                        pool: true,
                        ..Mode::default()
                    },
                },
                &account,
            );
            let control = Control::default();
            let bounds = TimeBounds {
                start_ms: 0,
                end_ms: 0,
            };
            let mut selection = query
                .select(
                    SelectionRequest {
                        accounting: None,
                        matchers: &[],
                        bounds,
                        hints: Default::default(),
                    },
                    &control,
                )
                .unwrap();
            let wrapper =
                size_of::<crate::base::shared::Allocation<SelectionOwner<Selection<'_>>>>() as u64;
            assert_eq!(
                account.snapshot().memory[MemoryKind::Workspace as usize].current,
                wrapper
            );
            assert_eq!(held(&account), 16);
            let series = selection.next(&control).unwrap().unwrap();
            let pool = series.value.as_ref().unwrap().pool.clone();
            assert_eq!(held(&account), 16);
            if close_first {
                let cursor = series.vector_cursor(bounds, &control).unwrap();
                assert_eq!(held(&account), 32);
                drop(selection);
                assert_eq!(pool.closes.get(), 1);
                assert_eq!(
                    account.snapshot().memory[MemoryKind::Workspace as usize].current,
                    wrapper
                );
                let calls = pool.calls.get();
                // A cursor operation after the selection closed asks the closed pool nothing.
                assert_eq!(cursor.resources(), ProviderResources::default());
                drop(cursor);
                drop(series);
                assert_eq!(pool.calls.get(), calls);
            } else {
                drop(series);
                assert_eq!(pool.held.borrow().capacity(), 16);
                assert_eq!(held(&account), 16);
                assert_eq!(
                    account.snapshot().memory[MemoryKind::ProviderHeld as usize].peak,
                    16
                );
                assert!(selection.next(&control).unwrap().is_none());
                drop(selection);
            }
            assert_eq!(pool.closes.get(), 1);
            assert_eq!(held(&account), 0);
            let memory = account.snapshot().memory[MemoryKind::Workspace as usize];
            assert_eq!(memory.current, 0);
            assert_eq!(memory.acquired, wrapper);
            assert_eq!(memory.released, wrapper);
            drop(query);
            assert_eq!(held(&account), 0);
        }
    }
    #[test]
    fn lazy_metadata_and_callback_or_release_transfers_are_one_observation() {
        for mode in [
            Mode {
                transfer_next: true,
                ..Mode::default()
            },
            Mode {
                transfer_drop: true,
                ..Mode::default()
            },
            Mode {
                transfer_next: true,
                fail_next: true,
                ..Mode::default()
            },
            Mode {
                lazy: true,
                transfer_drop: true,
                ..Mode::default()
            },
        ] {
            let engine = EngineAccounting::default();
            let account = engine.query();
            let control = Control::default();
            let query = ObservedQuery::new(
                Source {
                    held: RefCell::new(vec![]),
                    mode,
                },
                &account,
            );
            let mut selection = query
                .select(
                    SelectionRequest {
                        accounting: None,
                        matchers: &[],
                        hints: Default::default(),
                        bounds: TimeBounds {
                            start_ms: 0,
                            end_ms: 0,
                        },
                    },
                    &control,
                )
                .unwrap();
            let series = selection.next(&control).unwrap().unwrap();
            series.label_count();
            let metadata = if mode.lazy { 37 } else { 0 };
            assert_eq!(held(&account), metadata);
            let mut cursor = series
                .vector_cursor(
                    TimeBounds {
                        start_ms: 0,
                        end_ms: 0,
                    },
                    &control,
                )
                .unwrap();
            assert_eq!(held(&account), metadata + 16);
            if mode.transfer_next {
                let result = cursor.next(0, &control).map(|_| ());
                assert_eq!(result.is_err(), mode.fail_next);
                assert_eq!(held(&account), metadata + 16);
            }
            drop(cursor);
            assert_eq!(held(&account), metadata + 16);
            assert_eq!(
                account.snapshot().memory[MemoryKind::ProviderHeld as usize].peak,
                metadata + 16
            );
            drop(series);
            assert_eq!(held(&account), 16);
            drop(selection);
            drop(query);
            assert_eq!(held(&account), 0);
        }
    }
    #[test]
    fn seek_error_and_eof_publish_query_growth_before_cleanup() {
        for fail_seek in [false, true] {
            let engine = EngineAccounting::default();
            let account = engine.query();
            let control = Control::default();
            let query = ObservedQuery::new(
                Source {
                    held: RefCell::new(vec![]),
                    mode: Mode {
                        fail_seek,
                        ..Mode::default()
                    },
                },
                &account,
            );
            let mut selection = query
                .select(
                    SelectionRequest {
                        accounting: None,
                        matchers: &[],
                        hints: Default::default(),
                        bounds: TimeBounds {
                            start_ms: 0,
                            end_ms: 0,
                        },
                    },
                    &control,
                )
                .unwrap();
            let series = selection.next(&control).unwrap().unwrap();
            let mut cursor = series
                .vector_cursor(
                    TimeBounds {
                        start_ms: 0,
                        end_ms: 0,
                    },
                    &control,
                )
                .unwrap();
            if fail_seek {
                assert!(cursor.release(0, &control).is_err());
            } else {
                assert!(matches!(
                    cursor.next(0, &control).unwrap(),
                    CursorNext::Point(_)
                ));
                assert!(matches!(cursor.next(0, &control).unwrap(), CursorNext::End));
            }
            // The readers publish a cursor's resources when they synchronise, before cleanup.
            assert_eq!(cursor.resources(), ProviderResources::default());
            assert_eq!(held(&account), 144);
            drop(cursor);
            assert_eq!(held(&account), 128);
            drop(series);
            drop(selection);
            drop(query);
            assert_eq!(held(&account), 0);
        }
    }

    fn select_all<'a, Q: QueryProvider>(
        query: &'a ObservedQuery<Q>,
        bounds: TimeBounds,
        control: &Control,
    ) -> <ObservedQuery<Q> as QueryProvider>::Selection<'a> {
        query
            .select(
                SelectionRequest {
                    accounting: None,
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
        let account = EngineAccounting::default().query();
        let control = Control::default();
        let wide = TimeBounds {
            start_ms: 1000,
            end_ms: 9000,
        };
        let query = ObservedQuery::new(provider.open(wide, &control).unwrap(), &account);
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
        account.snapshot().assert_memory_released();
    }

    #[test]
    fn a_record_wider_than_the_lookback_is_served_before_the_range() {
        let control = Control::default();
        let account = EngineAccounting::default().query();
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
            let source = SourceProvider(Mode {
                span,
                ..Mode::default()
            })
            .open(
                TimeBounds {
                    start_ms: 0,
                    end_ms: 5,
                },
                &control,
            )
            .unwrap();
            let query = ObservedQuery::new(source, &account);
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
        account.snapshot().assert_memory_released();
    }
}
