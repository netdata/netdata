// SPDX-License-Identifier: GPL-3.0-or-later
//! Query-scoped, repeatable typed storage. Providers own their handles and pages.
pub(crate) mod observed;

use crate::{
    base::accounting::{
        AccountedVec, EngineAccounting, MemoryKind, MemoryTarget, QueryAccounting, ReferenceLease,
        reconcile_memory, resize_memory,
    },
    base::shared::Strong,
    frontend::ast::Matcher,
};
use std::{
    sync::atomic::{AtomicBool, Ordering},
    time::{Duration, Instant},
};

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub struct LabelRef<'a> {
    pub name: &'a [u8],
    pub value: &'a [u8],
}
pub type LabelsRef<'a> = &'a [LabelRef<'a>];
pub fn matches_checked(
    labels: LabelsRef<'_>,
    matchers: &[Option<Matcher>],
    accounting: Option<&QueryAccounting>,
    control: &Control,
) -> Result<bool, Interrupted> {
    control.check()?;
    for matcher in matchers.iter().flatten() {
        control.check()?;
        let (mut begin, mut end) = (0, labels.len());
        let mut value: &[u8] = &[];
        while begin < end {
            control.check()?;
            let middle = begin + (end - begin) / 2;
            match crate::model::label_sets::compare_with(
                labels[middle].name,
                &matcher.name,
                control,
                accounting,
            )? {
                std::cmp::Ordering::Less => begin = middle + 1,
                std::cmp::Ordering::Greater => end = middle,
                std::cmp::Ordering::Equal => {
                    value = labels[middle].value;
                    break;
                }
            }
        }
        if !matcher.matches_with(value, accounting, Some(control))? {
            return Ok(false);
        }
    }
    Ok(true)
}

#[derive(Clone, Debug)]
pub struct Cancellation(Strong<AtomicBool>);
impl Default for Cancellation {
    /// Caller-created tokens remain outside every engine's physical memory census.
    fn default() -> Self {
        Self(Strong::new_in(AtomicBool::new(false), None))
    }
}
impl Cancellation {
    pub(crate) fn new_for_engine(engine: &EngineAccounting) -> Self {
        Self(Strong::new_for_engine(AtomicBool::new(false), engine))
    }
    pub fn cancel(&self) {
        self.0.store(true, Ordering::Release);
    }
    pub fn cancelled(&self) -> bool {
        self.0.load(Ordering::Acquire)
    }
}
#[derive(Clone, Debug, Default)]
pub struct Control {
    pub cancellation: Cancellation,
    pub deadline: Option<Instant>,
}
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum Interrupted {
    Cancelled,
    Deadline,
}
// Drop the token alias before releasing its reference census and query owner.
pub(crate) struct ControlObservation {
    _cancellation: Cancellation,
    _reference: ReferenceLease,
}
/// Full checks per deadline clock read in `Control::check`. A clock read costs much more than a check, so
/// `Control::check` reads the clock once per this many checks; 64 checks stay well inside the 1,024-item
/// bound of `CONTROL_STRIDE`.
pub(crate) const CLOCK_CHECKS: u32 = 64;
// The latency bound of the budget (CONTROL_POLLING.md) assumes a budget within one walk stride.
const _: () = assert!(CLOCK_CHECKS <= CONTROL_STRIDE);
/// The budget belongs to one thread and one control, so no check writes shared memory. A control at
/// another address, or with another deadline, reads the clock at its first check. A new control at a
/// reused address with an equal deadline takes over the budget that is left: the deadline is the same.
#[derive(Clone, Copy)]
struct ClockBudget {
    control: usize,
    deadline: Option<Instant>,
    left: u32,
}
thread_local!(static CLOCK_BUDGET: std::cell::Cell<ClockBudget> = const {
    std::cell::Cell::new(ClockBudget { control: 0, deadline: None, left: 0 })
});
impl Control {
    /// Entering a query or call scope makes the next full check read the clock.
    pub(crate) fn observe(&self, account: &QueryAccounting) -> ControlObservation {
        #[cfg(test)]
        clock_reads::scope();
        // Without the thread's storage (during its teardown) there is no budget: the check reads the clock.
        let _ = CLOCK_BUDGET.try_with(|budget| {
            budget.set(ClockBudget {
                left: 0,
                ..budget.get()
            })
        });
        let cancellation = self.cancellation.clone();
        let reference = account.hold_cancellation_reference(cancellation.0.engine_owned());
        ControlObservation {
            _cancellation: cancellation,
            _reference: reference,
        }
    }
    fn check_cancellation(&self) -> Result<(), Interrupted> {
        if self.cancellation.cancelled() {
            Err(Interrupted::Cancelled)
        } else {
            Ok(())
        }
    }
    /// Cancellation at every call; the deadline clock once per `CLOCK_CHECKS` full checks of this
    /// control on this thread. Checks before blocking work use `check_now`.
    #[cfg_attr(test, track_caller)]
    pub fn check(&self) -> Result<(), Interrupted> {
        self.check_cancellation()?;
        let Some(deadline) = self.deadline else {
            return Ok(());
        };
        #[cfg(test)]
        clock_reads::checked(std::panic::Location::caller(), false);
        let control = std::ptr::from_ref(self) as usize;
        // `with` is `try_with` that panics on failure; without the thread's storage the check reads the clock.
        let spent = CLOCK_BUDGET
            .try_with(|budget| {
                let current = budget.get();
                if current.left != 0
                    && current.control == control
                    && current.deadline == Some(deadline)
                {
                    budget.set(ClockBudget {
                        left: current.left - 1,
                        ..current
                    });
                    true
                } else {
                    false
                }
            })
            .unwrap_or(false);
        if spent {
            return Ok(());
        }
        #[cfg(test)]
        clock_reads::budget_read();
        self.read_deadline(deadline)
    }
    /// A full check that reads the clock whatever the budget: before provider calls, pages, seeks,
    /// rows and at stride boundaries, where the work until the next check may block or is long.
    #[cfg_attr(test, track_caller)]
    pub(crate) fn check_now(&self) -> Result<(), Interrupted> {
        self.check_cancellation()?;
        let Some(deadline) = self.deadline else {
            return Ok(());
        };
        #[cfg(test)]
        clock_reads::checked(std::panic::Location::caller(), true);
        self.read_deadline(deadline)
    }
    /// An expired deadline leaves the budget empty, so every later full check reports it.
    #[cfg_attr(test, track_caller)]
    fn read_deadline(&self, deadline: Instant) -> Result<(), Interrupted> {
        #[cfg(test)]
        clock_reads::observe(std::panic::Location::caller());
        let expired = Instant::now() >= deadline;
        #[cfg(test)]
        let expired = clock_reads::expired(expired);
        // The clock was read; without the thread's storage there is no budget to refill.
        let _ = CLOCK_BUDGET.try_with(|budget| {
            budget.set(ClockBudget {
                control: std::ptr::from_ref(self) as usize,
                deadline: Some(deadline),
                left: if expired { 0 } else { CLOCK_CHECKS - 1 },
            })
        });
        if expired {
            return Err(Interrupted::Deadline);
        }
        Ok(())
    }
    /// Per-sample sites observe cancellation exactly; the enclosing walk owns deadline cadence.
    pub(crate) fn check_cancelled(&self) -> Result<(), Interrupted> {
        self.check_cancellation()
    }
    pub(crate) fn check_remaining(&self) -> (Result<(), Interrupted>, Option<Duration>) {
        self.check_remaining_with(Instant::now)
    }
    fn check_remaining_with(
        &self,
        now: impl FnOnce() -> Instant,
    ) -> (Result<(), Interrupted>, Option<Duration>) {
        let cancellation = self.check_cancellation();
        // Status and remaining time must describe the same deadline observation.
        let remaining = self
            .deadline
            .map(|deadline| deadline.saturating_duration_since(now()));
        let status = cancellation.and_then(|()| {
            if remaining == Some(Duration::ZERO) {
                Err(Interrupted::Deadline)
            } else {
                Ok(())
            }
        });
        (status, remaining)
    }
}
/// Maximum items between deadline reads in a walk. Every item still checks cancellation. A stride
/// boundary reads the clock whatever the `CLOCK_CHECKS` budget.
pub(crate) const CONTROL_STRIDE: u32 = 1024;
/// Amortizes deadline reads over a page or a stable label row.
pub(crate) struct ControlStride<'a> {
    control: &'a Control,
    remaining: u32,
}
impl<'a> ControlStride<'a> {
    /// The caller performs a full check before the walk.
    pub(crate) fn new(control: &'a Control) -> Self {
        Self {
            control,
            remaining: CONTROL_STRIDE,
        }
    }
    pub(crate) fn tick(&mut self) -> Result<(), Interrupted> {
        self.tick_with(Control::check_now)
    }
    fn tick_with(
        &mut self,
        full: impl FnOnce(&Control) -> Result<(), Interrupted>,
    ) -> Result<(), Interrupted> {
        self.control.check_cancellation()?;
        self.remaining -= 1;
        if self.remaining == 0 {
            self.remaining = CONTROL_STRIDE;
            return full(self.control);
        }
        Ok(())
    }
    /// The same cadence for a context shared by reference, such as a streaming row.
    pub(crate) fn tick_shared(
        control: &Control,
        remaining: &std::cell::Cell<u32>,
    ) -> Result<(), Interrupted> {
        control.check_cancellation()?;
        let left = remaining.get().saturating_sub(1);
        if left == 0 {
            remaining.set(CONTROL_STRIDE);
            return control.check_now();
        }
        remaining.set(left);
        Ok(())
    }
}
#[cfg(test)]
pub(crate) mod clock_reads {
    use std::{
        cell::{Cell, RefCell},
        collections::BTreeMap,
        panic::Location,
    };
    /// Counts by call site (file, line).
    pub(crate) type Sites = BTreeMap<(&'static str, u32), u64>;
    thread_local!(static READS: RefCell<Sites> = const { RefCell::new(BTreeMap::new()) });
    thread_local!(static CHECKS: RefCell<Sites> = const { RefCell::new(BTreeMap::new()) });
    thread_local!(static COUNTS: Cell<Counts> = const { Cell::new(Counts::ZERO) });
    thread_local!(static EXPIRY: Cell<(Option<u64>, Option<u64>)> = const { Cell::new((None, None)) });
    /// Full checks with a deadline on this thread, by kind.
    #[derive(Clone, Copy, Debug, Default, Eq, PartialEq)]
    pub(crate) struct Counts {
        /// `Control::check` calls with a deadline, and the ones among them that read the clock.
        pub(crate) budgeted: u64,
        pub(crate) budgeted_reads: u64,
        /// `Control::check_now` calls with a deadline; each reads the clock.
        pub(crate) unconditional: u64,
        /// `Control::observe` calls: each may add one budgeted read.
        pub(crate) scopes: u64,
    }
    impl Counts {
        const ZERO: Self = Self {
            budgeted: 0,
            budgeted_reads: 0,
            unconditional: 0,
            scopes: 0,
        };
        pub(crate) fn full(&self) -> u64 {
            self.budgeted + self.unconditional
        }
    }
    fn count(change: impl FnOnce(&mut Counts)) {
        COUNTS.with(|counts| {
            let mut value = counts.get();
            change(&mut value);
            counts.set(value);
        });
    }
    pub(crate) fn observe(caller: &'static Location<'static>) {
        READS.with_borrow_mut(|reads| {
            *reads.entry((caller.file(), caller.line())).or_default() += 1
        });
    }
    pub(crate) fn checked(caller: &'static Location<'static>, unconditional: bool) {
        CHECKS.with_borrow_mut(|checks| {
            *checks.entry((caller.file(), caller.line())).or_default() += 1
        });
        count(|counts| {
            if unconditional {
                counts.unconditional += 1
            } else {
                counts.budgeted += 1
            }
        });
    }
    pub(crate) fn budget_read() {
        count(|counts| counts.budgeted_reads += 1);
    }
    pub(crate) fn scope() {
        count(|counts| counts.scopes += 1);
    }
    /// Clock reads of `check` and `check_now` on this thread, by call site; clears the counts.
    pub(crate) fn take() -> Sites {
        take_both().0
    }
    /// Reads and full checks with a deadline since the last take, by call site, and their counts.
    pub(crate) fn take_both() -> (Sites, Sites) {
        COUNTS.with(|counts| counts.set(Counts::ZERO));
        (
            READS.with_borrow_mut(std::mem::take),
            CHECKS.with_borrow_mut(std::mem::take),
        )
    }
    pub(crate) fn counts() -> Counts {
        COUNTS.with(Cell::get)
    }
    /// The deadline counts as expired for every full check after the next `checks` full checks on
    /// this thread; a clock read then reports it as the real clock would.
    pub(crate) fn expire_after(checks: u64) {
        let now = counts().full();
        EXPIRY.with(|expiry| expiry.set((Some(now + checks), None)));
    }
    pub(crate) fn expired(real: bool) -> bool {
        let full = counts().full();
        EXPIRY.with(|expiry| {
            let (at, noticed) = expiry.get();
            let simulated = at.is_some_and(|at| full > at);
            if simulated && noticed.is_none() {
                expiry.set((at, Some(full)));
            }
            real || simulated
        })
    }
    /// Full checks from the simulated expiry through the one that reported it, then clears the hook.
    pub(crate) fn notice_latency() -> Option<u64> {
        EXPIRY.with(|expiry| {
            let (at, noticed) = expiry.replace((None, None));
            Some(noticed? - at?)
        })
    }
}
#[derive(Debug, Eq, PartialEq)]
pub enum StorageError {
    Interrupted(Interrupted),
    Invalid(&'static str),
    Provider(crate::base::accounting::AccountedVec<u8>),
    /// A reached native operation's pinned evaluation error, separate from provider failures.
    Runtime {
        wrapped: bool,
        message: crate::base::accounting::AccountedVec<u8>,
    },
}
impl StorageError {
    pub(crate) fn accounted(mut self, account: &QueryAccounting) -> Self {
        if let Self::Provider(bytes) | Self::Runtime { message: bytes, .. } = &mut self {
            bytes.account_if_unobserved(&crate::base::accounting::AllocationContext::new(
                account,
                MemoryKind::Workspace,
            ));
        }
        self
    }
}
impl From<Interrupted> for StorageError {
    fn from(value: Interrupted) -> Self {
        Self::Interrupted(value)
    }
}
/// Query-held resources are distinct from the existing shared cache.
#[derive(Clone, Copy, Debug, Default, Eq, PartialEq)]
pub struct ProviderResources {
    /// Bytes owned exclusively by this handle, excluding descendants and shared cache.
    pub held_bytes: u64,
    pub shared_cache_bytes: u64,
}
#[derive(Clone, Copy, Debug)]
pub struct TimeBounds {
    pub start_ms: i64,
    pub end_ms: i64,
}
#[derive(Clone, Copy, Debug, Default)]
pub struct SelectionHints<'a> {
    pub step_ms: i64,
    pub range_ms: i64,
    pub function: &'a str,
    pub by: bool,
    pub grouping: Option<&'a [AccountedVec<u8>]>,
}
#[derive(Clone, Copy, Debug)]
pub struct SelectionRequest<'a> {
    pub matchers: &'a [Option<Matcher>],
    pub bounds: TimeBounds,
    /// Hints borrow the compiled plan for this callback; retained copies belong to the provider.
    pub hints: SelectionHints<'a>,
    /// Filtering may clone this owner; directly charged scratch is excluded from provider snapshots.
    #[cfg_attr(
        not(any(test, feature = "fixtures")),
        expect(
            dead_code,
            reason = "read by the test storage provider; the C adapter has no accounting callback"
        )
    )]
    pub accounting: Option<&'a QueryAccounting>,
}
/// Each successful scope, selection, series or cursor releases its resource on Drop.
pub trait Provider {
    type Query<'a>: QueryProvider
    where
        Self: 'a;
    /// Inclusive original query bounds, before adjusted evaluation offsets.
    fn open(&self, bounds: TimeBounds, control: &Control) -> Result<Self::Query<'_>, StorageError>;
}
pub trait QueryProvider {
    /// False only when allocation handles account for the entire cursor ownership chain.
    #[doc(hidden)]
    fn needs_row_snapshots(&self) -> bool {
        true
    }
    #[doc(hidden)]
    fn requests_tier_plan(&self) -> bool {
        false
    }
    #[doc(hidden)]
    fn can_use_tier_lookback(&self) -> bool {
        false
    }
    #[doc(hidden)]
    fn set_tier_plan(&self, _ceiling_ms: i64, _last_ms: i64, _counter: bool, _average: bool) {}
    #[doc(hidden)]
    fn set_tier_plan_with_lookback(
        &self,
        ceiling_ms: i64,
        last_ms: i64,
        counter: bool,
        average: bool,
        _implicit_first_ms: i64,
    ) {
        self.set_tier_plan(ceiling_ms, last_ms, counter, average);
    }
    /// Private native integration. Positive step selects a float-only forward range plan.
    /// The Netdata matrix sink orders the finished rows by their labels.
    #[doc(hidden)]
    fn set_forward_range(&self, _first_ms: i64, _step_ms: i64, _window_ms: i64) -> bool {
        false
    }
    #[doc(hidden)]
    fn forward_range_work(&self, _folds: u64, _max_windows: u64, _max_resets: u64) {}
    type Selection<'a>: SeriesSelection + 'a
    where
        Self: 'a;
    fn resources(&self) -> ProviderResources;
    fn select(
        &self,
        request: SelectionRequest<'_>,
        control: &Control,
    ) -> Result<Self::Selection<'_>, StorageError>;
}

pub trait SeriesSelection {
    #[doc(hidden)]
    type Owner: ResourcePolicy;
    type Series: Series;
    fn resources(&self) -> ProviderResources;
    fn next(&mut self, control: &Control) -> Result<Option<Self::Series>, StorageError>;
    /// Terminal diagnostics are observed after metadata exhaustion, including a returned error.
    fn diagnostic_count(&self) -> usize {
        0
    }
    /// The view cannot escape its callback; severity is independent of message text.
    fn diagnostic<R>(
        &self,
        _index: usize,
        _visit: impl for<'a> FnOnce(ProviderDiagnosticRef<'a>) -> R,
    ) -> R {
        panic!("selection has no diagnostics")
    }
}
#[derive(Clone, Copy, Debug)]
pub struct ProviderDiagnosticRef<'a> {
    pub message: &'a [u8],
    pub severity: crate::model::annotations::Severity,
    pub position: Option<crate::frontend::Span>,
}
/// Bounds for finding predecessors. A returned rollup page supplies the actual record interval.
#[derive(Clone, Copy, Default)]
#[doc(hidden)]
#[repr(C)]
pub struct SelectorSpan {
    pub first_ms: i64,
    pub widest_ms: i64,
}
impl SelectorSpan {
    pub(crate) fn scan_width(self, configured_ms: i64) -> i64 {
        configured_ms.max(self.widest_ms)
    }
    pub(crate) fn read_bounds(self, mut bounds: TimeBounds, configured_ms: i64) -> TimeBounds {
        if self.widest_ms > configured_ms {
            bounds.start_ms = bounds.start_ms.min(self.first_ms);
        }
        bounds
    }
}
pub trait Series {
    #[doc(hidden)]
    type Owner: ResourcePolicy;
    #[doc(hidden)]
    fn native_selector_span(&self) -> SelectorSpan {
        SelectorSpan::default()
    }
    #[cfg(feature = "qualification")]
    #[doc(hidden)]
    fn qualification_handle(&self) -> *const std::ffi::c_void {
        std::ptr::null()
    }
    type Vector<'a>: VectorCursor
    where
        Self: 'a;
    /// Label names are unique and sorted by raw bytes until this handle is released. A provider may deliver a label
    /// with an empty value; `accept_labels` drops it.
    fn label_count(&self) -> usize;
    fn label(&self, index: usize) -> LabelRef<'_>;
    /// Already resident descriptors in label order. Walking them must not call the
    /// provider or change its resources. Other providers keep the checked getters.
    #[doc(hidden)]
    fn borrowed_labels(&self) -> Option<LabelsRef<'_>> {
        None
    }
    fn label_views_checked<'a>(
        &'a self,
        account: &QueryAccounting,
        control: &Control,
    ) -> Result<crate::base::accounting::AccountedVec<LabelRef<'a>>, Interrupted> {
        let mut views = crate::base::accounting::AccountedVec::new(account, MemoryKind::Workspace);
        for index in 0..self.label_count() {
            control.check()?;
            account.work(1);
            views.push(self.label(index));
        }
        control.check()?;
        Ok(views)
    }
    /// The first walk of a series' labels: validates them as the provider delivered them and returns the ones the
    /// engine uses. Evaluation and discovery accept a series before they read its labels in any other way.
    fn accept_labels<'a>(
        &'a self,
        account: &QueryAccounting,
        control: &Control,
    ) -> Result<crate::base::accounting::AccountedVec<LabelRef<'a>>, StorageError> {
        let labels = self.label_views_checked(account, control)?;
        validate_labels_checked(&labels, account, control)?;
        Ok(labels)
    }
    fn resources(&self) -> ProviderResources;
    /// Open the bounded-point cursor that the series readers use.
    fn vector_cursor(
        &self,
        bounds: TimeBounds,
        control: &Control,
    ) -> Result<Self::Vector<'_>, StorageError>;
}
/// One bounded result from the C-owned disk-vector position.
#[doc(hidden)]
pub enum CursorNext<'a> {
    Point(crate::model::point::Point<'a>),
    BeforeNext,
    End,
}

/// Bounded-point cursor contract of the series readers (`eval::series`).
#[doc(hidden)]
pub trait VectorCursor {
    type Owner: ResourcePolicy;
    fn resources(&self) -> ProviderResources;
    fn next(&mut self, until_ms: i64, control: &Control) -> Result<CursorNext<'_>, StorageError>;
    fn next_with(
        &mut self,
        until_ms: i64,
        row: &mut crate::model::point::Row,
    ) -> Result<CursorNext<'_>, StorageError> {
        let next = self.next(until_ms, row.control)?;
        if matches!(next, CursorNext::Point(_)) {
            row.sample_fetched();
        }
        Ok(next)
    }
    /// Retain positions at or after from_ms; backward release is a no-op and never rewinds either decoder.
    fn release(&mut self, from_ms: i64, control: &Control) -> Result<(), StorageError>;
    fn release_with(
        &mut self,
        from_ms: i64,
        row: &mut crate::model::point::Row,
    ) -> Result<(), StorageError> {
        self.release(from_ms, row.control)
    }
    fn window(&mut self, first_ms: i64, control: &Control) -> Result<(), StorageError>;
    fn window_with(
        &mut self,
        first_ms: i64,
        row: &mut crate::model::point::Row,
    ) -> Result<(), StorageError> {
        self.window(first_ms, row.control)
    }
    fn window_next(
        &mut self,
        until_ms: i64,
        control: &Control,
    ) -> Result<CursorNext<'_>, StorageError>;
    fn window_next_with(
        &mut self,
        until_ms: i64,
        row: &mut crate::model::point::Row,
    ) -> Result<CursorNext<'_>, StorageError> {
        let next = self.window_next(until_ms, row.control)?;
        if matches!(next, CursorNext::Point(_)) {
            row.sample_fetched();
        }
        Ok(next)
    }
}
#[cfg(test)]
pub fn validate_labels(labels: LabelsRef<'_>) -> Result<(), StorageError> {
    validate_labels_with(labels, None)
}
pub(crate) fn validate_labels_checked(
    labels: LabelsRef<'_>,
    account: &QueryAccounting,
    control: &Control,
) -> Result<(), StorageError> {
    validate_labels_with(labels, Some((account, control)))
}
fn validate_labels_with(
    labels: LabelsRef<'_>,
    observation: Option<(&QueryAccounting, &Control)>,
) -> Result<(), StorageError> {
    let poll = || -> Result<(), StorageError> {
        if let Some((account, control)) = observation {
            control.check()?;
            account.work(1);
        }
        Ok(())
    };
    // Preserve the provider validation phases before inspecting label order.
    for label in labels {
        poll()?;
        if label.name.is_empty() {
            return Err(StorageError::Invalid("empty label name"));
        }
    }
    for label in labels {
        poll()?;
        if !crate::model::label_encoding::fits(label.name.len())
            || !crate::model::label_encoding::fits(label.value.len())
        {
            return Err(StorageError::Invalid(
                crate::model::label_encoding::TOO_LONG,
            ));
        }
    }
    for pair in labels.windows(2) {
        poll()?;
        let order = if let Some((account, control)) = observation {
            crate::model::label_sets::compare_with(
                pair[0].name,
                pair[1].name,
                control,
                Some(account),
            )?
        } else {
            pair[0].name.cmp(pair[1].name)
        };
        if !order.is_lt() {
            return Err(StorageError::Invalid(
                "label names are not unique and sorted",
            ));
        }
    }
    if let Some((_, control)) = observation {
        control.check()?;
    }
    Ok(())
}

#[derive(Debug)]
pub(crate) struct ResourceLease {
    account: QueryAccounting,
    held: u64,
    cache: u64,
}

#[doc(hidden)]
pub trait ResourcePolicy: Sized {
    fn new(account: &QueryAccounting, resources: ProviderResources) -> Self;
    fn update(&mut self, resources: ProviderResources);
}

#[doc(hidden)]
#[repr(transparent)]
pub struct TrackResources(ResourceLease);
impl TrackResources {
    pub(crate) fn update(&mut self, resources: ProviderResources) {
        self.0.update(resources);
    }
}
impl ResourcePolicy for TrackResources {
    fn new(account: &QueryAccounting, resources: ProviderResources) -> Self {
        Self(ResourceLease::new(account, resources))
    }
    fn update(&mut self, resources: ProviderResources) {
        TrackResources::update(self, resources);
    }
}

#[doc(hidden)]
pub struct SelfAccounting;
impl ResourcePolicy for SelfAccounting {
    fn new(_account: &QueryAccounting, _resources: ProviderResources) -> Self {
        Self
    }
    fn update(&mut self, _resources: ProviderResources) {}
}

/// Release accounting after the provider destructor has released its resource.
pub(crate) struct ResourceOwner<T, P = TrackResources> {
    pub(crate) value: T,
    pub(crate) lease: P,
}
#[cfg(test)]
impl<T> ResourceOwner<T> {
    pub(crate) fn new(value: T, resources: ProviderResources, account: &QueryAccounting) -> Self {
        Self::with_policy(value, resources, account)
    }
}
impl<T, P: ResourcePolicy> ResourceOwner<T, P> {
    pub(crate) fn with_policy(
        value: T,
        resources: ProviderResources,
        account: &QueryAccounting,
    ) -> Self {
        Self {
            value,
            lease: P::new(account, resources),
        }
    }
}

impl ResourceLease {
    pub(crate) fn quartet(
        a: (&mut Self, ProviderResources),
        b: (&mut Self, ProviderResources),
        c: (&mut Self, ProviderResources),
        d: (&mut Self, ProviderResources),
    ) {
        reconcile_memory([
            MemoryTarget::new(
                &a.0.account,
                MemoryKind::ProviderHeld,
                &mut a.0.held,
                a.1.held_bytes,
            ),
            MemoryTarget::new(
                &a.0.account,
                MemoryKind::SharedCacheReference,
                &mut a.0.cache,
                a.1.shared_cache_bytes,
            ),
            MemoryTarget::new(
                &b.0.account,
                MemoryKind::ProviderHeld,
                &mut b.0.held,
                b.1.held_bytes,
            ),
            MemoryTarget::new(
                &b.0.account,
                MemoryKind::SharedCacheReference,
                &mut b.0.cache,
                b.1.shared_cache_bytes,
            ),
            MemoryTarget::new(
                &c.0.account,
                MemoryKind::ProviderHeld,
                &mut c.0.held,
                c.1.held_bytes,
            ),
            MemoryTarget::new(
                &c.0.account,
                MemoryKind::SharedCacheReference,
                &mut c.0.cache,
                c.1.shared_cache_bytes,
            ),
            MemoryTarget::new(
                &d.0.account,
                MemoryKind::ProviderHeld,
                &mut d.0.held,
                d.1.held_bytes,
            ),
            MemoryTarget::new(
                &d.0.account,
                MemoryKind::SharedCacheReference,
                &mut d.0.cache,
                d.1.shared_cache_bytes,
            ),
        ]);
    }
    pub(crate) fn pair(a: &mut Self, ar: ProviderResources, b: &mut Self, br: ProviderResources) {
        reconcile_memory([
            MemoryTarget::new(
                &a.account,
                MemoryKind::ProviderHeld,
                &mut a.held,
                ar.held_bytes,
            ),
            MemoryTarget::new(
                &a.account,
                MemoryKind::SharedCacheReference,
                &mut a.cache,
                ar.shared_cache_bytes,
            ),
            MemoryTarget::new(
                &b.account,
                MemoryKind::ProviderHeld,
                &mut b.held,
                br.held_bytes,
            ),
            MemoryTarget::new(
                &b.account,
                MemoryKind::SharedCacheReference,
                &mut b.cache,
                br.shared_cache_bytes,
            ),
        ]);
    }
    pub(crate) fn triple(
        a: &mut Self,
        ar: ProviderResources,
        b: &mut Self,
        br: ProviderResources,
        c: &mut Self,
        cr: ProviderResources,
    ) {
        reconcile_memory([
            MemoryTarget::new(
                &a.account,
                MemoryKind::ProviderHeld,
                &mut a.held,
                ar.held_bytes,
            ),
            MemoryTarget::new(
                &a.account,
                MemoryKind::SharedCacheReference,
                &mut a.cache,
                ar.shared_cache_bytes,
            ),
            MemoryTarget::new(
                &b.account,
                MemoryKind::ProviderHeld,
                &mut b.held,
                br.held_bytes,
            ),
            MemoryTarget::new(
                &b.account,
                MemoryKind::SharedCacheReference,
                &mut b.cache,
                br.shared_cache_bytes,
            ),
            MemoryTarget::new(
                &c.account,
                MemoryKind::ProviderHeld,
                &mut c.held,
                cr.held_bytes,
            ),
            MemoryTarget::new(
                &c.account,
                MemoryKind::SharedCacheReference,
                &mut c.cache,
                cr.shared_cache_bytes,
            ),
        ]);
    }
    pub(crate) fn new(account: &QueryAccounting, resources: ProviderResources) -> Self {
        let mut result = Self {
            account: account.clone(),
            held: 0,
            cache: 0,
        };
        result.update(resources);
        result
    }

    pub(crate) fn update(&mut self, resources: ProviderResources) {
        resize_memory(
            &self.account,
            MemoryKind::ProviderHeld,
            &mut self.held,
            resources.held_bytes,
        );
        resize_memory(
            &self.account,
            MemoryKind::SharedCacheReference,
            &mut self.cache,
            resources.shared_cache_bytes,
        );
    }
}
impl Drop for ResourceLease {
    fn drop(&mut self) {
        self.update(ProviderResources::default());
    }
}

#[derive(Clone, Copy)]
pub(crate) enum CursorAction {
    Next,
    Seek(i64),
    Stop,
}

fn validate_sample_fields<E: From<StorageError>>(
    time_ms: i64,
    bounds: TimeBounds,
    minimum: i64,
    previous: Option<i64>,
) -> Result<(), E> {
    if time_ms < bounds.start_ms || time_ms > bounds.end_ms {
        return Err(StorageError::Invalid("sample outside cursor bounds").into());
    }
    if time_ms < minimum {
        return Err(StorageError::Invalid("sample before cursor seek target").into());
    }
    if previous.is_some_and(|time| time_ms <= time) {
        return Err(StorageError::Invalid("sample timestamps are not strictly increasing").into());
    }
    Ok(())
}

pub(crate) fn validate_stream_sample(
    time_ms: i64,
    bounds: TimeBounds,
    previous: Option<i64>,
    row: &crate::model::point::Row,
) -> Result<(), crate::eval::execution::ExecutionError> {
    validate_sample_fields::<crate::eval::execution::ExecutionError>(
        time_ms,
        bounds,
        bounds.start_ms,
        previous,
    )?;
    row.work(1);
    Ok(())
}

#[cfg(test)]
mod tests {
    #[test]
    fn control_stride_reads_deadline_once_per_stride_and_cancellation_every_tick() {
        let control = Control::default();
        let mut stride = ControlStride::new(&control);
        let mut full = 0;
        for _ in 0..3 * CONTROL_STRIDE + 5 {
            stride
                .tick_with(|_| {
                    full += 1;
                    Ok(())
                })
                .unwrap();
        }
        assert_eq!(full, 3);
        // A full check reporting expiry surfaces exactly at the stride boundary.
        let mut stride = ControlStride::new(&control);
        for _ in 1..CONTROL_STRIDE {
            assert_eq!(stride.tick_with(|_| Err(Interrupted::Deadline)), Ok(()));
        }
        assert_eq!(
            stride.tick_with(|_| Err(Interrupted::Deadline)),
            Err(Interrupted::Deadline)
        );
        // Cancellation is observed on the next tick and precedes a pending deadline.
        let mut stride = ControlStride::new(&control);
        stride.tick_with(|_| Ok(())).unwrap();
        control.cancellation.cancel();
        let mut called = false;
        assert_eq!(
            stride.tick_with(|_| {
                called = true;
                Err(Interrupted::Deadline)
            }),
            Err(Interrupted::Cancelled)
        );
        assert!(!called);
    }
    #[test]
    fn control_snapshot_samples_one_clock_and_preserves_cancellation_precedence() {
        let instant = Instant::now();
        for cancelled in [false, true] {
            for offset in [None, Some(-1_i32), Some(0), Some(1)] {
                let control = Control {
                    cancellation: Cancellation::default(),
                    deadline: offset.map(|offset| {
                        if offset < 0 {
                            instant - Duration::from_nanos(1)
                        } else {
                            instant + Duration::from_nanos(offset as u64)
                        }
                    }),
                };
                if cancelled {
                    control.cancellation.cancel();
                }
                let mut calls = 0;
                let actual = control.check_remaining_with(|| {
                    calls += 1;
                    instant
                });
                let remaining = offset.map(|offset| Duration::from_nanos(offset.max(0) as u64));
                let status = if cancelled {
                    Err(Interrupted::Cancelled)
                } else if offset.is_some_and(|offset| offset <= 0) {
                    Err(Interrupted::Deadline)
                } else {
                    Ok(())
                };
                assert_eq!(actual, (status, remaining));
                assert_eq!(calls, usize::from(offset.is_some()));
            }
        }
        let control = Control {
            cancellation: Cancellation::default(),
            deadline: Some(instant),
        };
        assert_eq!(
            control.check_remaining_with(|| {
                control.cancellation.cancel();
                instant
            }),
            (Err(Interrupted::Deadline), Some(Duration::ZERO))
        );
        assert_eq!(control.check(), Err(Interrupted::Cancelled));
    }

    #[test]
    fn checked_label_validation_interrupts_long_adjacent_names() {
        let account = crate::base::accounting::EngineAccounting::default().query();
        let control = Control::default();
        let mut left = vec![b'a'; 32 * 1024];
        let mut right = left.clone();
        left.push(b'0');
        right.push(b'1');
        let labels = [
            LabelRef {
                name: &left,
                value: b"",
            },
            LabelRef {
                name: &right,
                value: b"",
            },
        ];
        assert!(validate_labels(&labels).is_ok());
        let before = account.snapshot().work;
        let result = crate::testing::test_storage::interrupt_during(&account, &control, || {
            validate_labels_checked(&labels, &account, &control)
        });
        assert!(matches!(
            result,
            Err(StorageError::Interrupted(Interrupted::Cancelled))
        ));
        assert!(account.snapshot().work - before < 10_000);
        account.snapshot().assert_memory_released();
    }
    use super::*;
    use crate::base::accounting::EngineAccounting;

    #[test]
    fn compact_resource_leases_preserve_batches_transfers_and_release() {
        #[cfg(target_pointer_width = "64")]
        assert_eq!(std::mem::size_of::<ResourceLease>(), 24);
        let engine = EngineAccounting::default();
        let query = engine.query();
        let snapshots = [
            ProviderResources {
                held_bytes: 100,
                shared_cache_bytes: 40,
            },
            ProviderResources {
                held_bytes: 20,
                shared_cache_bytes: 80,
            },
            ProviderResources {
                held_bytes: 30,
                shared_cache_bytes: 10,
            },
            ProviderResources {
                held_bytes: 10,
                shared_cache_bytes: 30,
            },
        ];
        let [mut a, mut b, mut c, mut d] =
            snapshots.map(|resources| ResourceLease::new(&query, resources));
        let before = (engine.snapshot(), query.snapshot());
        ResourceLease::pair(&mut a, snapshots[0], &mut b, snapshots[1]);
        ResourceLease::triple(
            &mut a,
            snapshots[0],
            &mut b,
            snapshots[1],
            &mut c,
            snapshots[2],
        );
        ResourceLease::quartet(
            (&mut a, snapshots[0]),
            (&mut b, snapshots[1]),
            (&mut c, snapshots[2]),
            (&mut d, snapshots[3]),
        );
        assert_eq!((engine.snapshot(), query.snapshot()), before);

        ResourceLease::pair(
            &mut a,
            ProviderResources {
                held_bytes: 50,
                shared_cache_bytes: 70,
            },
            &mut b,
            ProviderResources {
                held_bytes: 70,
                shared_cache_bytes: 50,
            },
        );
        let after = query.snapshot();
        for (kind, delta) in [
            (MemoryKind::ProviderHeld, 50),
            (MemoryKind::SharedCacheReference, 30),
        ] {
            let before = &before.1.memory[kind as usize];
            let after = &after.memory[kind as usize];
            assert_eq!(after.current, before.current);
            assert_eq!(after.peak, before.peak);
            assert_eq!(after.acquired, before.acquired + delta);
            assert_eq!(after.released, before.released + delta);
        }
        drop((a, b, c, d));
        query.snapshot().assert_memory_released();
        drop(query);
        engine.snapshot().assert_memory_released();
    }

    #[test]
    fn compact_resource_batches_reject_mixed_queries_before_mutation() {
        let engine = EngineAccounting::default();
        let left = engine.query();
        let right = engine.query();
        let mut a = ResourceLease::new(
            &left,
            ProviderResources {
                held_bytes: 3,
                shared_cache_bytes: 5,
            },
        );
        let mut b = ResourceLease::new(
            &right,
            ProviderResources {
                held_bytes: 7,
                shared_cache_bytes: 11,
            },
        );
        let before = (engine.snapshot(), left.snapshot(), right.snapshot());
        assert!(
            std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
                ResourceLease::pair(
                    &mut a,
                    ProviderResources::default(),
                    &mut b,
                    ProviderResources::default(),
                );
            }))
            .is_err()
        );
        assert_eq!(
            (engine.snapshot(), left.snapshot(), right.snapshot()),
            before
        );
        drop((a, b));
        left.snapshot().assert_memory_released();
        right.snapshot().assert_memory_released();
        drop((left, right));
        engine.snapshot().assert_memory_released();
    }
    #[test]
    fn cross_engine_and_external_controls_keep_creation_attribution() {
        use crate::eval::execution::Engine;
        let creator = Engine::default();
        let consumer = Engine::default();
        let token_bytes = Strong::<AtomicBool>::allocation_bytes();
        println!("bookkeeping_token_layout bytes={token_bytes}");
        let token = creator.cancellation();
        let before = creator.accounting.snapshot();
        let alias = token.clone();
        assert_eq!(creator.accounting.snapshot(), before);
        assert_eq!(
            before.memory[MemoryKind::Accounting as usize].current,
            EngineAccounting::allocation_bytes() + token_bytes
        );
        let account = consumer.accounting.query();
        let control = Control {
            cancellation: alias,
            deadline: Some(Instant::now()),
        };
        let owned = control.observe(&account);
        let external_control = Control::default();
        let external = external_control.observe(&account);
        let observed = account.snapshot();
        assert_eq!(observed.cancellation_references.engine_owned.current, 1);
        assert_eq!(observed.cancellation_references.external.current, 1);
        assert_eq!(
            observed.memory[MemoryKind::Accounting as usize].current,
            QueryAccounting::allocation_bytes()
        );
        assert_eq!(
            consumer.accounting.snapshot().memory[MemoryKind::Accounting as usize].current,
            EngineAccounting::allocation_bytes() + QueryAccounting::allocation_bytes()
        );
        assert_eq!(creator.accounting.snapshot(), before);
        assert_eq!(control.check(), Err(Interrupted::Deadline));
        token.cancel();
        assert!(control.cancellation.cancelled());
        assert_eq!(control.check(), Err(Interrupted::Cancelled));
        drop((owned, external));
        account.snapshot().assert_memory_released();
        drop((control, account));
        consumer.accounting.snapshot().assert_memory_released();
        assert_eq!(
            creator.accounting.snapshot().memory[MemoryKind::Accounting as usize].current,
            EngineAccounting::allocation_bytes() + token_bytes
        );
        let retained_engine = creator.accounting.clone();
        drop(creator);
        drop(token);
        retained_engine.snapshot().assert_memory_released();
    }
    #[test]
    fn concurrent_scoped_aliases_charge_one_owned_token() {
        use crate::eval::execution::Engine;
        let engine = Engine::default();
        let control = Control {
            cancellation: engine.cancellation(),
            deadline: None,
        };
        let barrier = std::sync::Barrier::new(3);
        std::thread::scope(|scope| {
            for _ in 0..2 {
                let accounting = &engine.accounting;
                let control = &control;
                let barrier = &barrier;
                scope.spawn(move || {
                    let account = accounting.query();
                    let guard = control.observe(&account);
                    barrier.wait();
                    assert_eq!(
                        account
                            .snapshot()
                            .cancellation_references
                            .engine_owned
                            .current,
                        1
                    );
                    barrier.wait();
                    drop(guard);
                    account.snapshot().assert_memory_released();
                });
            }
            barrier.wait();
            let observed = engine.accounting.snapshot();
            assert_eq!(observed.cancellation_references.engine_owned.current, 2);
            assert_eq!(observed.cancellation_references.engine_owned.peak, 2);
            assert_eq!(
                observed.memory[MemoryKind::Accounting as usize].current,
                EngineAccounting::allocation_bytes()
                    + 2 * QueryAccounting::allocation_bytes()
                    + Strong::<AtomicBool>::allocation_bytes()
            );
            barrier.wait();
        });
        let observed = engine.accounting.snapshot();
        assert_eq!(observed.cancellation_references.engine_owned.current, 0);
        assert_eq!(observed.cancellation_references.engine_owned.acquired, 2);
        assert_eq!(observed.cancellation_references.engine_owned.released, 2);
        drop(control);
        engine.accounting.snapshot().assert_memory_released();
    }
    #[test]
    fn clock_budget_is_64_checks() {
        // The latency bound documented in CONTROL_POLLING.md (64 times the longest stretch between two
        // checks) and the measured cost of the budget (about 0.35 ns per check) both rest on this value.
        assert_eq!(CLOCK_CHECKS, 64);
    }

    #[test]
    fn clock_budget_reads_once_per_budget_and_cancellation_at_every_check() {
        let far = Instant::now() + Duration::from_secs(3600);
        let control = Control {
            deadline: Some(far),
            ..Control::default()
        };
        clock_reads::take_both();
        for _ in 0..1000 {
            control.check().unwrap();
        }
        let counts = clock_reads::counts();
        assert_eq!(counts.budgeted, 1000);
        assert_eq!(
            counts.budgeted_reads,
            1000_u64.div_ceil(u64::from(CLOCK_CHECKS))
        );
        // An unconditional read refills the budget: the next CLOCK_CHECKS - 1 checks skip the clock.
        control.check_now().unwrap();
        clock_reads::take_both();
        for _ in 1..CLOCK_CHECKS {
            control.check().unwrap();
        }
        assert_eq!(clock_reads::counts().budgeted_reads, 0);
        control.check().unwrap();
        assert_eq!(clock_reads::counts().budgeted_reads, 1);
        // Entering a scope makes the next check read the clock.
        let engine = EngineAccounting::default();
        let account = engine.query();
        let observation = control.observe(&account);
        clock_reads::take_both();
        control.check().unwrap();
        assert_eq!(clock_reads::counts().budgeted_reads, 1);
        // Another control on this thread does not spend this one's budget: it reads at its first check.
        let other = Control {
            deadline: Some(far),
            ..Control::default()
        };
        other.check().unwrap();
        assert_eq!(clock_reads::counts().budgeted_reads, 2);
        // Cancellation is observed at the very next check, with budget left.
        other.check().unwrap();
        other.cancellation.cancel();
        assert_eq!(other.check(), Err(Interrupted::Cancelled));
        assert_eq!(clock_reads::counts().budgeted_reads, 2);
        drop(observation);
        account.snapshot().assert_memory_released();
    }

    #[test]
    fn clock_budget_notices_expiry_within_the_budget_and_then_at_every_check() {
        let mut control = Control {
            deadline: Some(Instant::now() + Duration::from_secs(3600)),
            ..Control::default()
        };
        for _ in 0..10 {
            control.check().unwrap();
        }
        clock_reads::expire_after(0);
        let mut checks = 0;
        while control.check().is_ok() {
            checks += 1;
            assert!(checks <= CLOCK_CHECKS, "deadline not noticed");
        }
        // Once seen, every later check reports it.
        for _ in 0..3 {
            assert_eq!(control.check(), Err(Interrupted::Deadline));
        }
        let latency = clock_reads::notice_latency().unwrap();
        // The budget left after ten checks; a full budget would be CLOCK_CHECKS.
        assert_eq!(latency, u64::from(CLOCK_CHECKS) - 9);
        assert!(latency <= u64::from(CLOCK_CHECKS));
        // An expired deadline is noticed at the first check: a new deadline on the same control, and a
        // new control, both read the clock whatever budget this thread holds.
        let mut fresh = Control {
            deadline: Some(Instant::now() + Duration::from_secs(3600)),
            ..Control::default()
        };
        fresh.check().unwrap();
        fresh.deadline = Some(Instant::now() - Duration::from_millis(1));
        assert_eq!(fresh.check(), Err(Interrupted::Deadline));
        control.deadline = Some(Instant::now());
        assert_eq!(control.check(), Err(Interrupted::Deadline));
        let expired = Control {
            deadline: Some(Instant::now()),
            ..Control::default()
        };
        assert_eq!(expired.check(), Err(Interrupted::Deadline));
    }

    #[test]
    fn deadline_expiring_before_a_cursor_open_is_noticed_at_the_open() {
        use crate::testing::test_storage::{GeneratedSeries, counter};
        let engine = EngineAccounting::default();
        let account = engine.query();
        let control = Control {
            deadline: Some(Instant::now() + Duration::from_secs(3600)),
            ..Control::default()
        };
        let source = GeneratedSeries::new(16, 16, counter);
        // This check fills the budget: the next 63 budgeted checks would not read the clock.
        control.check().unwrap();
        clock_reads::expire_after(0);
        let result = crate::eval::series::open_cursor(
            &source,
            TimeBounds {
                start_ms: 1000,
                end_ms: 16_000,
            },
            &control,
            &account,
        );
        assert!(matches!(
            result,
            Err(StorageError::Interrupted(Interrupted::Deadline))
        ));
        // The open reads the clock itself, before it calls the provider.
        assert_eq!(clock_reads::notice_latency(), Some(1));
        assert_eq!(source.counters.opened.load(Ordering::Relaxed), 0);
        account.snapshot().assert_memory_released();
    }

    #[test]
    fn deadline_expiring_in_a_row_is_noticed_at_its_stride() {
        use crate::model::point::Row;
        let engine = EngineAccounting::default();
        let account = engine.query();
        let control = Control {
            deadline: Some(Instant::now() + Duration::from_secs(3600)),
            ..Control::default()
        };
        {
            let row = Row::new(&control, &account);
            row.begin().unwrap();
            clock_reads::expire_after(0);
            let mut ticks = 0;
            while row.tick().is_ok() {
                ticks += 1;
                assert!(ticks < CONTROL_STRIDE, "deadline not noticed");
            }
            assert_eq!(ticks, CONTROL_STRIDE - 1);
            assert_eq!(clock_reads::notice_latency(), Some(1));
            row.end();
        }
        account.snapshot().assert_memory_released();
    }
}
