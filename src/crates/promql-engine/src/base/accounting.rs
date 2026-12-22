// SPDX-License-Identifier: GPL-3.0-or-later
//! Counts of samples, work, provider calls and executions, and the phase timers. They never limit a query.
use crate::base::statistics::{PHASES, Phase, Samples, Statistics, Timings};
use std::{
    sync::{
        Arc, Mutex, MutexGuard,
        atomic::{AtomicBool, AtomicU64, Ordering},
    },
    time::{Duration, Instant},
};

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

#[derive(Clone, Debug, Default, Eq, PartialEq)]
pub struct QueryObservations {
    pub statistics: Statistics,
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
    pub active_executions: u64,
    pub peak_executions: u64,
    pub completed_executions: u64,
    pub elapsed: Duration,
    pub counter_overflowed: bool,
}
/// The figures of an engine that change too rarely to need atomics.
#[derive(Debug, Default)]
struct EngineCounters {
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
    provider_calls: u64,
    samples_fetched: u64,
    output_samples: u64,
    elapsed: Duration,
    counter_overflowed: bool,
}
fn lock<T>(mutex: &Mutex<T>) -> MutexGuard<'_, T> {
    mutex.lock().unwrap_or_else(|error| error.into_inner())
}
#[derive(Clone, Debug, Default)]
pub struct EngineAccounting(Arc<Mutex<EngineCounters>>);
impl EngineAccounting {
    pub fn snapshot(&self) -> EngineObservations {
        let counters = lock(&self.0);
        EngineObservations {
            active_executions: counters.active_executions,
            peak_executions: counters.peak_executions,
            completed_executions: counters.completed_executions,
            elapsed: counters.elapsed,
            counter_overflowed: counters.counter_overflowed,
        }
    }
    pub fn query(&self) -> QueryAccounting {
        QueryAccounting(Arc::new(QueryState {
            engine: self.clone(),
            counters: Mutex::default(),
            current_samples: AtomicU64::new(0),
            peak_samples: AtomicU64::new(0),
            work: AtomicU64::new(0),
            reads_unused: AtomicBool::new(false),
            timers: Mutex::new([TimerState::default(); PHASES]),
        }))
    }
}
#[derive(Debug)]
struct QueryState {
    engine: EngineAccounting,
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
pub struct QueryAccounting(Arc<QueryState>);
impl QueryAccounting {
    pub(crate) fn same_query(&self, other: &Self) -> bool {
        Arc::ptr_eq(&self.0, &other.0)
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
    pub fn execution(&self) -> ExecutionObservation {
        let mut engine = lock(&self.0.engine.0);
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
        let mut engine = lock(&self.query.0.engine.0);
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
mod tests {
    use super::*;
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
        }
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
        }
    }
}
