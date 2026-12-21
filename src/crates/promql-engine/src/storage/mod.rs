// SPDX-License-Identifier: GPL-3.0-or-later
//! Query-scoped, repeatable typed storage. Providers own their handles and pages.
pub(crate) mod observed;

use crate::{
    base::accounting::{
        AccountedVec, EngineAccounting, MemoryKind, MemoryLease, MemoryTarget, QueryAccounting,
        ReferenceLease, reconcile_memory, resize_memory,
    },
    base::shared::Strong,
    frontend::ast::Matcher,
    model::value::{Sample, SampleRef, SampleValueRef},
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
pub fn label<'a>(labels: LabelsRef<'a>, name: &[u8]) -> &'a [u8] {
    labels
        .binary_search_by(|label| label.name.cmp(name))
        .map_or(&[], |index| labels[index].value)
}
pub fn matches(labels: LabelsRef<'_>, matchers: &[Option<Matcher>]) -> bool {
    matches_in(labels, matchers, None)
}
pub fn matches_in(
    labels: LabelsRef<'_>,
    matchers: &[Option<Matcher>],
    accounting: Option<&QueryAccounting>,
) -> bool {
    matchers
        .iter()
        .flatten()
        .all(|matcher| matcher.matches_in(label(labels, &matcher.name), accounting))
}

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
            match crate::functions::binary::labels::compare_with(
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
/// Full checks per deadline clock read in `Control::check`. A read costs about 23 ns (vDSO); with one per
/// check it took a median 25% and up to 70% of query time in an optimized build. At 64 the read costs
/// about 0.35 ns per check, and 64 checks stay well inside the 1,024-item bound of `CONTROL_STRIDE`.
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
    pub accounting: Option<&'a QueryAccounting>,
}
#[derive(Debug)]
pub struct SamplePage<'a> {
    pub samples: PageSamples<'a>,
    /// Snapshot of the cursor owner's resources after producing this page.
    pub resources: ProviderResources,
}

#[derive(Clone, Copy, Debug)]
pub enum PageSamples<'a> {
    Views(&'a [SampleRef<'a>]),
    Samples(&'a [Sample]),
    Adapted(AdaptedPage<'a>),
}

pub(crate) trait SampleAccess:
    std::fmt::Debug + Send + Sync + std::panic::RefUnwindSafe + std::panic::UnwindSafe
{
    fn len(&self) -> usize;
    fn sample(&self, index: usize) -> SampleRef<'_>;
}

/// The complete foreign page is validated and observed before cancellable publication.
#[derive(Clone, Copy, Debug)]
pub struct AdaptedPage<'a> {
    pub(crate) samples: &'a dyn SampleAccess,
    pub(crate) observation: &'a MemoryLease,
    pub(crate) rollup_interval_s: u32,
}

impl<'a> PageSamples<'a> {
    pub(crate) fn rollup_interval_ms(self) -> i64 {
        match self {
            Self::Adapted(page) => i64::from(page.rollup_interval_s) * 1000,
            _ => 0,
        }
    }

    pub fn len(self) -> usize {
        match self {
            Self::Views(samples) => samples.len(),
            Self::Samples(samples) => samples.len(),
            Self::Adapted(page) => page.samples.len(),
        }
    }

    pub fn is_empty(self) -> bool {
        self.len() == 0
    }

    pub fn sample(self, index: usize) -> SampleRef<'a> {
        match self {
            Self::Views(samples) => samples[index],
            Self::Samples(samples) => samples[index].as_ref(),
            Self::Adapted(page) => page.samples.sample(index),
        }
    }
}

/// Each successful scope, selection, series or cursor releases its resource on Drop.
pub trait Provider {
    type Query<'a>: QueryProvider
    where
        Self: 'a;
    /// Inclusive original query bounds, before adjusted evaluation offsets.
    fn open(&self, bounds: TimeBounds, control: &Control) -> Result<Self::Query<'_>, StorageError>;
}
#[cfg(feature = "qualification")]
#[doc(hidden)]
#[repr(C)]
pub struct NativeReadMember {
    pub(crate) series: *const std::ffi::c_void,
    pub(crate) start_ms: i64,
    pub(crate) end_ms: i64,
}
#[cfg(feature = "qualification")]
#[doc(hidden)]
pub trait RetainedGauge {
    fn max_page_samples(&self) -> usize;
    fn resources(&self) -> ProviderResources;
    fn visit_pages(
        &mut self,
        read: crate::eval::streaming::Read,
        keep_from_ms: i64,
        bounds: TimeBounds,
        control: &Control,
        receive: &mut dyn FnMut(SamplePage<'_>) -> std::ops::ControlFlow<()>,
    ) -> Result<(), StorageError>;
    fn release_through(&mut self, time_ms: i64, control: &Control) -> Result<(), StorageError>;

    /// The frozen driver requests a whole window on each pass.
    fn visit(
        &mut self,
        bounds: TimeBounds,
        control: &Control,
        receive: &mut dyn FnMut(SampleRef<'_>) -> Result<(), StorageError>,
    ) -> Result<(), StorageError> {
        use std::ops::ControlFlow;
        let mut failure = None;
        let result = self.visit_pages(
            crate::eval::streaming::Read::Forward,
            bounds.start_ms,
            bounds,
            control,
            &mut |page| {
                for i in 0..page.samples.len() {
                    if let Err(error) = receive(page.samples.sample(i)) {
                        failure = Some(error);
                        return ControlFlow::Break(());
                    }
                }
                ControlFlow::Continue(())
            },
        );
        failure.map_or(result, Err)
    }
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
    #[cfg(feature = "qualification")]
    #[doc(hidden)]
    fn has_retained_gauge(&self) -> bool {
        false
    }
    #[cfg(feature = "qualification")]
    #[doc(hidden)]
    fn can_retain_gauge(
        &self,
        _member: &NativeReadMember,
        _control: &Control,
    ) -> Result<bool, StorageError> {
        Ok(false)
    }
    #[cfg(feature = "qualification")]
    #[doc(hidden)]
    fn with_retained_gauge<E: From<StorageError> + From<Interrupted>>(
        &self,
        _member: &NativeReadMember,
        _control: &Control,
        _run: impl FnOnce(&mut dyn RetainedGauge) -> Result<(), E>,
    ) -> Result<bool, E> {
        Ok(false)
    }
    #[cfg(feature = "qualification")]
    #[doc(hidden)]
    fn has_forward_group(&self) -> bool {
        false
    }
    #[cfg(feature = "qualification")]
    #[doc(hidden)]
    fn walk_forward_group<E: From<StorageError> + From<Interrupted>>(
        &self,
        _members: &[NativeReadMember],
        _control: &Control,
        _visit: impl FnMut(usize, Option<PageSamples<'_>>, i64) -> Result<std::ops::ControlFlow<()>, E>,
    ) -> Result<bool, E> {
        Ok(false)
    }
    type Selection<'a>: SeriesSelection + 'a
    where
        Self: 'a;
    fn resources(&self) -> ProviderResources;
    fn select(
        &self,
        request: SelectionRequest<'_>,
        control: &Control,
    ) -> Result<Self::Selection<'_>, StorageError>;
    /// Optional query-owned backing for computed intermediates. None means no capability;
    /// a failed create remains an error. The returned owner cannot outlive this query.
    fn open_temporary_float_bits(
        &self,
        request: TemporaryFloatBitsRequest<'_>,
        control: &Control,
    ) -> Result<Option<OwnedTemporary<'_>>, StorageError> {
        control.check()?;
        request.extent_bytes()?;
        Ok(None)
    }
    /// Successful backing stays owned by the provider until after the visitor, including unwind.
    fn with_temporary_float_bits<R>(
        &self,
        request: TemporaryFloatBitsRequest<'_>,
        _control: &Control,
        _visit: impl for<'a> FnOnce(&'a mut dyn TemporaryFloatBits) -> R,
    ) -> Result<R, StorageError> {
        Err(temporary_storage_error(
            request.accounting,
            b"temporary float storage unavailable",
        ))
    }
}

#[derive(Clone, Copy, Debug)]
pub struct TemporaryFloatBitsRequest<'a> {
    pub value_count: u64,
    pub accounting: &'a QueryAccounting,
}
impl TemporaryFloatBitsRequest<'_> {
    pub fn extent_bytes(self) -> Result<u64, StorageError> {
        self.value_count
            .checked_mul(8)
            .ok_or(StorageError::Invalid("temporary float extent overflow"))
    }
}

/// Exact all-or-error transfers of 64-bit words, including raw float bits and computed records.
/// Offsets count words, not bytes; no bit pattern has a reserved storage meaning.
/// No buffer or nested borrow survives a call. Unwritten slots must not be read.
pub trait TemporaryFloatBits {
    fn resources(&self) -> ProviderResources;
    fn read_into(
        &mut self,
        offset: u64,
        values: &mut [u64],
        control: &Control,
    ) -> Result<(), StorageError>;
    fn write_at(
        &mut self,
        offset: u64,
        values: &[u64],
        control: &Control,
    ) -> Result<(), StorageError>;
}

/// Precisely charged, query-scoped ownership of a provider's temporary store.
pub struct OwnedTemporary<'a> {
    // Close the physical owner before releasing the allocation charge.
    value: Box<dyn TemporaryFloatBits + 'a>,
    _allocation: MemoryLease,
}
impl<'a> OwnedTemporary<'a> {
    pub fn new<T: TemporaryFloatBits + 'a>(value: T, account: &QueryAccounting) -> Self {
        let allocation = account.hold(MemoryKind::Workspace, size_of::<T>() as u64);
        Self {
            value: Box::new(value),
            _allocation: allocation,
        }
    }
}
impl TemporaryFloatBits for OwnedTemporary<'_> {
    fn resources(&self) -> ProviderResources {
        self.value.resources()
    }
    fn read_into(
        &mut self,
        offset: u64,
        values: &mut [u64],
        control: &Control,
    ) -> Result<(), StorageError> {
        self.value.read_into(offset, values, control)
    }
    fn write_at(
        &mut self,
        offset: u64,
        values: &[u64],
        control: &Control,
    ) -> Result<(), StorageError> {
        self.value.write_at(offset, values, control)
    }
}

pub(crate) fn temporary_storage_error(account: &QueryAccounting, message: &[u8]) -> StorageError {
    let mut bytes = AccountedVec::new(account, MemoryKind::Workspace);
    bytes.extend_from_slice(message);
    StorageError::Provider(bytes)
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
    type Cursor<'a>: SampleCursor
    where
        Self: 'a;
    type Vector<'a>: VectorCursor
    where
        Self: 'a;
    /// Label names are unique and sorted by raw bytes until this handle is released.
    fn label_count(&self) -> usize;
    fn label(&self, index: usize) -> LabelRef<'_>;
    /// Already resident descriptors in label order. Walking them must not call the
    /// provider or change its resources. Other providers keep the checked getters.
    #[doc(hidden)]
    fn borrowed_labels(&self) -> Option<LabelsRef<'_>> {
        None
    }
    fn label_views<'a>(
        &'a self,
        account: &QueryAccounting,
    ) -> crate::base::accounting::AccountedVec<LabelRef<'a>> {
        let mut views = crate::base::accounting::AccountedVec::new(account, MemoryKind::Workspace);
        for index in 0..self.label_count() {
            views.push(self.label(index));
        }
        views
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
    fn resources(&self) -> ProviderResources;
    fn cursor(
        &self,
        bounds: TimeBounds,
        control: &Control,
    ) -> Result<Self::Cursor<'_>, StorageError>;
    /// Open the bounded-point cursor used by the streaming evaluator.
    fn vector_cursor(
        &self,
        bounds: TimeBounds,
        control: &Control,
    ) -> Result<Self::Vector<'_>, StorageError>;
}
pub fn legacy_vector_cursor<'a, S: Series>(
    series: &'a S,
    bounds: TimeBounds,
    control: &Control,
) -> Result<PageVector<S::Cursor<'a>>, StorageError> {
    Ok(PageVector::new(series.cursor(bounds, control)?, bounds))
}

pub trait SampleCursor {
    #[doc(hidden)]
    type Owner: ResourcePolicy;
    fn resources(&self) -> ProviderResources;
    fn max_page_samples(&self) -> usize;
    /// Reborrow the last successful page without moving the cursor or calling the provider.
    #[doc(hidden)]
    fn current_page(&self) -> Option<PageSamples<'_>> {
        None
    }
    /// The following batch begins at the first timestamp at or after this value.
    fn seek(&mut self, time_ms: i64, control: &Control) -> Result<(), StorageError>;
    /// Nested views expire at the next cursor operation; EOF is distinct from an error.
    /// Publish the post-call resource snapshot for success, EOF and returned errors.
    fn next(
        &mut self,
        control: &Control,
        resources: &mut ProviderResources,
    ) -> Result<Option<SamplePage<'_>>, StorageError>;
    #[cfg(any(test, feature = "qualification"))]
    fn next_with(
        &mut self,
        row: &mut crate::model::point::Row,
        resources: &mut ProviderResources,
    ) -> Result<Option<SamplePage<'_>>, StorageError> {
        self.next(row.control, resources)
    }
}

/// One bounded result from the C-owned disk-vector position.
#[doc(hidden)]
pub enum CursorNext<'a> {
    Point(crate::model::point::Point<'a>),
    BeforeNext,
    End,
}

/// Test/frozen bridge for legacy page cursors. Production C and PGC fixtures override `Series::vector_cursor`.
#[doc(hidden)]
pub struct PageVector<C> {
    cursor: C,
    forward: PageView,
    replay: PageView,
    replay_touched: bool,
}

#[derive(Default)]
struct PageView {
    from_ms: i64,
    next_at: Option<i64>,
    last: Option<i64>,
    position: usize,
    acquired: bool,
}

impl<C: SampleCursor> PageVector<C> {
    fn new(cursor: C, bounds: TimeBounds) -> Self {
        Self {
            cursor,
            forward: PageView {
                from_ms: bounds.start_ms,
                next_at: Some(bounds.start_ms),
                last: None,
                position: 0,
                acquired: false,
            },
            replay: PageView::default(),
            replay_touched: false,
        }
    }

    fn page(
        &mut self,
        control: &Control,
        _replay: bool,
    ) -> Result<Option<PageSamples<'_>>, StorageError> {
        let mut resources = self.cursor.resources();
        let page = self.cursor.next(control, &mut resources)?;
        let Some(page) = page else {
            return Ok(None);
        };
        if page.samples.is_empty() {
            return Err(StorageError::Invalid("invalid cursor page size"));
        }
        Ok(Some(page.samples))
    }

    fn point(
        &mut self,
        until_ms: i64,
        control: &Control,
        replay: bool,
    ) -> Result<CursorNext<'_>, StorageError> {
        loop {
            let position = if replay {
                self.replay.position
            } else {
                self.forward.position
            };
            let acquired = if replay {
                self.replay.acquired
            } else {
                self.forward.acquired
            };
            if acquired
                && self
                    .cursor
                    .current_page()
                    .is_none_or(|page| position >= page.len())
            {
                if replay {
                    self.replay.acquired = false;
                } else {
                    self.forward.acquired = false;
                }
            }
            let acquired = if replay {
                self.replay.acquired
            } else {
                self.forward.acquired
            };
            if !acquired {
                let from_ms = if replay {
                    self.replay.from_ms
                } else {
                    self.forward.from_ms
                };
                let last = if replay {
                    self.replay.last
                } else {
                    self.forward.last
                };
                let next_at = if replay {
                    self.replay.next_at
                } else {
                    self.forward.next_at
                };
                // Resume after the last delivered time; the bound alone would rewind forward.
                let target = match last {
                    Some(delivered) => delivered.saturating_add(1).max(from_ms),
                    None => next_at.unwrap_or(from_ms).max(from_ms),
                };
                self.cursor.seek(target, control)?;
                if replay {
                    self.replay.position = 0;
                    self.replay_touched = true;
                } else {
                    self.forward.position = 0;
                    self.replay_touched = false;
                }
                let Some(page) = self.page(control, replay)? else {
                    if replay {
                        self.replay.acquired = false;
                        self.replay.next_at = None;
                    } else {
                        self.forward.acquired = false;
                        self.forward.next_at = None;
                    }
                    return Ok(CursorNext::End);
                };
                let page_last = page.sample(page.len() - 1).time_ms;
                if replay {
                    self.replay.next_at = page_last.checked_add(1);
                    self.replay.acquired = true;
                } else {
                    self.forward.next_at = page_last.checked_add(1);
                    self.forward.acquired = true;
                }
            }
            let position = if replay {
                self.replay.position
            } else {
                self.forward.position
            };
            let (time_ms, page_len, rollup_interval_ms) = {
                let Some(page) = self.cursor.current_page() else {
                    return Err(StorageError::Invalid(
                        "legacy cursor cannot reborrow its current page",
                    ));
                };
                (
                    page.sample(position).time_ms,
                    page.len(),
                    page.rollup_interval_ms(),
                )
            };
            if position >= page_len {
                if replay {
                    self.replay.acquired = false;
                } else {
                    self.forward.acquired = false;
                }
                continue;
            }
            let from_ms = if replay {
                self.replay.from_ms
            } else {
                self.forward.from_ms
            };
            if time_ms < from_ms {
                if replay {
                    self.replay.position += 1;
                } else {
                    self.forward.position += 1;
                }
                continue;
            }
            if time_ms > until_ms {
                // Keep the unconsumed successor and its actual timestamp for the next larger bound.
                if replay {
                    self.replay.next_at = Some(time_ms);
                    self.replay.acquired = true;
                } else {
                    self.forward.next_at = Some(time_ms);
                    self.forward.acquired = true;
                }
                return Ok(if replay {
                    CursorNext::End
                } else {
                    CursorNext::BeforeNext
                });
            }
            if replay {
                self.replay.position = position + 1;
                self.replay.last = Some(time_ms);
            } else {
                self.forward.position = position + 1;
                self.forward.last = Some(time_ms);
            }
            let sample = self
                .cursor
                .current_page()
                .ok_or(StorageError::Invalid("missing current cursor page"))?
                .sample(position);
            return Ok(CursorNext::Point(crate::model::point::Point {
                sample,
                rollup_interval_s: u32::try_from(rollup_interval_ms / 1000)
                    .map_err(|_| StorageError::Invalid("invalid cursor rollup interval"))?,
            }));
        }
    }
    fn forward_page_current(&self) -> bool {
        if !self.forward.acquired {
            return false;
        }
        let Some(page) = self.cursor.current_page() else {
            return false;
        };
        if self.forward.position >= page.len() {
            return false;
        }
        if self.forward.position == 0 {
            return self
                .forward
                .next_at
                .is_none_or(|next| page.sample(0).time_ms >= next);
        }
        self.forward
            .last
            .is_some_and(|last| page.sample(self.forward.position - 1).time_ms == last)
    }
}

impl<C: SampleCursor> VectorCursor for PageVector<C> {
    type Owner = C::Owner;
    const SNAPSHOT_BEFORE_RELEASE: bool = true;

    fn resources(&self) -> ProviderResources {
        self.cursor.resources()
    }

    fn next(&mut self, until_ms: i64, control: &Control) -> Result<CursorNext<'_>, StorageError> {
        if self.replay_touched && !self.forward_page_current() {
            self.forward.acquired = false;
        }
        self.point(until_ms, control, false)
    }

    fn release(&mut self, from_ms: i64, control: &Control) -> Result<(), StorageError> {
        if from_ms < self.forward.from_ms {
            return Ok(());
        }
        self.forward.from_ms = from_ms;
        // A release behind the forward position advances only the retained bound; it never rewinds
        // the forward decoder. Re-acquire only when the retained page cannot reach the new bound.
        let covered = self.forward_page_current()
            && self
                .cursor
                .current_page()
                .is_some_and(|page| page.sample(page.len() - 1).time_ms >= from_ms);
        if covered {
            return Ok(());
        }
        let resume = match self.forward.last {
            Some(delivered) => delivered.saturating_add(1).max(from_ms),
            None => from_ms,
        };
        self.forward.next_at = Some(resume);
        self.forward.position = 0;
        self.forward.acquired = false;
        self.cursor.seek(resume, control)
    }

    fn window(&mut self, first_ms: i64, _control: &Control) -> Result<(), StorageError> {
        self.replay = PageView {
            from_ms: first_ms,
            next_at: Some(first_ms),
            last: None,
            position: 0,
            acquired: false,
        };
        Ok(())
    }

    fn window_next(
        &mut self,
        until_ms: i64,
        control: &Control,
    ) -> Result<CursorNext<'_>, StorageError> {
        self.point(until_ms, control, true)
    }
}

/// Streaming cursor contract. The frozen evaluator retains SampleCursor above through a temporary adapter.
#[doc(hidden)]
pub trait VectorCursor {
    type Owner: ResourcePolicy;
    /// Legacy page providers lend allocations whose peak would be missed at row end.
    const SNAPSHOT_BEFORE_RELEASE: bool = false;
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
    /// Keep a borrowed point in the caller's frame even for an identity consumer.
    #[inline(always)]
    fn map_next_with<'a, T>(
        &'a mut self,
        until_ms: i64,
        row: &mut crate::model::point::Row,
        map: impl FnOnce(CursorNext<'a>, &crate::model::point::Row) -> T,
    ) -> Result<T, StorageError>
    where
        Self: Sized,
    {
        let next = self.next_with(until_ms, row)?;
        Ok(map(next, row))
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
        if !crate::support::label_encoding::fits(label.name.len())
            || !crate::support::label_encoding::fits(label.value.len())
        {
            return Err(StorageError::Invalid(
                crate::support::label_encoding::TOO_LONG,
            ));
        }
    }
    for pair in labels.windows(2) {
        poll()?;
        let order = if let Some((account, control)) = observation {
            crate::functions::binary::labels::compare_with(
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
struct ByteRange {
    start: usize,
    end: usize,
}
fn expose<T>(
    ranges: &mut crate::base::accounting::AccountedVec<ByteRange>,
    values: Option<&[T]>,
) -> Result<(), StorageError> {
    let values = values.unwrap_or(&[]);
    let bytes = values
        .len()
        .checked_mul(size_of::<T>())
        .ok_or(StorageError::Invalid("slice size overflow"))?;
    if bytes != 0 {
        let start = values.as_ptr() as usize;
        let end = start
            .checked_add(bytes)
            .ok_or(StorageError::Invalid("slice address overflow"))?;
        ranges.push(ByteRange { start, end });
    }
    Ok(())
}
pub(crate) fn page_bytes(
    samples: PageSamples<'_>,
    account: &QueryAccounting,
    borrow: &mut MemoryLease,
) -> Result<u64, StorageError> {
    if let PageSamples::Adapted(page) = samples {
        return Ok(page.observation.bytes());
    }
    let header_bytes = samples
        .len()
        .checked_mul(match samples {
            PageSamples::Views(_) => size_of::<SampleRef<'_>>(),
            PageSamples::Samples(_) => size_of::<Sample>(),
            PageSamples::Adapted(_) => unreachable!("already observed foreign page"),
        })
        .ok_or(StorageError::Invalid("slice size overflow"))?;
    borrow.resize(header_bytes as u64);
    let mut ranges = crate::base::accounting::AccountedVec::new(account, MemoryKind::Workspace);
    match samples {
        PageSamples::Views(samples) => expose(&mut ranges, Some(samples))?,
        PageSamples::Samples(samples) => expose(&mut ranges, Some(samples))?,
        PageSamples::Adapted(_) => unreachable!("already observed foreign page"),
    }
    // Observe the complete bounded page before a pending cancellation discards its borrow.
    for index in 0..samples.len() {
        let sample = samples.sample(index);
        match sample.value {
            SampleValueRef::Float(_) => (),
            SampleValueRef::FloatHistogram(h) => {
                expose(&mut ranges, h.positive_spans)?;
                expose(&mut ranges, h.negative_spans)?;
                expose(&mut ranges, h.positive_buckets)?;
                expose(&mut ranges, h.negative_buckets)?;
                expose(&mut ranges, h.custom_values)?;
            }
            SampleValueRef::IntegerHistogram(h) => {
                expose(&mut ranges, h.positive_spans)?;
                expose(&mut ranges, h.negative_spans)?;
                expose(&mut ranges, h.positive_buckets)?;
                expose(&mut ranges, h.negative_buckets)?;
                expose(&mut ranges, h.custom_values)?;
            }
        };
    }
    ranges.sort_unstable_by_key(|range| range.start);
    let mut bytes = 0u64;
    let mut end = 0;
    for range in ranges.iter() {
        if range.end > end {
            bytes = bytes
                .checked_add((range.end - range.start.max(end)) as u64)
                .ok_or(StorageError::Invalid("page size overflow"))?;
            end = range.end;
        }
    }
    borrow.resize(bytes);
    Ok(bytes)
}

/// Visit a single series with no retained raw window or cross-series page cache.
pub fn scan<S: Series>(
    series: &S,
    bounds: TimeBounds,
    control: &Control,
    account: &QueryAccounting,
    visit: impl for<'a> FnMut(SampleRef<'a>) -> Result<(), StorageError>,
) -> Result<(), StorageError> {
    scan_with(series, bounds, control, account, visit)
}

pub fn scan_with<S: Series, E: From<StorageError> + From<Interrupted>>(
    series: &S,
    bounds: TimeBounds,
    control: &Control,
    account: &QueryAccounting,
    mut visit: impl for<'a> FnMut(SampleRef<'a>) -> Result<(), E>,
) -> Result<(), E> {
    scan_until(series, bounds, control, account, |sample| {
        visit(sample).map(|()| std::ops::ControlFlow::Continue(()))
    })
    .map(|_| ())
}

pub(crate) fn scan_until<S: Series, E: From<StorageError> + From<Interrupted>>(
    series: &S,
    bounds: TimeBounds,
    control: &Control,
    account: &QueryAccounting,
    mut visit: impl for<'a> FnMut(SampleRef<'a>) -> Result<std::ops::ControlFlow<()>, E>,
) -> Result<std::ops::ControlFlow<()>, E> {
    walk(
        series,
        bounds,
        WalkStart::Seek(bounds.start_ms),
        control,
        account,
        |sample| {
            visit(sample).map(|action| {
                if action.is_break() {
                    CursorAction::Stop
                } else {
                    CursorAction::Next
                }
            })
        },
    )
}

#[derive(Clone, Copy)]
pub(crate) enum CursorAction {
    Next,
    Seek(i64),
    SeekInitial(i64),
    Stop,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(crate) enum CursorOrigin {
    InitialNext,
    Next,
    SeekLanding,
}

pub(crate) enum WalkStart<'a> {
    Next,
    Seek(i64),
    Probe(&'a mut Option<StorageError>),
}

pub(crate) fn walk<S: Series, E: From<StorageError> + From<Interrupted>>(
    series: &S,
    bounds: TimeBounds,
    start: WalkStart<'_>,
    control: &Control,
    account: &QueryAccounting,
    mut visit: impl for<'a> FnMut(SampleRef<'a>) -> Result<CursorAction, E>,
) -> Result<std::ops::ControlFlow<()>, E> {
    walk_observed(
        series,
        bounds,
        start,
        control,
        account,
        false,
        |sample, _| visit(sample),
    )
}

pub(crate) fn walk_observed<S: Series, E: From<StorageError> + From<Interrupted>>(
    series: &S,
    bounds: TimeBounds,
    start: WalkStart<'_>,
    control: &Control,
    account: &QueryAccounting,
    local_seeks: bool,
    mut visit: impl for<'a> FnMut(SampleRef<'a>, CursorOrigin) -> Result<CursorAction, E>,
) -> Result<std::ops::ControlFlow<()>, E> {
    walk_observed_inner(
        series,
        bounds,
        start,
        control,
        account,
        local_seeks,
        |sample, origin, _| visit(sample, origin),
    )
}

#[cfg(test)]
pub(crate) fn walk_scheduled<S: Series, E: From<StorageError> + From<Interrupted>>(
    series: &S,
    bounds: TimeBounds,
    start: WalkStart<'_>,
    control: &Control,
    account: &QueryAccounting,
    mut visit: impl for<'a> FnMut(SampleRef<'a>) -> Result<CursorAction, E>,
) -> Result<std::ops::ControlFlow<()>, E> {
    walk_scheduled_pages(series, bounds, start, control, account, |s, _| visit(s))
}

pub(crate) fn walk_scheduled_pages<S: Series, E: From<StorageError> + From<Interrupted>>(
    series: &S,
    bounds: TimeBounds,
    start: WalkStart<'_>,
    control: &Control,
    account: &QueryAccounting,
    mut visit: impl for<'a> FnMut(SampleRef<'a>, i64) -> Result<CursorAction, E>,
) -> Result<std::ops::ControlFlow<()>, E> {
    walk_observed_inner(
        series,
        bounds,
        start,
        control,
        account,
        true,
        |sample, _, interval| visit(sample, interval),
    )
}

fn validate_sample_fields<E: From<StorageError>>(
    time_ms: i64,
    bounds: TimeBounds,
    minimum: i64,
    initial_floor: Option<i64>,
    previous: Option<i64>,
) -> Result<(), E> {
    if time_ms < bounds.start_ms || time_ms > bounds.end_ms {
        return Err(StorageError::Invalid("sample outside cursor bounds").into());
    }
    if time_ms < minimum {
        return Err(StorageError::Invalid("sample before cursor seek target").into());
    }
    if initial_floor.is_some_and(|time| time_ms < time) {
        return Err(StorageError::Invalid("initial seek landed before current sample").into());
    }
    if previous.is_some_and(|time| time_ms <= time) {
        return Err(StorageError::Invalid("sample timestamps are not strictly increasing").into());
    }
    Ok(())
}

pub(crate) fn validate_walk_sample<E: From<StorageError> + From<Interrupted>>(
    sample: SampleRef<'_>,
    bounds: TimeBounds,
    minimum: i64,
    initial_floor: Option<i64>,
    previous: &mut Option<i64>,
    stride: &mut ControlStride<'_>,
    account: &QueryAccounting,
) -> Result<(), E> {
    stride.tick()?;
    validate_sample_fields::<E>(sample.time_ms, bounds, minimum, initial_floor, *previous)?;
    *previous = Some(sample.time_ms);
    account.work(1);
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
        None,
        previous,
    )?;
    row.work(1);
    Ok(())
}

/// Validation and seek origin shared by storage and streaming page walks.
pub(crate) struct PageWalk {
    bounds: TimeBounds,
    minimum: i64,
    initial_floor: Option<i64>,
    previous: Option<i64>,
    origin: CursorOrigin,
}

impl PageWalk {
    pub(crate) fn new(bounds: TimeBounds) -> Self {
        Self {
            bounds,
            minimum: bounds.start_ms,
            initial_floor: None,
            previous: None,
            origin: CursorOrigin::InitialNext,
        }
    }

    pub(crate) fn after_seek(&mut self, time_ms: i64) {
        self.minimum = time_ms.max(self.bounds.start_ms);
        self.origin = CursorOrigin::SeekLanding;
    }

    pub(crate) fn visit<E: From<StorageError> + From<Interrupted>>(
        &mut self,
        samples: PageSamples<'_>,
        local_seeks: bool,
        control: &Control,
        account: &QueryAccounting,
        visit: impl for<'a> FnMut(SampleRef<'a>, CursorOrigin, i64) -> Result<CursorAction, E>,
    ) -> Result<CursorAction, E> {
        self.visit_range(
            samples,
            0..samples.len(),
            local_seeks,
            control,
            account,
            visit,
        )
    }

    pub(crate) fn visit_range<E: From<StorageError> + From<Interrupted>>(
        &mut self,
        samples: PageSamples<'_>,
        range: std::ops::Range<usize>,
        local_seeks: bool,
        control: &Control,
        account: &QueryAccounting,
        mut visit: impl for<'a> FnMut(SampleRef<'a>, CursorOrigin, i64) -> Result<CursorAction, E>,
    ) -> Result<CursorAction, E> {
        if range.start >= range.end || range.end > samples.len() {
            return Err(StorageError::Invalid("invalid cursor page range").into());
        }
        let mut stride = ControlStride::new(control);
        let mut action = CursorAction::Next;
        let rollup_interval_ms = samples.rollup_interval_ms();
        let mut consumed = None;
        let mut tail_validated = false;
        for index in range {
            let sample = samples.sample(index);
            if tail_validated {
                stride.tick()?;
                account.work(1);
            } else {
                validate_walk_sample::<E>(
                    sample,
                    self.bounds,
                    self.minimum,
                    self.initial_floor,
                    &mut self.previous,
                    &mut stride,
                    account,
                )?;
            }
            if local_seeks
                && let CursorAction::Seek(target) = action
                && sample.time_ms >= target
            {
                action = CursorAction::Next;
                self.origin = CursorOrigin::SeekLanding;
            }
            if matches!(action, CursorAction::Next) {
                let initial = self.origin == CursorOrigin::InitialNext;
                action = visit(sample, self.origin, rollup_interval_ms)?;
                self.origin = CursorOrigin::Next;
                consumed = Some(sample.time_ms);
                if let CursorAction::Seek(target) = action
                    && target <= sample.time_ms
                {
                    return Err(StorageError::Invalid("nonadvancing cursor seek").into());
                }
                if let CursorAction::SeekInitial(target) = action
                    && (!initial || target > sample.time_ms)
                {
                    return Err(StorageError::Invalid("invalid initial current seek").into());
                }
                if local_seeks && matches!(action, CursorAction::Seek(_)) && !tail_validated {
                    // Preserve tail validation before advancing to another logical point.
                    for remaining in index + 1..samples.len() {
                        validate_walk_sample::<E>(
                            samples.sample(remaining),
                            self.bounds,
                            self.minimum,
                            self.initial_floor,
                            &mut self.previous,
                            &mut stride,
                            account,
                        )?;
                    }
                    tail_validated = true;
                }
            }
        }
        // A seek may revisit the validated but semantically unread tail.
        match action {
            CursorAction::Seek(_) => self.previous = consumed,
            CursorAction::SeekInitial(_) => {
                self.previous = None;
                self.initial_floor = consumed;
            }
            CursorAction::Next | CursorAction::Stop => (),
        }
        Ok(action)
    }
}

#[allow(clippy::too_many_arguments)]
fn walk_observed_inner<S: Series, E: From<StorageError> + From<Interrupted>>(
    series: &S,
    bounds: TimeBounds,
    start: WalkStart<'_>,
    control: &Control,
    account: &QueryAccounting,
    local_seeks: bool,
    mut visit: impl for<'a> FnMut(SampleRef<'a>, CursorOrigin, i64) -> Result<CursorAction, E>,
) -> Result<std::ops::ControlFlow<()>, E> {
    let _control_observation = control.observe(account);
    control.check_now()?;
    account.provider_call();
    let cursor = series
        .cursor(bounds, control)
        .map_err(|error| error.accounted(account))?;
    let resources = cursor.resources();
    let mut cursor = ResourceOwner::new(cursor, resources, account);
    let maximum = cursor.value.max_page_samples();
    if maximum == 0 {
        return Err(StorageError::Invalid("zero cursor page size").into());
    }
    let mut walk = PageWalk::new(bounds);
    let (mut seek, mut initial_failure) = match start {
        WalkStart::Next => (None, None),
        WalkStart::Seek(target) => (Some(target), None),
        WalkStart::Probe(failure) => (None, Some(failure)),
    };
    let mut first = true;
    loop {
        if let Some(target) = seek.take() {
            control.check_now()?;
            account.provider_call();
            let outcome = cursor
                .value
                .seek(target, control)
                .map_err(|error| error.accounted(account));
            cursor.lease.update(cursor.value.resources());
            outcome?;
            walk.after_seek(target);
        }
        control.check_now()?;
        account.provider_call();
        let mut resources = cursor.value.resources();
        let page = match cursor
            .value
            .next(control, &mut resources)
            .map_err(|error| error.accounted(account))
        {
            Ok(Some(page)) => page,
            Ok(None) => {
                cursor.lease.update(resources);
                break;
            }
            Err(error) => {
                cursor.lease.update(resources);
                if first
                    && matches!(error, StorageError::Provider(_))
                    && let Some(failure) = initial_failure.as_deref_mut()
                {
                    *failure = Some(error);
                    break;
                }
                return Err(error.into());
            }
        };
        first = false;
        cursor.lease.update(resources);
        if page.resources != resources {
            return Err(StorageError::Invalid("inconsistent page resource snapshot").into());
        }
        if page.samples.is_empty() || page.samples.len() > maximum {
            return Err(StorageError::Invalid("invalid cursor page size").into());
        }
        if !matches!(page.samples, PageSamples::Adapted(_)) {
            account.page(page.samples.len());
        }
        let mut borrow = account.hold(MemoryKind::BorrowedView, 0);
        page_bytes(page.samples, account, &mut borrow)?;
        match walk.visit(page.samples, local_seeks, control, account, &mut visit)? {
            CursorAction::Next => (),
            CursorAction::Seek(target) | CursorAction::SeekInitial(target) => seek = Some(target),
            CursorAction::Stop => {
                return Ok(std::ops::ControlFlow::Break(()));
            }
        }
    }
    Ok(std::ops::ControlFlow::Continue(()))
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
    use crate::{
        base::accounting::EngineAccounting,
        histogram::{FloatHistogramRef, Span},
    };

    #[test]
    fn accounted_page_cursor_resumes_forward_after_a_replay() {
        use crate::{
            model::point::Row,
            model::value::{Sample, SampleValue},
            testing::test_storage::GeneratedSeries,
        };

        let control = Control::default();
        for page_size in [1, 2] {
            let series = GeneratedSeries::new(2, page_size, |i| Sample {
                time_ms: [1000, 4000][i],
                start_time_ms: 0,
                value: SampleValue::Float(1.0),
            });
            let bounds = TimeBounds {
                start_ms: 1000,
                end_ms: 5000,
            };
            let mut cursor = legacy_vector_cursor(&series, bounds, &control).unwrap();
            let account = EngineAccounting::default().query();
            let mut row = Row::new(&control, &account);
            assert!(matches!(cursor.next_with(1000, &mut row).unwrap(),
                             CursorNext::Point(p) if p.sample.time_ms == 1000));
            assert!(matches!(
                cursor.next_with(2000, &mut row).unwrap(),
                CursorNext::BeforeNext
            ));
            cursor.window_with(1000, &mut row).unwrap();
            assert!(matches!(cursor.window_next_with(1000, &mut row).unwrap(),
                             CursorNext::Point(p) if p.sample.time_ms == 1000));
            // The forward position still has 4000 as its unconsumed successor.
            assert!(
                matches!(
                    cursor.next_with(3000, &mut row).unwrap(),
                    CursorNext::BeforeNext
                ),
                "page size {page_size}"
            );
            assert!(matches!(cursor.next_with(4000, &mut row).unwrap(),
                             CursorNext::Point(p) if p.sample.time_ms == 4000));
            assert!(matches!(
                cursor.next_with(5000, &mut row).unwrap(),
                CursorNext::End
            ));
            // Both forward points and the replayed point publish at row completion.
            row.end();
            assert_eq!(account.snapshot().samples_fetched, 3);
            drop(cursor);
            account.snapshot().assert_memory_released();
        }
    }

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
    fn moving_seeks_can_revisit_the_validated_tail_or_reach_eof() {
        use crate::{
            model::value::{Sample, SampleValue},
            testing::test_storage::GeneratedSeries,
        };
        fn sample(index: usize) -> Sample {
            Sample {
                time_ms: 10 * (index as i64 + 1),
                start_time_ms: 0,
                value: SampleValue::Float(index as f64),
            }
        }
        for page_size in [1, 17, 1024] {
            for target in [20, 40, 50] {
                let source = GeneratedSeries::new(4, page_size, sample);
                let account = EngineAccounting::default().query();
                let mut visited = Vec::new();
                let result = walk::<_, StorageError>(
                    &source,
                    TimeBounds {
                        start_ms: 0,
                        end_ms: 100,
                    },
                    WalkStart::Next,
                    &Control::default(),
                    &account,
                    |sample| {
                        visited.push(sample.time_ms);
                        Ok(if sample.time_ms == 10 {
                            CursorAction::Seek(target)
                        } else {
                            CursorAction::Stop
                        })
                    },
                )
                .unwrap();
                assert_eq!(
                    visited,
                    if target == 50 {
                        vec![10]
                    } else {
                        vec![10, target]
                    }
                );
                assert_eq!(result.is_continue(), target == 50);
                assert_eq!(source.counters.next_calls.load(Ordering::Relaxed), 2);
                assert_eq!(source.counters.opened.load(Ordering::Relaxed), 1);
                assert_eq!(source.counters.closed.load(Ordering::Relaxed), 1);
                assert_eq!(source.counters.active.load(Ordering::Relaxed), 0);
                account.snapshot().assert_memory_released();
            }
        }
    }
    #[test]
    fn scheduled_seeks_reuse_the_page_and_preserve_physical_boundary_errors() {
        use crate::{
            model::value::{Sample, SampleValue},
            testing::test_storage::{GeneratedCursor, GeneratedSeries},
        };
        use std::sync::atomic::AtomicUsize;
        struct Source {
            inner: GeneratedSeries,
            seeks: AtomicUsize,
            fail_seek: bool,
        }
        struct Cursor<'a> {
            inner: GeneratedCursor<'a>,
            seeks: &'a AtomicUsize,
            fail_seek: bool,
        }
        impl Series for Source {
            type Owner = crate::storage::TrackResources;
            type Cursor<'a> = Cursor<'a>;
            type Vector<'a> = PageVector<Self::Cursor<'a>>;
            fn label_count(&self) -> usize {
                self.inner.label_count()
            }
            fn label(&self, index: usize) -> LabelRef<'_> {
                self.inner.label(index)
            }
            fn resources(&self) -> ProviderResources {
                self.inner.resources()
            }
            fn cursor(
                &self,
                bounds: TimeBounds,
                control: &Control,
            ) -> Result<Cursor<'_>, StorageError> {
                Ok(Cursor {
                    inner: self.inner.cursor(bounds, control)?,
                    seeks: &self.seeks,
                    fail_seek: self.fail_seek,
                })
            }
            fn vector_cursor(
                &self,
                bounds: TimeBounds,
                control: &Control,
            ) -> Result<Self::Vector<'_>, StorageError> {
                crate::storage::legacy_vector_cursor(self, bounds, control)
            }
        }
        impl SampleCursor for Cursor<'_> {
            type Owner = crate::storage::TrackResources;
            fn resources(&self) -> ProviderResources {
                self.inner.resources()
            }
            fn max_page_samples(&self) -> usize {
                self.inner.max_page_samples()
            }
            fn seek(&mut self, target: i64, control: &Control) -> Result<(), StorageError> {
                self.seeks.fetch_add(1, Ordering::Relaxed);
                control.check()?;
                if self.fail_seek {
                    return Err(StorageError::Provider(
                        b"injected seek failure".to_vec().into(),
                    ));
                }
                self.inner.seek(target, control)
            }
            fn next(
                &mut self,
                control: &Control,
                resources: &mut ProviderResources,
            ) -> Result<Option<SamplePage<'_>>, StorageError> {
                self.inner.next(control, resources)
            }
        }
        fn sample(index: usize) -> Sample {
            Sample {
                time_ms: 10 * (index as i64 + 1),
                start_time_ms: 0,
                value: SampleValue::Float(index as f64),
            }
        }
        for scheduled in [false, true] {
            for page in [1, 17, 1024] {
                for target in [20, 40, 50] {
                    for failure in [None, Some("seek"), Some("next")] {
                        let mut source = Source {
                            inner: GeneratedSeries::new(4, page, sample),
                            seeks: AtomicUsize::new(0),
                            fail_seek: failure == Some("seek"),
                        };
                        if failure == Some("next") {
                            source.inner.fail_page = Some(1);
                        }
                        let account = EngineAccounting::default().query();
                        let control = Control::default();
                        let mut visited = Vec::new();
                        let visit = |point: SampleRef<'_>| {
                            visited.push(point.time_ms);
                            Ok(if point.time_ms == 10 {
                                CursorAction::Seek(target)
                            } else {
                                CursorAction::Stop
                            })
                        };
                        let bounds = TimeBounds {
                            start_ms: 0,
                            end_ms: 100,
                        };
                        let outcome = if scheduled {
                            walk_scheduled::<_, StorageError>(
                                &source,
                                bounds,
                                WalkStart::Next,
                                &control,
                                &account,
                                visit,
                            )
                        } else {
                            walk::<_, StorageError>(
                                &source,
                                bounds,
                                WalkStart::Next,
                                &control,
                                &account,
                                visit,
                            )
                        };
                        let physical = !scheduled || page == 1 || target == 50;
                        if physical && failure.is_some() {
                            let Err(StorageError::Provider(bytes)) = &outcome else {
                                panic!("physical operation must return its error")
                            };
                            assert_eq!(
                                &**bytes,
                                if failure == Some("seek") {
                                    b"injected seek failure".as_slice()
                                } else {
                                    b"injected page failure".as_slice()
                                }
                            );
                            assert_eq!(visited, [10]);
                        } else {
                            assert_eq!(outcome.as_ref().unwrap().is_continue(), target == 50);
                            assert_eq!(
                                visited,
                                if target == 50 {
                                    vec![10]
                                } else {
                                    vec![10, target]
                                }
                            );
                        }
                        assert_eq!(source.seeks.load(Ordering::Relaxed), usize::from(physical));
                        assert_eq!(
                            source.inner.counters.next_calls.load(Ordering::Relaxed),
                            1 + usize::from(physical && failure != Some("seek"))
                        );
                        assert_eq!(source.inner.counters.active.load(Ordering::Relaxed), 0);
                        assert_eq!(
                            source.inner.counters.opened.load(Ordering::Relaxed),
                            source.inner.counters.closed.load(Ordering::Relaxed)
                        );
                        drop(outcome);
                        account.snapshot().assert_memory_released();
                    }
                }
            }
        }
    }
    #[test]
    fn scheduled_page_advancement_checks_cancellation_and_releases_its_borrow() {
        use crate::testing::test_storage::{GeneratedSeries, counter, interrupt_during};
        let source = GeneratedSeries::new(10000, 1024, counter);
        let account = EngineAccounting::default().query();
        let control = Control::default();
        let mut visited = 0;
        let outcome = interrupt_during(&account, &control, || {
            walk_scheduled::<_, StorageError>(
                &source,
                TimeBounds {
                    start_ms: 0,
                    end_ms: 10_000_000,
                },
                WalkStart::Next,
                &control,
                &account,
                |point| {
                    visited += 1;
                    Ok(CursorAction::Seek(point.time_ms + 1))
                },
            )
        });
        assert!(matches!(
            outcome,
            Err(StorageError::Interrupted(Interrupted::Cancelled))
        ));
        assert!(visited > 1 && visited < 10000);
        assert_eq!(source.counters.active.load(Ordering::Relaxed), 0);
        assert_eq!(
            source.counters.opened.load(Ordering::Relaxed),
            source.counters.closed.load(Ordering::Relaxed)
        );
        account.snapshot().assert_memory_released();
    }
    #[test]
    fn unread_tail_validation_preserves_earlier_visitor_errors() {
        use crate::{
            model::value::{Sample, SampleValue},
            testing::test_storage::GeneratedSeries,
        };
        fn sample(index: usize) -> Sample {
            Sample {
                time_ms: [1, 2, 2][index],
                start_time_ms: 0,
                value: SampleValue::Float(1.0),
            }
        }
        for (scheduled, mode) in
            (0..3).flat_map(|mode| [false, true].map(|scheduled| (scheduled, mode)))
        {
            let source = GeneratedSeries::new(3, 17, sample);
            let account = EngineAccounting::default().query();
            let mut visited = 0;
            let result = walk_observed_inner::<_, StorageError>(
                &source,
                TimeBounds {
                    start_ms: 0,
                    end_ms: 10,
                },
                WalkStart::Next,
                &Control::default(),
                &account,
                scheduled,
                |_, _, _| {
                    visited += 1;
                    match mode {
                        0 => Ok(CursorAction::Stop),
                        1 => Ok(CursorAction::Seek(2)),
                        _ => {
                            let mut bytes = AccountedVec::new(&account, MemoryKind::Workspace);
                            bytes.extend_from_slice(b"earlier semantic failure");
                            Err(StorageError::Provider(bytes))
                        }
                    }
                },
            );
            if mode == 2 {
                let Err(StorageError::Provider(bytes)) = result else {
                    panic!("the semantic error must precede the malformed tail")
                };
                assert_eq!(&*bytes, b"earlier semantic failure");
                assert_eq!(
                    account.snapshot().memory[MemoryKind::Workspace as usize].current,
                    bytes.capacity() as u64
                );
            } else {
                assert_eq!(
                    result,
                    Err(StorageError::Invalid(
                        "sample timestamps are not strictly increasing"
                    ))
                );
            }
            assert_eq!(visited, 1);
            assert_eq!(source.counters.next_calls.load(Ordering::Relaxed), 1);
            assert_eq!(source.counters.opened.load(Ordering::Relaxed), 1);
            assert_eq!(source.counters.closed.load(Ordering::Relaxed), 1);
            assert_eq!(source.counters.active.load(Ordering::Relaxed), 0);
            account.snapshot().assert_memory_released();
        }
    }
    #[test]
    fn probe_walk_releases_each_cursor_and_retains_only_error_bytes() {
        use crate::testing::test_storage::{GeneratedSeries, counter};
        for mode in 0..3 {
            let account = EngineAccounting::default().query();
            let mut source = GeneratedSeries::new(usize::from(mode != 0), 17, counter);
            if mode == 2 {
                source.fail_page = Some(0);
            }
            let mut failure = None;
            let outcome = walk::<_, StorageError>(
                &source,
                TimeBounds {
                    start_ms: 0,
                    end_ms: 2000,
                },
                WalkStart::Probe(&mut failure),
                &Control::default(),
                &account,
                |_| Ok(CursorAction::Stop),
            )
            .unwrap();
            match (&failure, mode) {
                // An empty series ends the walk; a sample stops it.
                (None, 0) => assert!(outcome.is_continue()),
                (None, 1) => assert!(outcome.is_break()),
                (Some(StorageError::Provider(bytes)), 2) => {
                    assert_eq!(&**bytes, b"injected page failure");
                    assert_eq!(
                        bytes.context().unwrap().accounting().test_identity(),
                        account.test_identity()
                    );
                    // The latched error is the only memory the probe leaves behind.
                    assert_eq!(
                        account.snapshot().memory[MemoryKind::Workspace as usize].current,
                        bytes.capacity() as u64
                    );
                }
                _ => panic!("unexpected probe status"),
            }
            assert_eq!(source.counters.next_calls.load(Ordering::Relaxed), 1);
            assert_eq!(source.counters.opened.load(Ordering::Relaxed), 1);
            assert_eq!(source.counters.closed.load(Ordering::Relaxed), 1);
            assert_eq!(source.counters.active.load(Ordering::Relaxed), 0);
            for kind in [MemoryKind::ProviderHeld, MemoryKind::BorrowedView] {
                assert_eq!(account.snapshot().memory[kind as usize].current, 0);
            }
            drop((failure, source));
            account.snapshot().assert_memory_released();
        }
    }
    #[test]
    fn standalone_scan_retains_failed_page_bytes_after_releasing_the_cursor() {
        use crate::testing::test_storage::{GeneratedSeries, counter};
        let engine = EngineAccounting::default();
        let account = engine.query();
        let mut source = GeneratedSeries::new(100, 2, counter);
        source.fail_page = Some(2);
        let error = scan(
            &source,
            TimeBounds {
                start_ms: 1000,
                end_ms: 100_000,
            },
            &Control::default(),
            &account,
            |_| Ok(()),
        )
        .unwrap_err();
        let StorageError::Provider(bytes) = &error else {
            panic!("expected the injected page failure")
        };
        assert_eq!(&**bytes, b"injected page failure");
        assert_eq!(
            bytes.context().unwrap().accounting().test_identity(),
            account.test_identity()
        );
        assert_eq!(source.counters.active.load(Ordering::Relaxed), 0);
        let observed = account.snapshot();
        assert_eq!(
            observed.memory[MemoryKind::Workspace as usize].current,
            bytes.capacity() as u64
        );
        assert_eq!(
            observed.memory[MemoryKind::BorrowedView as usize].current,
            0
        );
        assert_eq!(
            observed.memory[MemoryKind::ProviderHeld as usize].current,
            0
        );
        drop(source);
        assert_eq!(&**bytes, b"injected page failure");
        drop(error);
        account.snapshot().assert_memory_released();
        drop(account);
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
    fn standalone_scan_and_rate_scopes_balance_references_on_every_return() {
        use crate::{
            eval::execution::Engine,
            functions::range::float::{RateKind, RateValue, RateWindow, rate},
            testing::test_storage::{GeneratedSeries, counter},
        };
        for owned in [false, true] {
            let engine = Engine::default();
            let account = engine.accounting.query();
            let control = Control {
                cancellation: if owned {
                    engine.cancellation()
                } else {
                    Cancellation::default()
                },
                deadline: None,
            };
            let source = GeneratedSeries::new(2, 1, counter);
            let bounds = TimeBounds {
                start_ms: 1000,
                end_ms: 2000,
            };
            let entry = |observed: crate::base::accounting::QueryObservations| {
                if owned {
                    observed.cancellation_references.engine_owned
                } else {
                    observed.cancellation_references.external
                }
            };
            scan(&source, bounds, &control, &account, |_| {
                assert_eq!(entry(account.snapshot()).current, 1);
                Ok(())
            })
            .unwrap();
            let result = scan_with::<_, StorageError>(&source, bounds, &control, &account, |_| {
                assert_eq!(entry(account.snapshot()).current, 1);
                Err(StorageError::Invalid("synthetic scan callback failure"))
            });
            assert!(matches!(result, Err(StorageError::Invalid(_))));
            control.cancellation.cancel();
            assert_eq!(
                scan(&source, bounds, &control, &account, |_| Ok(())),
                Err(StorageError::Interrupted(Interrupted::Cancelled))
            );
            // Empty rate bounds return before control polling in the source path.
            let result = rate(
                &source,
                RateWindow {
                    start_ms: 0,
                    end_ms: 0,
                    range_ns: 0,
                    start_timestamps: false,
                },
                RateKind::Rate,
                &control,
                &account,
            )
            .unwrap();
            assert_eq!(result.value, RateValue::Empty);
            let observed = entry(account.snapshot());
            assert_eq!(
                (
                    observed.current,
                    observed.peak,
                    observed.acquired,
                    observed.released
                ),
                (0, 1, 4, 4)
            );
            account.snapshot().assert_memory_released();
            drop((account, control));
            engine.accounting.snapshot().assert_memory_released();
        }
    }
    #[test]
    fn stopped_scans_validate_the_complete_returned_page() {
        use crate::{
            model::value::{Sample, SampleValue},
            testing::test_storage::GeneratedSeries,
        };
        fn sample(index: usize) -> Sample {
            Sample {
                time_ms: [1, 2, 2][index],
                start_time_ms: 0,
                value: SampleValue::Float(1.0),
            }
        }
        let source = GeneratedSeries::new(3, 17, sample);
        let account = EngineAccounting::default().query();
        let mut visited = 0;
        let result = scan_until::<_, StorageError>(
            &source,
            TimeBounds {
                start_ms: 0,
                end_ms: 10,
            },
            &Control::default(),
            &account,
            |_| {
                visited += 1;
                Ok(std::ops::ControlFlow::Break(()))
            },
        );
        assert_eq!(
            result,
            Err(StorageError::Invalid(
                "sample timestamps are not strictly increasing"
            ))
        );
        assert_eq!(visited, 1);
        let observed = account.snapshot();
        assert_eq!(observed.samples_fetched, 3);
        account.snapshot().assert_memory_released();
        assert_eq!(
            source
                .counters
                .active
                .load(std::sync::atomic::Ordering::Relaxed),
            0
        );
    }
    #[test]
    fn shared_and_overlapping_page_slices_are_exposed_once() {
        let bounds = [1.0, 2.0, 3.0, 4.0];
        let buckets = [6.0, 7.0];
        let spans = [Span {
            offset: 0,
            length: 2,
        }];
        let histogram = FloatHistogramRef {
            reset_hint: 0,
            schema: -53,
            zero_threshold: 0.0,
            zero_count: 0.0,
            count: 13.0,
            sum: 20.0,
            positive_spans: Some(&spans),
            negative_spans: None,
            positive_buckets: Some(&buckets),
            negative_buckets: None,
            custom_values: Some(&bounds[..3]),
        };
        let views = [
            SampleRef {
                time_ms: 0,
                start_time_ms: 0,
                value: SampleValueRef::FloatHistogram(histogram),
            },
            SampleRef {
                time_ms: 1,
                start_time_ms: 0,
                value: SampleValueRef::FloatHistogram(FloatHistogramRef {
                    custom_values: Some(&bounds[1..]),
                    ..histogram
                }),
            },
        ];
        let engine = EngineAccounting::default();
        let account = engine.query();
        let mut borrow = account.hold(MemoryKind::BorrowedView, 0);
        let bytes = page_bytes(PageSamples::Views(&views), &account, &mut borrow).unwrap();
        assert_eq!(
            bytes,
            size_of_val(&views) as u64
                + size_of_val(&bounds) as u64
                + size_of_val(&buckets) as u64
                + size_of_val(&spans) as u64
        );
        assert_eq!(
            account.snapshot().memory[MemoryKind::Workspace as usize].current,
            0
        );
        assert!(account.snapshot().memory[MemoryKind::Workspace as usize].peak > 0);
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
    fn deadline_expiring_in_a_page_load_stops_the_walk_at_the_next_page() {
        use crate::testing::test_storage::{GeneratedSeries, counter};
        let engine = EngineAccounting::default();
        let account = engine.query();
        let control = Control {
            deadline: Some(Instant::now() + Duration::from_secs(3600)),
            ..Control::default()
        };
        let mut source = GeneratedSeries::new(16 * 200, 16, counter);
        source.expire_position = Some(3);
        let bounds = TimeBounds {
            start_ms: 1000,
            end_ms: 16 * 200 * 1000,
        };
        let mut visited = 0;
        let result = scan(&source, bounds, &control, &account, |_| {
            visited += 1;
            Ok(())
        });
        assert_eq!(
            result,
            Err(StorageError::Interrupted(Interrupted::Deadline))
        );
        // Pages 0 to 3 load; the unconditional check before page 4 sees the expiry.
        assert_eq!(source.counters.next_calls.load(Ordering::Relaxed), 4);
        assert_eq!(visited, 4 * 16);
        clock_reads::notice_latency().unwrap();
        account.snapshot().assert_memory_released();
    }

    #[test]
    fn deadline_expiring_in_a_long_page_stops_the_walk_at_the_stride() {
        use crate::testing::test_storage::{GeneratedSeries, counter};
        let engine = EngineAccounting::default();
        let account = engine.query();
        let control = Control {
            deadline: Some(Instant::now() + Duration::from_secs(3600)),
            ..Control::default()
        };
        let size = 4 * CONTROL_STRIDE as usize;
        let mut source = GeneratedSeries::new(size, size, counter);
        source.expire_position = Some(0);
        let bounds = TimeBounds {
            start_ms: 1000,
            end_ms: size as i64 * 1000,
        };
        let mut visited = 0;
        let result = scan(&source, bounds, &control, &account, |_| {
            visited += 1;
            Ok(())
        });
        assert_eq!(
            result,
            Err(StorageError::Interrupted(Interrupted::Deadline))
        );
        // Per-sample ticks check only cancellation; the stride boundary reads the clock.
        assert_eq!(visited, CONTROL_STRIDE as usize - 1);
        assert_eq!(clock_reads::notice_latency(), Some(1));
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
