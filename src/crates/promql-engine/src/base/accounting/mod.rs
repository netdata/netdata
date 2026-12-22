// SPDX-License-Identifier: GPL-3.0-or-later
//! Observations remain active without admitting, throttling or limiting queries.
#[cfg(feature = "qualification")]
pub(crate) mod footprint;
use crate::base::shared::Strong;
use crate::base::statistics::{PHASES, Phase, Samples, Statistics, Timings};
use std::{
    borrow::Borrow,
    hash::{Hash, Hasher},
    ops::{Deref, DerefMut, Range, RangeBounds},
    sync::{
        Mutex, MutexGuard,
        atomic::{AtomicBool, AtomicU64, Ordering},
    },
    time::{Duration, Instant},
};

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
#[repr(usize)]
pub enum MemoryKind {
    Compiled,
    Workspace,
    Result,
    ProviderHeld,
    BorrowedView,
    RegexEstimate,
    SharedCacheReference,
    /// Engine/query ledgers and explicitly engine-owned cancellation allocations.
    Accounting,
}
pub const MEMORY_KINDS: usize = 8;

#[derive(Clone, Copy, Debug, Default, Eq, PartialEq)]
pub struct MemoryObservation {
    pub current: u64,
    pub peak: u64,
    pub acquired: u64,
    pub released: u64,
    pub overflowed: bool,
}

fn add(value: &mut u64, amount: u64, overflowed: &mut bool) {
    match value.checked_add(amount) {
        Some(next) => *value = next,
        None => {
            *value = u64::MAX;
            *overflowed = true;
        }
    }
}
/// Add to a figure that several threads change. Returns the new value, or `None` when the figure
/// overflowed and stays at the maximum.
fn add_shared(figure: &AtomicU64, amount: u64, order: Ordering) -> Option<u64> {
    let next = figure.fetch_add(amount, order).checked_add(amount);
    if next.is_none() {
        figure.store(u64::MAX, order);
    }
    next
}
fn subtract_shared(figure: &AtomicU64, amount: u64) {
    if figure.fetch_sub(amount, Ordering::Relaxed) < amount {
        figure.store(0, Ordering::Relaxed);
    }
}
fn raise_peak(peak: &AtomicU64, current: u64) {
    // Most changes stay below the peak, and a load costs less than an atomic maximum.
    if current > peak.load(Ordering::Relaxed) {
        peak.fetch_max(current, Ordering::Relaxed);
    }
}

/// The memory of one kind; the released bytes are the acquired ones less the current ones.
/// Every change updates the query's and the engine's figures before it returns, so both peaks are
/// exact.
#[derive(Debug, Default)]
struct MemoryFigures {
    current: AtomicU64,
    peak: AtomicU64,
    acquired: AtomicU64,
    overflowed: AtomicBool,
}
impl MemoryFigures {
    /// A transfer between owners is one change of `current`: no peak and no snapshot sees a part of it.
    fn change(&self, released: u64, acquired: u64) {
        // `current` never exceeds `acquired`, so `acquired` is the first figure that overflows. The
        // change of `current` publishes it: no snapshot sees more current than acquired bytes.
        if acquired != 0 && add_shared(&self.acquired, acquired, Ordering::Relaxed).is_none() {
            self.overflowed.store(true, Ordering::Relaxed);
        }
        if acquired > released {
            let current = add_shared(&self.current, acquired - released, Ordering::Release);
            raise_peak(&self.peak, current.unwrap_or(u64::MAX));
        } else if released > acquired {
            subtract_shared(&self.current, released - acquired);
        }
    }
    fn snapshot(&self) -> MemoryObservation {
        let current = self.current.load(Ordering::Acquire);
        let acquired = self.acquired.load(Ordering::Relaxed);
        MemoryObservation {
            current,
            // Another thread can be between its change of `current` and the one of `peak`.
            peak: self.peak.load(Ordering::Relaxed).max(current),
            acquired,
            released: acquired.saturating_sub(current),
            overflowed: self.overflowed.load(Ordering::Relaxed),
        }
    }
}
#[derive(Debug, Default)]
struct MemoryLedger([MemoryFigures; MEMORY_KINDS]);
impl MemoryLedger {
    fn resize(&self, kind: MemoryKind, previous: u64, next: u64) {
        self.0[kind as usize].change(previous.saturating_sub(next), next.saturating_sub(previous));
    }
    fn snapshot(&self) -> [MemoryObservation; MEMORY_KINDS] {
        std::array::from_fn(|kind| self.0[kind].snapshot())
    }
}

/// Counts scoped aliases, independently of physical allocation bytes.
#[derive(Clone, Copy, Debug, Default, Eq, PartialEq)]
pub struct ReferenceObservation {
    pub current: u64,
    pub peak: u64,
    pub acquired: u64,
    pub released: u64,
    pub overflowed: bool,
}
impl ReferenceObservation {
    fn acquire(&mut self) {
        add(&mut self.current, 1, &mut self.overflowed);
        add(&mut self.acquired, 1, &mut self.overflowed);
        self.peak = self.peak.max(self.current);
    }
    fn release(&mut self) {
        self.current = self.current.saturating_sub(1);
        add(&mut self.released, 1, &mut self.overflowed);
    }
}
#[derive(Clone, Copy, Debug, Default, Eq, PartialEq)]
pub struct CancellationReferences {
    /// Engine-held guard aliases of tokens created by any engine.
    pub engine_owned: ReferenceObservation,
    /// Engine-held guard aliases of caller/default tokens.
    pub external: ReferenceObservation,
}

impl CancellationReferences {
    fn entry(&mut self, engine_owned: bool) -> &mut ReferenceObservation {
        if engine_owned {
            &mut self.engine_owned
        } else {
            &mut self.external
        }
    }
}

#[derive(Clone, Debug, Default, Eq, PartialEq)]
pub struct QueryObservations {
    pub statistics: Statistics,
    pub memory: [MemoryObservation; MEMORY_KINDS],
    pub cancellation_references: CancellationReferences,
    pub provider_calls: u64,
    /// Samples delivered by accepted provider operations, including replayed points.
    pub samples_fetched: u64,
    pub work: u64,
    pub output_samples: u64,
    pub elapsed: Duration,
    pub counter_overflowed: bool,
}
#[derive(Clone, Debug, Default, Eq, PartialEq)]
pub struct EngineObservations {
    pub memory: [MemoryObservation; MEMORY_KINDS],
    pub cancellation_references: CancellationReferences,
    pub active_executions: u64,
    pub peak_executions: u64,
    pub completed_executions: u64,
    pub elapsed: Duration,
    pub counter_overflowed: bool,
}
/// The figures of an engine that change too rarely to need atomics.
#[derive(Debug, Default)]
struct EngineCounters {
    cancellation_references: CancellationReferences,
    active_executions: u64,
    peak_executions: u64,
    completed_executions: u64,
    elapsed: Duration,
    counter_overflowed: bool,
}
/// The figures of a query that change too rarely to need atomics.
#[derive(Debug, Default)]
struct QueryCounters {
    timings: Timings,
    total_queryable_samples: u64,
    samples_read: u64,
    cancellation_references: CancellationReferences,
    provider_calls: u64,
    samples_fetched: u64,
    output_samples: u64,
    elapsed: Duration,
    counter_overflowed: bool,
}
fn lock<T>(mutex: &Mutex<T>) -> MutexGuard<'_, T> {
    mutex.lock().unwrap_or_else(|error| error.into_inner())
}
#[derive(Debug, Default)]
struct EngineState {
    memory: MemoryLedger,
    counters: Mutex<EngineCounters>,
}
#[derive(Clone, Debug)]
pub struct EngineAccounting(
    Strong<EngineState>,
    #[cfg(feature = "qualification")] pub(crate) Option<std::sync::Arc<footprint::Footprint>>,
);
impl Default for EngineAccounting {
    fn default() -> Self {
        let state = EngineState::default();
        // The terminal root cannot retain a lease to itself.
        state
            .memory
            .resize(MemoryKind::Accounting, 0, Self::allocation_bytes());
        Self(
            Strong::new_in(state, None),
            #[cfg(feature = "qualification")]
            None,
        )
    }
}
impl EngineAccounting {
    #[cfg(feature = "qualification")]
    pub(crate) fn observed(&self, observer: std::sync::Arc<footprint::Footprint>) -> Self {
        Self(self.0.clone(), Some(observer))
    }
    pub(crate) fn allocation_bytes() -> u64 {
        Strong::<EngineState>::allocation_bytes()
    }
    /// While other threads change figures, a snapshot can combine figures of different moments.
    pub fn snapshot(&self) -> EngineObservations {
        let counters = lock(&self.0.counters);
        EngineObservations {
            memory: self.0.memory.snapshot(),
            cancellation_references: counters.cancellation_references,
            active_executions: counters.active_executions,
            peak_executions: counters.peak_executions,
            completed_executions: counters.completed_executions,
            elapsed: counters.elapsed,
            counter_overflowed: counters.counter_overflowed,
        }
    }
    pub fn query(&self) -> QueryAccounting {
        let memory = MemoryLedger::default();
        memory.resize(
            MemoryKind::Accounting,
            0,
            QueryAccounting::allocation_bytes(),
        );
        QueryAccounting(Strong::new_for_engine(
            QueryState {
                engine: self.clone(),
                memory,
                counters: Mutex::default(),
                current_samples: AtomicU64::new(0),
                peak_samples: AtomicU64::new(0),
                work: AtomicU64::new(0),
                reads_unused: AtomicBool::new(false),
                timers: Mutex::new([TimerState::default(); PHASES]),
            },
            self,
        ))
    }
    pub(crate) fn hold_accounting(&self, bytes: u64) -> EngineLease {
        let mut lease = EngineLease {
            engine: self.clone(),
            bytes: 0,
        };
        lease.resize(bytes);
        lease
    }
}
#[derive(Debug)]
struct QueryState {
    engine: EngineAccounting,
    memory: MemoryLedger,
    counters: Mutex<QueryCounters>,
    current_samples: AtomicU64,
    peak_samples: AtomicU64,
    work: AtomicU64,
    reads_unused: AtomicBool,
    timers: Mutex<[TimerState; PHASES]>,
}
#[derive(Clone, Copy, Debug, Default)]
struct TimerState {
    start: Option<Instant>,
    active: u64,
}
#[derive(Clone, Debug)]
pub struct QueryAccounting(Strong<QueryState>);
impl QueryAccounting {
    #[cfg(feature = "qualification")]
    pub(crate) fn qualification_match(&self, site: usize, handle: *const std::ffi::c_void) {
        if let Some(observer) = &self.0.engine.1 {
            observer.matched(site, handle);
        }
    }
    pub(crate) fn allocation_bytes() -> u64 {
        Strong::<QueryState>::allocation_bytes()
    }
    pub(crate) fn same_query(&self, other: &Self) -> bool {
        self.0.same_allocation(&other.0)
    }
    /// While other threads change figures, a snapshot can combine figures of different moments.
    pub fn snapshot(&self) -> QueryObservations {
        // Keep the overflow flag stable while sampling the independently updated work count.
        let counters = lock(&self.0.counters);
        QueryObservations {
            statistics: Statistics {
                timings: counters.timings,
                samples: Samples {
                    total_queryable_samples: counters.total_queryable_samples,
                    samples_read: counters.samples_read,
                    peak_samples: self.0.peak_samples.load(Ordering::Relaxed),
                },
            },
            memory: self.0.memory.snapshot(),
            cancellation_references: counters.cancellation_references,
            provider_calls: counters.provider_calls,
            samples_fetched: counters.samples_fetched,
            work: self.0.work.load(Ordering::Relaxed),
            output_samples: counters.output_samples,
            elapsed: counters.elapsed,
            counter_overflowed: counters.counter_overflowed,
        }
    }
    pub(crate) fn phase(&self, phase: Phase) -> PhaseObservation {
        let mut timers = lock(&self.0.timers);
        let timer = &mut timers[phase as usize];
        if timer.active == 0 {
            timer.start = Some(Instant::now());
        }
        timer.active += 1;
        PhaseObservation {
            query: self.clone(),
            phase,
        }
    }
    /// Whether a subquery evaluates a step that no outer window holds. Go does not count the
    /// samples that such a step reads (query_stats.go MergeSamplesReadFromSubquery).
    pub(crate) fn reads_unused(&self) -> bool {
        self.0.reads_unused.load(Ordering::Relaxed)
    }
    /// While a row is open, call `Row::set_reads_unused` instead.
    pub(crate) fn set_reads_unused(&self, unused: bool) {
        self.0.reads_unused.store(unused, Ordering::Relaxed);
    }
    pub(crate) fn row_observations(&self, calls: u64, fetched: u64, read: u64, overflow: bool) {
        let read = if self.reads_unused() { 0 } else { read };
        if calls == 0 && fetched == 0 && read == 0 && !overflow {
            return;
        }
        let mut counters = lock(&self.0.counters);
        let mut overflow = overflow || counters.counter_overflowed;
        add(&mut counters.provider_calls, calls, &mut overflow);
        add(&mut counters.samples_fetched, fetched, &mut overflow);
        add(&mut counters.samples_read, read, &mut overflow);
        counters.counter_overflowed = overflow;
    }
    pub(crate) fn queryable_samples(&self, units: u64) {
        lock(&self.0.counters).total_queryable_samples = units;
    }
    pub(crate) fn statistics_overflow(&self) {
        lock(&self.0.counters).counter_overflowed = true;
    }
    pub(crate) fn resize_samples(&self, previous: u64, next: u64) {
        let current = &self.0.current_samples;
        if next > previous {
            let samples = add_shared(current, next - previous, Ordering::Relaxed);
            if samples.is_none() {
                self.statistics_overflow();
            }
            raise_peak(&self.0.peak_samples, samples.unwrap_or(u64::MAX));
        } else if next < previous {
            subtract_shared(current, previous - next);
        }
    }
    #[cfg(test)]
    pub(crate) fn current_samples(&self) -> u64 {
        self.0.current_samples.load(Ordering::Relaxed)
    }
    pub fn hold(&self, kind: MemoryKind, bytes: u64) -> MemoryLease {
        let mut lease = MemoryLease {
            query: self.clone(),
            kind,
            bytes: 0,
        };
        lease.resize(bytes);
        lease
    }
    pub fn execution(&self) -> ExecutionObservation {
        let mut engine = lock(&self.0.engine.0.counters);
        engine.active_executions += 1;
        engine.peak_executions = engine.peak_executions.max(engine.active_executions);
        ExecutionObservation {
            query: self.clone(),
            start: Instant::now(),
        }
    }
    pub(crate) fn compilation(&self) -> CompilationObservation {
        CompilationObservation {
            query: self.clone(),
            start: Instant::now(),
        }
    }
    pub fn provider_call(&self) {
        self.count(|s| &mut s.provider_calls, 1);
    }
    pub fn samples_fetched(&self, samples: usize) {
        self.count(|s| &mut s.samples_fetched, samples as u64);
    }
    #[cfg(test)]
    pub(crate) fn test_identity(&self) -> usize {
        (&*self.0 as *const QueryState) as usize
    }
    pub fn work(&self, amount: u64) {
        // `try_update` replaces `fetch_update` only from Rust 1.95; the workspace MSRV is 1.91.
        #[allow(deprecated)]
        if self
            .0
            .work
            .fetch_update(Ordering::Relaxed, Ordering::Relaxed, |value| {
                value.checked_add(amount)
            })
            .is_err()
        {
            // Work is monotonic; serialize saturation and its flag with snapshots.
            let mut counters = lock(&self.0.counters);
            self.0.work.store(u64::MAX, Ordering::Relaxed);
            counters.counter_overflowed = true;
        }
        #[cfg(test)]
        crate::testing::test_storage::work_observed(self, amount);
        #[cfg(test)]
        crate::testing::test_storage::units_observed(amount);
    }
    pub fn output(&self, amount: u64) {
        self.count(|s| &mut s.output_samples, amount);
    }
    fn count(&self, field: impl FnOnce(&mut QueryCounters) -> &mut u64, amount: u64) {
        let mut counters = lock(&self.0.counters);
        let mut overflowed = counters.counter_overflowed;
        add(field(&mut counters), amount, &mut overflowed);
        counters.counter_overflowed = overflowed;
    }
    pub(crate) fn hold_cancellation_reference(&self, engine_owned: bool) -> ReferenceLease {
        let lease = ReferenceLease {
            query: self.clone(),
            engine_owned,
        };
        let mut engine = lock(&self.0.engine.0.counters);
        let mut query = lock(&self.0.counters);
        engine.cancellation_references.entry(engine_owned).acquire();
        query.cancellation_references.entry(engine_owned).acquire();
        lease
    }
}

/// A child charge retains only its ancestor, never the allocation being charged.
#[derive(Debug)]
pub(crate) struct EngineLease {
    engine: EngineAccounting,
    bytes: u64,
}
impl EngineLease {
    fn resize(&mut self, bytes: u64) {
        if bytes == self.bytes {
            return;
        }
        self.engine
            .0
            .memory
            .resize(MemoryKind::Accounting, self.bytes, bytes);
        #[cfg(feature = "qualification")]
        if let Some(observer) = &self.engine.1 {
            observer.ledger([(MemoryKind::Accounting, self.bytes, bytes)]);
        }
        self.bytes = bytes;
    }
}
impl Drop for EngineLease {
    fn drop(&mut self) {
        self.resize(0);
    }
}
#[derive(Debug)]
pub(crate) enum SharedCharge {
    Query(MemoryLease),
    Engine(EngineLease),
}
impl SharedCharge {
    pub(crate) fn bytes(&self) -> u64 {
        match self {
            Self::Query(lease) => lease.bytes(),
            Self::Engine(lease) => lease.bytes,
        }
    }
    pub(crate) fn owns(&self, context: &AllocationContext) -> bool {
        matches!(self, Self::Query(lease) if context.owns(lease))
    }
    pub(crate) fn engine_owned(&self) -> bool {
        matches!(self, Self::Engine(_))
    }
}
impl From<MemoryLease> for SharedCharge {
    fn from(value: MemoryLease) -> Self {
        Self::Query(value)
    }
}

#[derive(Debug)]
pub(crate) struct ReferenceLease {
    query: QueryAccounting,
    engine_owned: bool,
}
impl Drop for ReferenceLease {
    fn drop(&mut self) {
        let mut engine = lock(&self.query.0.engine.0.counters);
        let mut query = lock(&self.query.0.counters);
        engine
            .cancellation_references
            .entry(self.engine_owned)
            .release();
        query
            .cancellation_references
            .entry(self.engine_owned)
            .release();
    }
}
#[derive(Debug)]
pub struct MemoryLease {
    query: QueryAccounting,
    kind: MemoryKind,
    bytes: u64,
}
#[derive(Clone, Debug)]
pub(crate) struct AllocationContext {
    query: QueryAccounting,
    kind: MemoryKind,
}
impl AllocationContext {
    pub(crate) fn accounting(&self) -> &QueryAccounting {
        &self.query
    }
    pub(crate) fn new(query: &QueryAccounting, kind: MemoryKind) -> Self {
        Self {
            query: query.clone(),
            kind,
        }
    }
    pub(crate) fn hold(&self, bytes: u64) -> MemoryLease {
        self.query.hold(self.kind, bytes)
    }
    pub(crate) fn owns(&self, lease: &MemoryLease) -> bool {
        self.kind == lease.kind && self.query.0.same_allocation(&lease.query.0)
    }
    pub(crate) fn with_kind(&self, kind: MemoryKind) -> Self {
        Self::new(&self.query, kind)
    }
}
pub(crate) struct MemoryTarget<'a> {
    account: &'a QueryAccounting,
    kind: MemoryKind,
    current: &'a mut u64,
    next: u64,
}
impl<'a> MemoryTarget<'a> {
    pub(crate) fn new(
        account: &'a QueryAccounting,
        kind: MemoryKind,
        current: &'a mut u64,
        next: u64,
    ) -> Self {
        Self {
            account,
            kind,
            current,
            next,
        }
    }
}

pub(crate) fn reconcile_memory<const N: usize>(mut targets: [MemoryTarget<'_>; N]) {
    if N == 0 {
        return;
    }
    let owner = targets[0].account;
    assert!(
        targets
            .iter()
            .all(|target| owner.0.same_allocation(&target.account.0)),
        "snapshot owners must share a query"
    );
    if targets.iter().all(|target| *target.current == target.next) {
        return;
    }
    #[cfg(feature = "qualification")]
    if let Some(observer) = &owner.0.engine.1 {
        observer.ledger(
            targets
                .iter()
                .map(|target| (target.kind, *target.current, target.next)),
        );
    }
    // Ownership transfer is one change of a kind, not overlapping allocations.
    let mut changes = [(0u64, 0u64); MEMORY_KINDS];
    for target in &mut targets {
        let (released, acquired) = &mut changes[target.kind as usize];
        *released = released.saturating_add(target.current.saturating_sub(target.next));
        *acquired = acquired.saturating_add(target.next.saturating_sub(*target.current));
        *target.current = target.next;
    }
    for (kind, (released, acquired)) in changes.into_iter().enumerate() {
        if released != 0 || acquired != 0 {
            owner.0.engine.0.memory.0[kind].change(released, acquired);
            owner.0.memory.0[kind].change(released, acquired);
        }
    }
}

pub(crate) fn resize_memory(
    account: &QueryAccounting,
    kind: MemoryKind,
    current: &mut u64,
    next: u64,
) {
    if next == *current {
        return;
    }
    account.0.engine.0.memory.resize(kind, *current, next);
    account.0.memory.resize(kind, *current, next);
    #[cfg(feature = "qualification")]
    if let Some(observer) = &account.0.engine.1 {
        observer.ledger([(kind, *current, next)]);
    }
    *current = next;
}

impl MemoryLease {
    #[cfg(feature = "qualification")]
    pub(crate) fn qualification_page(&self, key: usize, bytes: u64, acquire: bool) {
        if let Some(observer) = &self.query.0.engine.1 {
            observer.page(key, bytes, acquire);
        }
    }
    #[cfg(test)]
    pub(crate) fn reconcile<const N: usize>(targets: [(&mut Self, u64); N]) {
        reconcile_memory(targets.map(|(lease, next)| {
            let Self { query, kind, bytes } = lease;
            MemoryTarget::new(query, *kind, bytes, next)
        }));
    }
    pub fn resize(&mut self, next: u64) {
        let Self { query, kind, bytes } = self;
        resize_memory(query, *kind, bytes, next);
    }
    pub fn bytes(&self) -> u64 {
        self.bytes
    }
}
impl Drop for MemoryLease {
    fn drop(&mut self) {
        self.resize(0);
    }
}

#[derive(Debug)]
pub struct ExecutionObservation {
    query: QueryAccounting,
    start: Instant,
}
pub(crate) struct PhaseObservation {
    query: QueryAccounting,
    phase: Phase,
}
impl Drop for PhaseObservation {
    fn drop(&mut self) {
        let elapsed = {
            let mut timers = lock(&self.query.0.timers);
            let timer = &mut timers[self.phase as usize];
            timer.active -= 1;
            if timer.active != 0 {
                return;
            }
            timer.start.take().expect("active phase start").elapsed()
        };
        lock(&self.query.0.counters)
            .timings
            .add(self.phase, elapsed);
    }
}

pub(crate) struct CompilationObservation {
    query: QueryAccounting,
    start: Instant,
}
impl Drop for CompilationObservation {
    fn drop(&mut self) {
        let elapsed = self.start.elapsed();
        let mut query = lock(&self.query.0.counters);
        query.elapsed = query.elapsed.saturating_add(elapsed);
    }
}

impl ExecutionObservation {
    pub fn elapsed(&self) -> Duration {
        self.start.elapsed()
    }
}
impl Drop for ExecutionObservation {
    fn drop(&mut self) {
        let elapsed = self.start.elapsed();
        let mut engine = lock(&self.query.0.engine.0.counters);
        let mut query = lock(&self.query.0.counters);
        engine.active_executions -= 1;
        let mut overflowed = engine.counter_overflowed;
        add(&mut engine.completed_executions, 1, &mut overflowed);
        engine.counter_overflowed = overflowed;
        engine.elapsed = engine.elapsed.saturating_add(elapsed);
        query.elapsed = query.elapsed.saturating_add(elapsed);
    }
}

#[cfg(test)]
fn assert_released_memory(
    memory: &[MemoryObservation; MEMORY_KINDS],
    references: CancellationReferences,
    accounting_bytes: u64,
    workspace_bytes: u64,
) {
    for (kind, observed) in memory.iter().enumerate() {
        let expected = if kind == MemoryKind::Accounting as usize {
            accounting_bytes
        } else if kind == MemoryKind::Workspace as usize {
            workspace_bytes
        } else {
            0
        };
        assert_eq!(observed.current, expected, "memory category {kind}");
        assert!(!observed.overflowed, "memory category {kind}");
        assert_eq!(observed.acquired - observed.released, expected);
    }
    for observed in [references.engine_owned, references.external] {
        assert_eq!(observed.current, 0);
        assert_eq!(observed.acquired, observed.released);
        assert!(!observed.overflowed);
    }
}
#[cfg(test)]
impl QueryObservations {
    pub(crate) fn assert_memory_released(&self) {
        assert_released_memory(
            &self.memory,
            self.cancellation_references,
            QueryAccounting::allocation_bytes(),
            0,
        );
    }
    pub(crate) fn assert_retained_error_memory(&self, bytes: u64) {
        assert_released_memory(
            &self.memory,
            self.cancellation_references,
            QueryAccounting::allocation_bytes(),
            bytes,
        );
    }
}
#[cfg(test)]
impl EngineObservations {
    pub(crate) fn assert_memory_released(&self) {
        self.assert_memory_released_with_queries(0);
    }
    pub(crate) fn assert_memory_released_with_queries(&self, queries: u64) {
        assert_released_memory(
            &self.memory,
            self.cancellation_references,
            EngineAccounting::allocation_bytes() + queries * QueryAccounting::allocation_bytes(),
            0,
        );
    }
}

#[derive(Debug)]
struct BoxAllocation<T> {
    value: T,
    _lease: MemoryLease,
}

/// The allocation token lives inside the box so enum variants retain a thin pointer.
#[derive(Debug)]
pub(crate) struct AccountedBox<T>(Box<BoxAllocation<T>>);
impl<T> AccountedBox<T> {
    pub(crate) fn new(value: T, context: &AllocationContext) -> Self {
        let lease = context.hold(Self::allocation_bytes() as u64);
        Self(Box::new(BoxAllocation {
            value,
            _lease: lease,
        }))
    }
    pub(crate) fn allocation_bytes() -> usize {
        size_of::<BoxAllocation<T>>()
    }
    pub(crate) fn into_inner(self) -> T {
        self.0.value
    }
}
impl<T> Deref for AccountedBox<T> {
    type Target = T;
    fn deref(&self) -> &Self::Target {
        &self.0.value
    }
}
impl<T> DerefMut for AccountedBox<T> {
    fn deref_mut(&mut self) -> &mut Self::Target {
        &mut self.0.value
    }
}

/// Include both allocations in the observed peak while replacing a buffer.
#[derive(Debug)]
pub struct AccountedVec<T> {
    values: Vec<T>,
    lease: Option<MemoryLease>,
}
impl<T> AccountedVec<T> {
    pub fn new(query: &QueryAccounting, kind: MemoryKind) -> Self {
        // Acquire the sole owner before the empty vector to avoid needless unwind state.
        Self {
            lease: Some(query.hold(kind, 0)),
            values: Vec::new(),
        }
    }
    pub(crate) fn new_in(context: Option<&AllocationContext>) -> Self {
        Self {
            values: Vec::new(),
            lease: context.map(|context| context.hold(0)),
        }
    }
    pub(crate) fn with_capacity_in(capacity: usize, context: Option<&AllocationContext>) -> Self {
        let values = Vec::with_capacity(capacity);
        let bytes = values
            .capacity()
            .checked_mul(size_of::<T>())
            .expect("allocation size overflow");
        Self {
            values,
            lease: context.map(|context| context.hold(bytes as u64)),
        }
    }
    pub(crate) fn try_with_capacity_in(
        capacity: usize,
        context: Option<&AllocationContext>,
    ) -> Result<Self, std::collections::TryReserveError> {
        let mut values = Vec::new();
        values.try_reserve_exact(capacity)?;
        Ok(Self::from_vec_in(values, context))
    }
    /// Transfer an existing owned allocation without copying or losing its capacity charge.
    pub(crate) fn from_vec_in(values: Vec<T>, context: Option<&AllocationContext>) -> Self {
        let bytes = values
            .capacity()
            .checked_mul(size_of::<T>())
            .expect("allocation size overflow");
        Self {
            values,
            lease: context.map(|context| context.hold(bytes as u64)),
        }
    }
    pub(crate) fn context(&self) -> Option<AllocationContext> {
        self.lease
            .as_ref()
            .map(|lease| AllocationContext::new(&lease.query, lease.kind))
    }
    pub(crate) fn account_if_unobserved(&mut self, context: &AllocationContext) {
        if self.lease.is_none() {
            let bytes = self
                .values
                .capacity()
                .checked_mul(size_of::<T>())
                .expect("allocation size overflow");
            self.lease = Some(context.hold(bytes as u64));
        }
    }
    pub fn capacity(&self) -> usize {
        self.values.capacity()
    }
    pub fn reserve(&mut self, additional: usize) {
        self.reserve_with_capacity_hint::<false>(additional, usize::MAX);
    }
    fn reserve_with_capacity_hint<const HAS_HINT: bool>(
        &mut self,
        additional: usize,
        capacity_hint: usize,
    ) {
        let required = self
            .values
            .len()
            .checked_add(additional)
            .expect("allocation size overflow");
        if required <= self.values.capacity() {
            return;
        }
        let Some(previous) = &self.lease else {
            self.values.reserve(additional);
            return;
        };
        let capacity = required
            .max(self.values.capacity().saturating_mul(2))
            .max(4);
        let capacity = if HAS_HINT {
            capacity.min(capacity_hint).max(required)
        } else {
            capacity
        };
        let mut values = Vec::with_capacity(capacity);
        let bytes = values
            .capacity()
            .checked_mul(size_of::<T>())
            .expect("allocation size overflow");
        let lease = previous.query.hold(previous.kind, bytes as u64);
        values.append(&mut self.values);
        self.values = values;
        self.lease = Some(lease);
    }
    pub fn push(&mut self, value: T) {
        self.reserve(1);
        self.values.push(value);
    }
    pub(crate) fn try_push(&mut self, value: T) -> Result<(), std::collections::TryReserveError> {
        if self.values.len() == self.capacity() {
            let capacity = self.capacity().saturating_mul(2).max(4);
            let mut next = Self::try_with_capacity_in(capacity, self.context().as_ref())?;
            next.values.append(&mut self.values);
            *self = next;
        }
        self.values.push(value);
        Ok(())
    }
    pub(crate) fn push_with_capacity_hint(&mut self, value: T, capacity_hint: usize) {
        self.reserve_with_capacity_hint::<true>(1, capacity_hint);
        self.values.push(value);
    }
    pub fn pop(&mut self) -> Option<T> {
        self.values.pop()
    }
    pub fn clear(&mut self) {
        self.values.clear();
    }
    pub fn truncate(&mut self, len: usize) {
        self.values.truncate(len);
    }
    pub(crate) fn retain(&mut self, keep: impl FnMut(&T) -> bool) {
        self.values.retain(keep);
    }
    pub fn remove(&mut self, index: usize) -> T {
        self.values.remove(index)
    }
    #[cfg(test)]
    pub fn append(&mut self, other: &mut Self) {
        self.reserve(other.len());
        self.values.append(&mut other.values);
    }
    pub fn split_off(&mut self, at: usize) -> Self {
        assert!(at <= self.len(), "split index out of bounds");
        let mut result = Self::with_capacity_in(self.len() - at, self.context().as_ref());
        result.values.extend(self.values.drain(at..));
        result
    }
    pub fn drain<R: RangeBounds<usize>>(&mut self, range: R) -> std::vec::Drain<'_, T> {
        self.values.drain(range)
    }
    pub fn insert(&mut self, index: usize, value: T) {
        assert!(index <= self.values.len(), "insertion index out of bounds");
        self.reserve(1);
        self.values.insert(index, value);
    }
    pub fn resize(&mut self, len: usize, value: T)
    where
        T: Clone,
    {
        self.reserve(len.saturating_sub(self.values.len()));
        self.values.resize(len, value);
    }
    pub(crate) fn from_slice_in(values: &[T], context: Option<&AllocationContext>) -> Self
    where
        T: Clone,
    {
        let mut result = Self::with_capacity_in(values.len(), context);
        result.values.extend_from_slice(values);
        result
    }
    pub(crate) fn from_iter_in<I: IntoIterator<Item = T>>(
        values: I,
        context: Option<&AllocationContext>,
    ) -> Self {
        let values = values.into_iter();
        let mut result = Self::with_capacity_in(values.size_hint().0, context);
        result.extend(values);
        result
    }
    /// Entry points of the helper programs and unit tests hand plain vectors out.
    #[cfg(any(test, feature = "fixtures"))]
    pub(crate) fn into_unobserved(self) -> Vec<T> {
        assert!(
            self.lease.is_none(),
            "observed buffers must retain their owner"
        );
        self.values
    }
    pub(crate) fn transfer_to_dependency<R>(self, consumer: impl FnOnce(Vec<T>) -> R) -> R {
        let Self { values, lease } = self;
        // The dependency's separate estimate takes over at this ownership boundary.
        drop(lease);
        consumer(values)
    }
    pub fn extend_from_slice(&mut self, values: &[T])
    where
        T: Clone,
    {
        self.reserve(values.len());
        self.values.extend_from_slice(values);
    }
}
impl<T> Default for AccountedVec<T> {
    fn default() -> Self {
        Self::new_in(None)
    }
}
impl<T> From<Vec<T>> for AccountedVec<T> {
    fn from(values: Vec<T>) -> Self {
        Self {
            values,
            lease: None,
        }
    }
}
impl<T> Extend<T> for AccountedVec<T> {
    fn extend<I: IntoIterator<Item = T>>(&mut self, values: I) {
        let values = values.into_iter();
        self.reserve(values.size_hint().0);
        for value in values {
            self.push(value);
        }
    }
}
pub struct AccountedIntoIter<T> {
    values: std::vec::IntoIter<T>,
    _lease: Option<MemoryLease>,
}
impl<T> Iterator for AccountedIntoIter<T> {
    type Item = T;
    fn next(&mut self) -> Option<T> {
        self.values.next()
    }
    fn size_hint(&self) -> (usize, Option<usize>) {
        self.values.size_hint()
    }
}
impl<T> DoubleEndedIterator for AccountedIntoIter<T> {
    fn next_back(&mut self) -> Option<T> {
        self.values.next_back()
    }
}
impl<T> ExactSizeIterator for AccountedIntoIter<T> {}
impl<T> IntoIterator for AccountedVec<T> {
    type Item = T;
    type IntoIter = AccountedIntoIter<T>;
    fn into_iter(self) -> Self::IntoIter {
        AccountedIntoIter {
            values: self.values.into_iter(),
            _lease: self.lease,
        }
    }
}
impl<T: Copy> AccountedVec<T> {
    pub(crate) fn reserve_copy_with<E>(
        &mut self,
        additional: usize,
        mut poll: impl FnMut(usize) -> Result<(), E>,
    ) -> Result<(), E> {
        poll(1)?;
        let required = self
            .len()
            .checked_add(additional)
            .expect("allocation size overflow");
        if required > self.capacity() {
            let capacity = required.max(self.capacity().saturating_mul(2)).max(4);
            let mut replacement = Self::with_capacity_in(capacity, self.context().as_ref());
            // Keep the source and both charges until the complete replacement is ready.
            for chunk in self.values.chunks(1024) {
                poll(chunk.len())?;
                replacement.values.extend_from_slice(chunk);
            }
            poll(1)?;
            *self = replacement;
        }
        poll(1)
    }

    pub(crate) fn push_copy_with<E>(
        &mut self,
        value: T,
        mut poll: impl FnMut(usize) -> Result<(), E>,
    ) -> Result<(), E> {
        self.reserve_copy_with(1, &mut poll)?;
        self.values.push(value);
        poll(1)
    }

    pub(crate) fn copy_within_with<E>(
        &mut self,
        source: Range<usize>,
        destination: usize,
        mut poll: impl FnMut(usize) -> Result<(), E>,
    ) -> Result<(), E> {
        assert!(
            source.start <= source.end && source.end <= self.len(),
            "copy range out of bounds"
        );
        let length = source.end - source.start;
        assert!(
            destination <= self.len() && length <= self.len() - destination,
            "copy target out of bounds"
        );
        poll(1)?;
        if destination <= source.start {
            let mut copied = 0;
            while copied < length {
                let count = (length - copied).min(1024);
                poll(count)?;
                self.values.copy_within(
                    source.start + copied..source.start + copied + count,
                    destination + copied,
                );
                copied += count;
            }
        } else {
            let mut remaining = length;
            while remaining > 0 {
                let count = remaining.min(1024);
                let start = remaining - count;
                poll(count)?;
                self.values.copy_within(
                    source.start + start..source.start + remaining,
                    destination + start,
                );
                remaining = start;
            }
        }
        poll(1)
    }

    pub(crate) fn insert_copy_with<E>(
        &mut self,
        index: usize,
        value: T,
        mut poll: impl FnMut(usize) -> Result<(), E>,
    ) -> Result<(), E> {
        assert!(index <= self.len(), "insertion index out of bounds");
        self.reserve_copy_with(1, &mut poll)?;
        let length = self.len();
        self.values.push(value);
        self.copy_within_with(index..length, index + 1, &mut poll)?;
        self.values[index] = value;
        poll(1)
    }

    pub(crate) fn remove_copy_range_with<E>(
        &mut self,
        start: usize,
        length: usize,
        mut poll: impl FnMut(usize) -> Result<(), E>,
    ) -> Result<(), E> {
        assert!(
            start <= self.len() && length <= self.len() - start,
            "removal range out of bounds"
        );
        self.copy_within_with(start + length..self.len(), start, &mut poll)?;
        self.values.truncate(self.len() - length);
        poll(1)
    }

    pub(crate) fn resize_copy_with<E>(
        &mut self,
        length: usize,
        value: T,
        mut poll: impl FnMut(usize) -> Result<(), E>,
    ) -> Result<(), E> {
        self.reserve_copy_with(length.saturating_sub(self.len()), &mut poll)?;
        if length < self.len() {
            self.values.truncate(length);
        }
        while self.len() < length {
            let count = (length - self.len()).min(1024);
            poll(count)?;
            self.values.resize(self.len() + count, value);
        }
        poll(1)
    }
}
impl<T: Clone> Clone for AccountedVec<T> {
    fn clone(&self) -> Self {
        Self::from_slice_in(&self.values, self.context().as_ref())
    }
    fn clone_from(&mut self, source: &Self) {
        self.clear();
        self.extend_from_slice(&source.values);
    }
}
impl<'a, T> IntoIterator for &'a AccountedVec<T> {
    type Item = &'a T;
    type IntoIter = std::slice::Iter<'a, T>;
    fn into_iter(self) -> Self::IntoIter {
        self.values.iter()
    }
}
impl<'a, T> IntoIterator for &'a mut AccountedVec<T> {
    type Item = &'a mut T;
    type IntoIter = std::slice::IterMut<'a, T>;
    fn into_iter(self) -> Self::IntoIter {
        self.values.iter_mut()
    }
}
impl<T> Deref for AccountedVec<T> {
    type Target = [T];
    fn deref(&self) -> &Self::Target {
        &self.values
    }
}
impl<T> DerefMut for AccountedVec<T> {
    fn deref_mut(&mut self) -> &mut Self::Target {
        &mut self.values
    }
}
impl<T> AsRef<[T]> for AccountedVec<T> {
    fn as_ref(&self) -> &[T] {
        &self.values
    }
}
impl<T> Borrow<[T]> for AccountedVec<T> {
    fn borrow(&self) -> &[T] {
        &self.values
    }
}
impl<T: Hash> Hash for AccountedVec<T> {
    fn hash<H: Hasher>(&self, state: &mut H) {
        self.values.hash(state);
    }
}
impl<T: PartialEq, R: AsRef<[T]> + ?Sized> PartialEq<R> for AccountedVec<T> {
    fn eq(&self, other: &R) -> bool {
        self.values == other.as_ref()
    }
}
impl<T: Eq> Eq for AccountedVec<T> {}
impl std::fmt::Write for AccountedVec<u8> {
    fn write_str(&mut self, value: &str) -> std::fmt::Result {
        self.extend_from_slice(value.as_bytes());
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use std::sync::Arc;
    #[test]
    fn work_counter_preserves_exact_boundaries_and_other_observations() {
        for (start, amount, was_overflowed) in [
            (0, 0, false),
            (0, 7, false),
            (17, 0, false),
            (u64::MAX - 3, 3, false),
            (u64::MAX - 3, 4, false),
            (0, u64::MAX, false),
            (1, u64::MAX, false),
            (u64::MAX, 0, false),
            (u64::MAX, 1, false),
            (3, 7, true),
            (u64::MAX, 0, true),
        ] {
            let engine = EngineAccounting::default();
            let query = engine.query();
            query.work(start);
            if was_overflowed {
                query.statistics_overflow();
            }
            query.samples_fetched(3);
            query.output(2);
            let mut expected = query.snapshot();
            expected.work = start.saturating_add(amount);
            expected.counter_overflowed = was_overflowed || start.checked_add(amount).is_none();
            query.work(amount);
            assert_eq!(query.snapshot(), expected, "{start} + {amount}");
            query.snapshot().assert_memory_released();
            drop(query);
            engine.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn work_counter_concurrent_updates_preserve_snapshot_order() {
        let engine = EngineAccounting::default();
        let query = engine.query();
        std::thread::scope(|scope| {
            let mut handles = Vec::new();
            for _ in 0..4 {
                let query = query.clone();
                handles.push(scope.spawn(move || {
                    for _ in 0..2048 {
                        query.work(2);
                        query.samples_fetched(1);
                        query.output(1);
                    }
                }));
            }
            let mut previous = 0;
            while handles.iter().any(|handle| !handle.is_finished()) {
                let observed = query.snapshot();
                assert!(observed.work >= previous);
                assert!(observed.work >= observed.samples_fetched * 2);
                assert!(observed.samples_fetched >= observed.output_samples);
                assert!(!observed.counter_overflowed);
                previous = observed.work;
                std::thread::yield_now();
            }
            for handle in handles {
                handle.join().unwrap();
            }
        });
        let observed = query.snapshot();
        assert_eq!(
            (
                observed.work,
                observed.samples_fetched,
                observed.output_samples
            ),
            (16384, 8192, 8192)
        );
        observed.assert_memory_released();
        drop(query);
        engine.snapshot().assert_memory_released();
    }

    #[test]
    fn work_counter_overflow_snapshots_keep_the_flag_with_saturation() {
        let engine = EngineAccounting::default();
        for _ in 0..16 {
            let query = engine.query();
            query.work(u64::MAX - 3);
            let barrier = std::sync::Barrier::new(3);
            std::thread::scope(|scope| {
                let barrier = &barrier;
                let mut handles = Vec::new();
                for _ in 0..2 {
                    let query = query.clone();
                    handles.push(scope.spawn(move || {
                        barrier.wait();
                        for _ in 0..32 {
                            query.work(2);
                        }
                    }));
                }
                barrier.wait();
                while handles.iter().any(|handle| !handle.is_finished()) {
                    let observed = query.snapshot();
                    // An odd MAX is reachable only by overflow from this even starting count.
                    assert_eq!(observed.work == u64::MAX, observed.counter_overflowed);
                    std::thread::yield_now();
                }
                for handle in handles {
                    handle.join().unwrap();
                }
            });
            let observed = query.snapshot();
            assert_eq!(observed.work, u64::MAX);
            assert!(observed.counter_overflowed);
            observed.assert_memory_released();
            drop(query);
        }
        engine.snapshot().assert_memory_released();
    }

    #[test]
    fn work_counter_keeps_control_hooks_and_poison_recovery() {
        use crate::storage::{Control, Interrupted};
        let engine = EngineAccounting::default();
        let query = engine.query();
        let control = Control::default();
        crate::testing::test_storage::interrupt_after_work(&query, &control, 5, || {
            query.work(0);
            query.work(3);
            assert_eq!(control.check(), Ok(()));
            query.work(2);
            assert_eq!(control.check(), Err(Interrupted::Cancelled));
            assert_eq!(query.snapshot().work, 5);
        });
        let zero = Control::default();
        crate::testing::test_storage::interrupt_after_work(&query, &zero, 0, || {
            query.work(0);
            assert_eq!(zero.check(), Err(Interrupted::Cancelled));
        });
        assert!(
            std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
                let _guard = lock(&query.0.counters);
                panic!("synthetic work ledger poison");
            }))
            .is_err()
        );
        query.work(u64::MAX - 5);
        assert_eq!(query.snapshot().work, u64::MAX);
        assert!(!query.snapshot().counter_overflowed);
        query.work(0);
        assert!(!query.snapshot().counter_overflowed);
        query.work(1);
        assert!(query.snapshot().counter_overflowed);
        query.snapshot().assert_memory_released();
        drop(query);
        engine.snapshot().assert_memory_released();
    }

    #[test]
    fn fetched_counters_preserve_independent_saturation_and_other_observations() {
        let maximum = u64::MAX;
        for (fetched, overflowed, samples, next_fetched, next_overflowed) in [
            (0, false, 0, 0, false),
            (5, false, 3, 8, false),
            (maximum - 2, false, 2, maximum, false),
            (17, false, 1, 18, false),
            (maximum - 1, false, 1, maximum, false),
            (maximum, false, 1, maximum, true),
            (7, true, 2, 9, true),
            (maximum, false, 0, maximum, false),
            (0, false, usize::MAX, usize::MAX as u64, false),
        ] {
            let engine = EngineAccounting::default();
            let query = engine.query();
            {
                let mut observed = lock(&query.0.counters);
                observed.samples_fetched = fetched;
                observed.counter_overflowed = overflowed;
                observed.provider_calls = 11;
                observed.output_samples = 17;
                observed.samples_read = 19;
            }
            query.work(13);
            let mut expected = query.snapshot();
            expected.samples_fetched = next_fetched;
            expected.counter_overflowed = next_overflowed;
            query.samples_fetched(samples);
            assert_eq!(query.snapshot(), expected);
            query.snapshot().assert_memory_released();
            drop(query);
            engine.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn checked_growth_keeps_the_source_and_releases_interrupted_replacement() {
        let engine = EngineAccounting::default();
        let query = engine.query();
        let control = crate::storage::Control::default();
        let original: Vec<_> = (0..16_384u64).collect();
        let mut values = AccountedVec::from_slice_in(
            &original,
            Some(&AllocationContext::new(&query, MemoryKind::Workspace)),
        );
        let pointer = values.as_ptr();
        let before = query.snapshot().memory[MemoryKind::Workspace as usize];
        let result = crate::testing::test_storage::interrupt_during(&query, &control, || {
            values.reserve_copy_with(1, |units| {
                assert!(units <= 1024);
                control.check()?;
                query.work(units as u64);
                Ok::<_, crate::storage::Interrupted>(())
            })
        });
        assert_eq!(result, Err(crate::storage::Interrupted::Cancelled));
        assert_eq!(values.as_ptr(), pointer);
        assert_eq!(&values[..], &original);
        let after = query.snapshot().memory[MemoryKind::Workspace as usize];
        assert_eq!(after.current, before.current);
        assert!(after.peak >= 3 * before.current);
        assert_eq!(
            after.acquired - before.acquired,
            after.released - before.released
        );
        drop(values);
        query.snapshot().assert_memory_released();
        drop(query);
        engine.snapshot().assert_memory_released();
    }

    #[test]
    fn checked_overlapping_moves_preserve_values_across_chunk_boundaries() {
        let engine = EngineAccounting::default();
        let query = engine.query();
        let original: Vec<_> = (0..8193u64).collect();
        for distance in [1, 1023, 1024, 1025] {
            for (source, destination) in [
                (0..original.len() - distance, distance),
                (distance..original.len(), 0),
            ] {
                let mut values = AccountedVec::from_slice_in(
                    &original,
                    Some(&AllocationContext::new(&query, MemoryKind::Workspace)),
                );
                values
                    .copy_within_with(source.clone(), destination, |units| {
                        assert!(units <= 1024);
                        Ok::<_, std::convert::Infallible>(())
                    })
                    .unwrap();
                let mut expected = original.clone();
                expected[destination..destination + source.len()]
                    .copy_from_slice(&original[source]);
                assert_eq!(&values[..], &expected);
            }
        }
        query.snapshot().assert_memory_released();
        drop(query);
        engine.snapshot().assert_memory_released();
    }

    #[test]
    fn idle_roots_remain_observable_without_any_data_buffers() {
        let engine = EngineAccounting::default();
        let engine_bytes =
            std::alloc::Layout::new::<crate::base::shared::Allocation<EngineState>>().size() as u64;
        let query_bytes =
            std::alloc::Layout::new::<crate::base::shared::Allocation<QueryState>>().size() as u64;
        let current = |memory: [MemoryObservation; MEMORY_KINDS]| {
            memory.iter().map(|entry| entry.current).sum::<u64>()
        };
        assert_eq!(current(engine.snapshot().memory), engine_bytes);
        assert_eq!(
            engine.snapshot().memory[MemoryKind::Accounting as usize].current,
            engine_bytes
        );
        println!(
            "bookkeeping_layout engine={engine_bytes} query={query_bytes} shared_charge={} reference={} memory_kinds={MEMORY_KINDS}",
            size_of::<SharedCharge>(),
            size_of::<ReferenceObservation>()
        );
        let query = engine.query();
        assert_eq!(current(query.snapshot().memory), query_bytes);
        assert_eq!(
            current(engine.snapshot().memory),
            engine_bytes + query_bytes
        );
        let alias = query.clone();
        drop(query);
        assert_eq!(
            current(engine.snapshot().memory),
            engine_bytes + query_bytes
        );
        drop(alias);
        assert_eq!(current(engine.snapshot().memory), engine_bytes);
        engine.snapshot().assert_memory_released();
    }
    #[test]
    fn empty_owners_retain_one_query_root_and_do_not_reacquire_on_clone() {
        let engine = EngineAccounting::default();
        let query = engine.query();
        let baseline = engine.snapshot();
        let engine_alias = engine.clone();
        let query_alias = query.clone();
        assert_eq!(engine.snapshot(), baseline);
        let lease = query.hold(MemoryKind::Result, 0);
        let buffer = AccountedVec::<u64>::new(&query, MemoryKind::Result);
        drop((engine, query, query_alias));
        engine_alias
            .snapshot()
            .assert_memory_released_with_queries(1);
        drop(lease);
        engine_alias
            .snapshot()
            .assert_memory_released_with_queries(1);
        drop(buffer);
        engine_alias.snapshot().assert_memory_released();
    }
    #[test]
    fn unchanged_resource_batches_preserve_complete_observations() {
        fn check<const N: usize>(bytes: u64, saturated: bool) {
            let engine = EngineAccounting::default();
            let query = engine.query();
            let mut leases: [MemoryLease; N] = std::array::from_fn(|index| {
                query.hold(
                    if index % 2 == 0 {
                        MemoryKind::ProviderHeld
                    } else {
                        MemoryKind::SharedCacheReference
                    },
                    bytes,
                )
            });
            if saturated {
                for kind in [MemoryKind::ProviderHeld, MemoryKind::SharedCacheReference] {
                    for ledger in [&engine.0.memory, &query.0.memory] {
                        ledger.0[kind as usize].change(0, u64::MAX);
                        ledger.0[kind as usize].change(0, 1);
                    }
                    let record = query.snapshot().memory[kind as usize];
                    assert_eq!((record.current, record.overflowed), (u64::MAX, true));
                }
            }
            let before = (engine.snapshot(), query.snapshot());
            MemoryLease::reconcile(leases.each_mut().map(|lease| {
                let bytes = lease.bytes();
                (lease, bytes)
            }));
            assert_eq!((engine.snapshot(), query.snapshot()), before);
            drop(leases);
            if !saturated {
                query.snapshot().assert_memory_released();
                drop(query);
                engine.snapshot().assert_memory_released();
            }
        }
        for bytes in [0, 37] {
            for saturated in [false, true] {
                check::<0>(bytes, saturated);
                check::<4>(bytes, saturated);
                check::<6>(bytes, saturated);
                check::<8>(bytes, saturated);
            }
        }
    }

    #[test]
    fn unchanged_resource_batches_still_reject_distinct_queries() {
        let engine = EngineAccounting::default();
        let left = engine.query();
        let right = engine.query();
        for bytes in [0, 37] {
            let mut a = left.hold(MemoryKind::ProviderHeld, bytes);
            let mut b = right.hold(MemoryKind::ProviderHeld, bytes);
            let before = (engine.snapshot(), left.snapshot(), right.snapshot());
            assert!(
                std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
                    MemoryLease::reconcile([(&mut a, bytes), (&mut b, bytes)]);
                }))
                .is_err()
            );
            assert_eq!(
                (engine.snapshot(), left.snapshot(), right.snapshot()),
                before
            );
        }
        left.snapshot().assert_memory_released();
        right.snapshot().assert_memory_released();
        drop((left, right));
        engine.snapshot().assert_memory_released();
    }

    #[test]
    fn unchanged_resource_batches_preserve_transfers_and_concurrent_updates() {
        let engine = EngineAccounting::default();
        std::thread::scope(|scope| {
            for _ in 0..4 {
                let engine = &engine;
                scope.spawn(move || {
                    let query = engine.query();
                    let mut a = query.hold(MemoryKind::ProviderHeld, 100);
                    let mut b = query.hold(MemoryKind::ProviderHeld, 20);
                    let mut expected = query.snapshot();
                    for round in 0..32 {
                        let (left, right) = if round % 2 == 0 { (50, 70) } else { (100, 20) };
                        MemoryLease::reconcile([(&mut a, left), (&mut b, right)]);
                        let record = &mut expected.memory[MemoryKind::ProviderHeld as usize];
                        record.acquired += 50;
                        record.released += 50;
                        assert_eq!(query.snapshot(), expected);
                        MemoryLease::reconcile([(&mut a, left), (&mut b, right)]);
                        assert_eq!(query.snapshot(), expected);
                    }
                    drop((a, b));
                    query.snapshot().assert_memory_released();
                });
            }
        });
        engine.snapshot().assert_memory_released();
        let record = engine.snapshot().memory[MemoryKind::ProviderHeld as usize];
        assert_eq!(record.acquired, 4 * (120 + 32 * 50));
        assert_eq!(record.acquired, record.released);
        assert!((120..=480).contains(&record.peak));
    }

    #[test]
    fn concurrent_memory_changes_keep_the_figures_exact_and_transfers_whole() {
        const ROUNDS: u64 = 20_000;
        let engine = EngineAccounting::default();
        let kind = MemoryKind::ProviderHeld;
        let query = engine.query();
        let mut a = query.hold(kind, 100);
        let mut b = query.hold(kind, 20);
        std::thread::scope(|scope| {
            let transfers = scope.spawn(|| {
                for _ in 0..ROUNDS {
                    MemoryLease::reconcile([(&mut a, 50), (&mut b, 70)]);
                    MemoryLease::reconcile([(&mut a, 100), (&mut b, 20)]);
                }
            });
            let mut previous = 0;
            while !transfers.is_finished() {
                let whole = engine.snapshot().memory[kind as usize];
                assert_eq!((whole.current, whole.peak), (120, 120));
                assert_eq!(whole.released, whole.acquired - whole.current);
                assert!(whole.acquired >= previous);
                previous = whole.acquired;
            }
        });
        let whole = 120 + ROUNDS * 100;
        assert_eq!(engine.snapshot().memory[kind as usize].acquired, whole);
        std::thread::scope(|scope| {
            let holders: Vec<_> = (0..4)
                .map(|_| {
                    scope.spawn(|| {
                        for round in 0..ROUNDS {
                            drop(query.hold(kind, 1 + round % 2));
                        }
                    })
                })
                .collect();
            while holders.iter().any(|holder| !holder.is_finished()) {
                for memory in [engine.snapshot().memory, query.snapshot().memory] {
                    let observed = memory[kind as usize];
                    assert_eq!(observed.released, observed.acquired - observed.current);
                    assert!((120..=128).contains(&observed.current));
                    assert!(observed.current <= observed.peak);
                }
            }
        });
        for memory in [engine.snapshot().memory, query.snapshot().memory] {
            let observed = memory[kind as usize];
            assert_eq!(observed.current, 120);
            assert_eq!(observed.acquired, whole + 4 * ROUNDS / 2 * 3);
            assert_eq!(observed.released, observed.acquired - 120);
            assert!((122..=128).contains(&observed.peak), "{}", observed.peak);
            assert!(!observed.overflowed);
        }
        drop((a, b));
        query.snapshot().assert_memory_released();
        drop(query);
        engine.snapshot().assert_memory_released();
    }

    #[test]
    fn racing_growth_shows_no_lower_peak_and_no_more_current_than_acquired_bytes() {
        let figures = MemoryFigures::default();
        let (current, peak) = (AtomicU64::new(0), AtomicU64::new(0));
        std::thread::scope(|scope| {
            let growing: Vec<_> = (0..4)
                .map(|_| {
                    scope.spawn(|| {
                        for _ in 0..500_000 {
                            figures.change(0, 1);
                            let value = add_shared(&current, 1, Ordering::Relaxed).unwrap();
                            raise_peak(&peak, value);
                        }
                    })
                })
                .collect();
            let mut highest = 0;
            while growing.iter().any(|thread| !thread.is_finished()) {
                let observed = figures.snapshot();
                assert!(observed.current <= observed.acquired);
                for _ in 0..100 {
                    let seen = peak.load(Ordering::Relaxed);
                    assert!(seen >= highest, "the peak fell from {highest} to {seen}");
                    highest = seen;
                }
            }
        });
        let observed = figures.snapshot();
        assert_eq!(
            (observed.current, observed.peak, observed.released),
            (2_000_000, 2_000_000, 0)
        );
    }

    #[test]
    fn the_engine_peak_is_the_largest_sum_over_its_queries() {
        let engine = EngineAccounting::default();
        let kind = MemoryKind::Workspace;
        let (left, right) = (engine.query(), engine.query());
        let first = left.hold(kind, 100);
        let second = right.hold(kind, 30);
        drop(first);
        let third = left.hold(kind, 60);
        let observed = engine.snapshot().memory[kind as usize];
        assert_eq!((observed.current, observed.peak), (90, 130));
        assert_eq!((observed.acquired, observed.released), (190, 100));
        assert_eq!(left.snapshot().memory[kind as usize].peak, 100);
        assert_eq!(right.snapshot().memory[kind as usize].peak, 30);
        drop((second, third, left, right));
        engine.snapshot().assert_memory_released();
    }

    #[test]
    fn a_memory_figure_that_overflows_stays_at_the_maximum_and_says_so() {
        let engine = EngineAccounting::default();
        let query = engine.query();
        let kind = MemoryKind::BorrowedView;
        let first = query.hold(kind, u64::MAX);
        assert!(!query.snapshot().memory[kind as usize].overflowed);
        let second = query.hold(kind, 5);
        for memory in [engine.snapshot().memory, query.snapshot().memory] {
            let observed = memory[kind as usize];
            assert_eq!(
                (observed.current, observed.peak, observed.acquired),
                (u64::MAX, u64::MAX, u64::MAX)
            );
            assert!(observed.overflowed);
        }
        drop(second);
        assert_eq!(query.snapshot().memory[kind as usize].current, u64::MAX - 5);
        drop(first);
        let observed = query.snapshot().memory[kind as usize];
        assert_eq!((observed.current, observed.peak), (0, u64::MAX));
        assert!(observed.overflowed);
        query.resize_samples(0, u64::MAX);
        assert!(!query.snapshot().counter_overflowed);
        query.resize_samples(0, 1);
        assert_eq!(query.current_samples(), u64::MAX);
        assert_eq!(query.snapshot().statistics.samples.peak_samples, u64::MAX);
        assert!(query.snapshot().counter_overflowed);
    }

    #[test]
    fn root_identity_and_reconciliation_do_not_merge_independent_queries() {
        let engine = EngineAccounting::default();
        let left = engine.query();
        let right = engine.query();
        let mut a = left.hold(MemoryKind::ProviderHeld, 3);
        let mut b = right.hold(MemoryKind::ProviderHeld, 5);
        let context = AllocationContext::new(&left, MemoryKind::ProviderHeld);
        assert!(context.owns(&a));
        assert!(!context.owns(&b));
        let observed = engine.snapshot();
        assert!(
            std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
                MemoryLease::reconcile([(&mut a, 0), (&mut b, 0)])
            }))
            .is_err()
        );
        assert_eq!(engine.snapshot(), observed);
        drop((a, b, context, left, right));
        engine.snapshot().assert_memory_released();
    }
    #[test]
    fn poisoned_root_ledgers_recover_snapshots_and_balanced_release() {
        let engine = EngineAccounting::default();
        let query = engine.query();
        let baseline = engine.snapshot();
        let control = crate::storage::Control::default();
        let observation = control.observe(&query);
        let lease = query.hold(MemoryKind::Workspace, 19);
        for engine_mutex in [false, true] {
            assert!(
                std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
                    if engine_mutex {
                        let _guard = lock(&engine.0.counters);
                        panic!("synthetic engine ledger poison");
                    } else {
                        let _guard = lock(&query.0.counters);
                        panic!("synthetic query ledger poison");
                    }
                }))
                .is_err()
            );
        }
        assert_eq!(
            query.snapshot().memory[MemoryKind::Workspace as usize].current,
            19
        );
        assert_eq!(query.snapshot().cancellation_references.external.current, 1);
        query.samples_fetched(3);
        let observed = query.snapshot();
        assert_eq!(observed.samples_fetched, 3);
        assert!(!observed.counter_overflowed);
        drop((observation, lease));
        query.snapshot().assert_memory_released();
        assert_eq!(
            engine.snapshot().memory[MemoryKind::Accounting as usize],
            baseline.memory[MemoryKind::Accounting as usize]
        );
        drop(query);
        engine.snapshot().assert_memory_released();
    }
    #[test]
    fn capacity_growth_accounts_overlap_and_survives_query_owner() {
        let engine = EngineAccounting::default();
        let query = engine.query();
        let mut result = AccountedVec::<u64>::new(&query, MemoryKind::Result);
        for value in 0..5 {
            result.push(value);
        }
        assert_eq!(&*result, &[0, 1, 2, 3, 4]);
        let observation = query.snapshot().memory[MemoryKind::Result as usize];
        assert_eq!(observation.current, 64);
        assert_eq!(observation.peak, 96);
        assert_eq!(observation.acquired, 96);
        assert_eq!(observation.released, 32);
        result.clear();
        assert_eq!(query.snapshot().memory[2].current, 64);
        drop(query);
        assert_eq!(engine.snapshot().memory[2].current, 64);
        drop(result);
        assert_eq!(engine.snapshot().memory[2].current, 0);
    }
    #[test]
    fn capacity_hints_preserve_required_growth_and_accounted_overlap() {
        let engine = EngineAccounting::default();
        let query = engine.query();
        let mut result = AccountedVec::<u64>::new(&query, MemoryKind::Result);
        assert_eq!(result.capacity(), 0);
        for value in 0..9 {
            result.push_with_capacity_hint(value, 9);
        }
        assert_eq!(&*result, &[0, 1, 2, 3, 4, 5, 6, 7, 8]);
        let memory = query.snapshot().memory[MemoryKind::Result as usize];
        assert_eq!(memory.current, 72);
        assert_eq!(memory.peak, 136);
        assert_eq!(memory.acquired, 168);
        assert_eq!(memory.released, 96);
        result.clear();
        drop(query);
        assert_eq!(
            engine.snapshot().memory[MemoryKind::Result as usize].current,
            72
        );
        drop(result);
        engine.snapshot().assert_memory_released();

        let engine = EngineAccounting::default();
        let query = engine.query();
        let context = AllocationContext::new(&query, MemoryKind::Result);
        let mut existing = AccountedVec::<u64>::with_capacity_in(16, Some(&context));
        for value in 0..5 {
            existing.push_with_capacity_hint(value, 1);
        }
        assert_eq!(existing.capacity(), 16);
        assert_eq!(&*existing, &[0, 1, 2, 3, 4]);
        let mut undersized = AccountedVec::<u64>::new(&query, MemoryKind::Result);
        for value in 0..9 {
            undersized.push_with_capacity_hint(value, 0);
        }
        assert_eq!(&*undersized, &[0, 1, 2, 3, 4, 5, 6, 7, 8]);
        assert!(undersized.capacity() >= undersized.len());
        drop((existing, undersized, context));
        query.snapshot().assert_memory_released();
        drop(query);
        engine.snapshot().assert_memory_released();

        let mut untracked = AccountedVec::<u64>::default();
        let mut ordinary = Vec::new();
        for value in 0..17 {
            untracked.push_with_capacity_hint(value, 0);
            ordinary.reserve(1);
            ordinary.push(value);
            assert_eq!(untracked.capacity(), ordinary.capacity());
        }
        assert_eq!(&*untracked, ordinary.as_slice());
    }
    #[test]
    fn cloned_buffers_account_growth_and_retain_cleared_capacity() {
        let engine = EngineAccounting::default();
        let query = engine.query();
        let context = AllocationContext::new(&query, MemoryKind::Workspace);
        let source = AccountedVec::from_slice_in(&[1.0f64], Some(&context));
        let mut copy = source.clone();
        assert_eq!(query.snapshot().memory[1].current, 16);
        copy.insert(1, 2.0);
        let observation = query.snapshot().memory[1];
        assert_eq!((observation.current, observation.peak), (40, 48));
        copy.resize(6, 3.0);
        let observation = query.snapshot().memory[1];
        assert_eq!((observation.current, observation.peak), (72, 104));
        copy.clear();
        copy.clone_from(&source);
        assert_eq!(&*copy, &[1.0]);
        assert_eq!(query.snapshot().memory[1].current, 72);
        drop(context);
        drop(query);
        assert_eq!(engine.snapshot().memory[1].current, 72);
        drop(copy);
        assert_eq!(engine.snapshot().memory[1].current, 8);
        drop(source);
        assert_eq!(engine.snapshot().memory[1].current, 0);
    }
    #[test]
    fn invalid_insert_unwinds_without_growing_or_leaking_the_buffer() {
        let engine = EngineAccounting::default();
        let query = engine.query();
        let panic = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
            let context = AllocationContext::new(&query, MemoryKind::Workspace);
            let mut buffer = AccountedVec::from_slice_in(&[1.0f64], Some(&context));
            buffer.insert(2, 2.0);
        }));
        assert!(panic.is_err());
        let observation = query.snapshot().memory[1];
        assert_eq!((observation.current, observation.peak), (0, 8));
        assert_eq!(observation.acquired, observation.released);
    }
    #[test]
    fn split_append_drain_and_consuming_iteration_retain_actual_buffer_owners() {
        let engine = EngineAccounting::default();
        let query = engine.query();
        let context = AllocationContext::new(&query, MemoryKind::Workspace);
        let mut source = AccountedVec::from_slice_in(&[0u64, 1, 2, 3, 4], Some(&context));
        let mut target = AccountedVec::from_slice_in(&[9u64], Some(&context));
        let mut tail = source.split_off(2);
        assert_eq!(&*source, &[0, 1]);
        assert_eq!(&*tail, &[2, 3, 4]);
        assert_eq!(query.snapshot().memory[1].current, 72);
        target.append(&mut tail);
        assert!(tail.is_empty());
        assert_eq!(tail.capacity(), 3);
        assert_eq!(query.snapshot().memory[1].current, 96);
        assert_eq!(query.snapshot().memory[1].peak, 104);
        drop(tail);
        assert_eq!(source.drain(..).next(), Some(0));
        assert!(source.is_empty());
        let mut values = target.into_iter();
        assert_eq!(values.len(), 4);
        assert_eq!(values.next(), Some(9));
        assert_eq!(values.next_back(), Some(4));
        assert_eq!(values.next(), Some(2));
        assert_eq!(values.next(), Some(3));
        assert_eq!(values.next(), None);
        assert_eq!(query.snapshot().memory[1].current, 72);
        drop(source);
        drop(context);
        drop(query);
        assert_eq!(engine.snapshot().memory[1].current, 32);
        drop(values);
        assert_eq!(engine.snapshot().memory[1].current, 0);
    }
    #[test]
    // Hashing uses immutable bytes; the accounting mutex is outside the key's equality.
    #[allow(clippy::mutable_key_type)]
    fn byte_keys_match_borrowed_slices_and_duplicate_keys_release_their_buffers() {
        let engine = EngineAccounting::default();
        let query = engine.query();
        let context = AllocationContext::new(&query, MemoryKind::Compiled);
        let mut values = std::collections::HashSet::new();
        assert!(values.insert(AccountedVec::from_slice_in(b"abc", Some(&context))));
        assert!(!values.insert(AccountedVec::from_slice_in(b"abc", Some(&context))));
        assert!(values.contains(&b"abc"[..]));
        assert_eq!(query.snapshot().memory[0].current, 3);
        drop(values);
        assert_eq!(query.snapshot().memory[0].current, 0);
    }
    #[test]
    fn an_observed_buffer_cannot_escape_as_an_unowned_vector() {
        let engine = EngineAccounting::default();
        let query = engine.query();
        let panic = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
            let buffer = AccountedVec::from_slice_in(
                b"abc",
                Some(&AllocationContext::new(&query, MemoryKind::Workspace)),
            );
            buffer.into_unobserved();
        }));
        assert!(panic.is_err());
        let observation = query.snapshot().memory[1];
        assert_eq!(observation.current, 0);
        assert_eq!(observation.acquired, observation.released);
    }
    #[test]
    fn independent_concurrent_owners_release_after_execution() {
        let engine = EngineAccounting::default();
        let barrier = Arc::new(std::sync::Barrier::new(3));
        std::thread::scope(|scope| {
            for _ in 0..2 {
                let engine = engine.clone();
                let barrier = barrier.clone();
                scope.spawn(move || {
                    let query = engine.query();
                    let execution = query.execution();
                    let lease = query.hold(MemoryKind::ProviderHeld, 1024);
                    barrier.wait();
                    barrier.wait();
                    drop(execution);
                    assert_eq!(query.snapshot().memory[3].current, 1024);
                    drop(lease);
                });
            }
            barrier.wait();
            let snapshot = engine.snapshot();
            assert_eq!(snapshot.active_executions, 2);
            assert_eq!(snapshot.peak_executions, 2);
            assert_eq!(snapshot.memory[3].current, 2048);
            assert_eq!(snapshot.memory[3].peak, 2048);
            barrier.wait();
        });
        let snapshot = engine.snapshot();
        assert_eq!(snapshot.active_executions, 0);
        assert_eq!(snapshot.completed_executions, 2);
        assert_eq!(snapshot.memory[3].current, 0);
        assert!(snapshot.elapsed > Duration::ZERO);
    }

    #[cfg(feature = "fixtures")]
    #[test]
    #[ignore = "explicit source-bound constructor timing; no retained buffers"]
    fn measure_empty_vector_owners() {
        fn run<T>(
            name: &str,
            query: &QueryAccounting,
            engine: &EngineAccounting,
            mut make: impl FnMut() -> AccountedVec<T>,
        ) {
            let rounds = 1_000_000u64;
            let before = query.snapshot();
            let engine_before = engine.snapshot();
            let start = Instant::now();
            let mut checksum = 0u64;
            for _ in 0..rounds {
                let buffer = std::hint::black_box(make());
                checksum = checksum.wrapping_add(buffer.capacity() as u64);
                drop(buffer);
            }
            let elapsed_ns = start.elapsed().as_nanos();
            let after = query.snapshot();
            assert_eq!(after, before);
            assert_eq!(engine.snapshot(), engine_before);
            assert_eq!(
                checksum,
                (Vec::<T>::new().capacity() as u64).wrapping_mul(rounds)
            );
            let memory: Vec<_> = after
                .memory
                .iter()
                .map(|entry| {
                    [
                        entry.current,
                        entry.peak,
                        entry.acquired,
                        entry.released,
                        u64::from(entry.overflowed),
                    ]
                })
                .collect();
            println!(
                "{}",
                serde_json::json!({
                    "case": name,
                    "rounds": rounds,
                    "elapsed_ns": elapsed_ns,
                    "capacity_checksum": checksum,
                    "memory": memory,
                    "work": after.work,
                    "output_samples": after.output_samples,
                    "observations_unchanged": true,
                })
            );
        }
        let engine = EngineAccounting::default();
        let query = engine.query();
        let context = AllocationContext::new(&query, MemoryKind::Workspace);
        macro_rules! cases {
            ($kind:ty, $suffix:literal) => {
                run(concat!("direct_", $suffix), &query, &engine, || {
                    AccountedVec::<$kind>::new(&query, MemoryKind::Workspace)
                });
                run(concat!("context_", $suffix), &query, &engine, || {
                    AccountedVec::<$kind>::new_in(Some(&context))
                });
                run(concat!("untracked_", $suffix), &query, &engine, || {
                    AccountedVec::<$kind>::default()
                });
            };
        }
        cases!(u8, "u8");
        cases!(u64, "u64");
        cases!((), "zst");
        drop((context, query));
        engine.snapshot().assert_memory_released();
    }
}
