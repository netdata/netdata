// SPDX-License-Identifier: GPL-3.0-or-later
use crate::{
    base::accounting::{AccountedVec, AllocationContext, MemoryKind, QueryAccounting},
    frontend::ast::Matcher,
    model::point::Point,
    model::value::{Sample, SampleValue},
    storage::{
        Control, CursorNext, LabelRef, PageSamples, ProviderResources, SampleCursor, SamplePage,
        Series, StorageError, TimeBounds, VectorCursor, matches_checked,
    },
};
use std::{
    collections::BTreeSet,
    sync::{
        Arc,
        atomic::{AtomicUsize, Ordering},
    },
};

#[cfg(test)]
pub(crate) const FULL_LABEL_HASH_COLLISION_VALUES: [&[u8]; 2] = [
    b"Aaaaa\x00\x00\x00\x00\x00\x00\x00\x00",
    b"Bbbbb\x1d\x3c\xa5\x95\x96\x2f\x43\xdd",
];

#[cfg(test)]
pub(crate) mod group_preparation {
    use super::*;
    use crate::{
        frontend::{
            ast::{ParsedExpression, ParserOptions},
            parser,
            selector::Selector,
        },
        model::label_hash,
        model::result::OwnedLabels,
        plan::descriptors::Descriptor,
    };

    pub(crate) type RawLabels = Vec<(Vec<u8>, Vec<u8>)>;
    pub(crate) type RawCase = (
        AccountedVec<Descriptor>,
        Vec<(u64, RawLabels)>,
        Vec<usize>,
        String,
    );

    #[derive(Debug, PartialEq)]
    pub(crate) struct Identity {
        labels: RawLabels,
        buffers: Vec<(usize, usize)>,
        ordinal: usize,
        hash: u64,
        drop_name: bool,
        kinds: u8,
    }

    pub(crate) fn raw(labels: &OwnedLabels) -> RawLabels {
        labels
            .0
            .iter()
            .map(|label| (label.name.to_vec(), label.value.to_vec()))
            .collect()
    }

    pub(crate) fn identities(rows: &[Descriptor]) -> Vec<Identity> {
        rows.iter()
            .map(|row| Identity {
                labels: raw(&row.labels),
                buffers: row
                    .labels
                    .0
                    .iter()
                    .map(|label| (label.name.as_ptr() as usize, label.value.as_ptr() as usize))
                    .collect(),
                ordinal: row.ordinal,
                hash: row.hash,
                drop_name: row.drop_name,
                kinds: row.kinds,
            })
            .collect()
    }

    pub(crate) fn expression(
        source: &str,
        account: &QueryAccounting,
        control: &Control,
    ) -> ParsedExpression {
        let context = AllocationContext::new(account, MemoryKind::Compiled);
        let parsed = parser::parse_in(
            source.as_bytes(),
            ParserOptions {
                experimental_functions: true,
                ..ParserOptions::default()
            },
            |pattern| Selector::compile_checked(pattern, Some(&context), Some(control)),
            Some(account),
            Some(control),
        )
        .unwrap();
        assert!(parsed.errors.is_empty(), "{source}: {:?}", parsed.errors);
        let mut owned = AccountedVec::new(account, MemoryKind::Compiled);
        owned.extend_from_slice(source.as_bytes());
        ParsedExpression {
            source: owned,
            arena: parsed.arena,
            root: parsed.root.unwrap(),
        }
    }

    pub(crate) fn rows(
        raw: Vec<RawLabels>,
        account: &QueryAccounting,
        control: &Control,
    ) -> AccountedVec<Descriptor> {
        let count = raw.len();
        let mut result = AccountedVec::new(account, MemoryKind::Workspace);
        for (position, fields) in raw.into_iter().enumerate() {
            let mut labels = OwnedLabels::new(account, MemoryKind::Workspace);
            for (name, value) in fields {
                labels.push(&name, &value, account, MemoryKind::Workspace);
            }
            let hash = label_hash::full(&labels, control, account).unwrap();
            result.push(Descriptor {
                labels,
                ordinal: 100 + 3 * (count - position),
                hash,
                drop_name: position % 2 == 1,
                kinds: (position % 3 + 1) as u8,
            });
        }
        result
    }

    pub(crate) fn population(
        count: usize,
        width: usize,
        fields: usize,
        unique: bool,
        account: &QueryAccounting,
        control: &Control,
    ) -> AccountedVec<Descriptor> {
        assert!(fields >= 4);
        rows(
            (0..count)
                .rev()
                .map(|index| {
                    let mut labels = vec![
                        (b"__name__".to_vec(), b"m".to_vec()),
                        (b"id".to_vec(), index.to_string().into_bytes()),
                        (
                            b"job".to_vec(),
                            format!(
                                "{}:{:06}",
                                "x".repeat(width),
                                if unique { index } else { 0 }
                            )
                            .into_bytes(),
                        ),
                        (b"pad".to_vec(), vec![b'p'; 16]),
                    ];
                    labels.extend(
                        (4..fields)
                            .map(|field| (format!("tag{field:03}").into_bytes(), vec![b'z'; 64])),
                    );
                    labels
                })
                .collect(),
            account,
            control,
        )
    }

    pub(crate) fn query(operator: &str, fields: usize, without: bool) -> String {
        let grouping = if without {
            format!(
                "without(id,pad{})",
                (4..fields)
                    .map(|field| format!(",tag{field:03}"))
                    .collect::<String>()
            )
        } else {
            "by(job)".into()
        };
        format!(
            "{operator} {grouping}({},m)",
            if operator == "quantile" { "0.5" } else { "2" }
        )
    }

    pub(crate) fn raw_case(
        case: usize,
        reverse: bool,
        account: &QueryAccounting,
        control: &Control,
    ) -> RawCase {
        let fields: &[&[(&[u8], &[u8])]] = &[
            &[(b"a", b"b\xffc\xffd")],
            &[(b"a", b"b"), (b"c", b"d")],
            &[(b"a", b"b\xffc\xffd")],
            &[(b"c", b"d"), (b"a", b"b")],
            &[(b"a", b"")],
            &[],
        ];
        let (grouping, selected, without): (&str, &[&[u8]], bool) = match case {
            0 => ("", &[], false),
            1 => ("by()", &[], false),
            2 => ("by(missing)", &[b"missing"], false),
            3 => ("by(a,c,a)", &[b"a", b"c"], false),
            4 => (
                "by(empty,__type__,__unit__,__name__)",
                &[b"empty", b"__type__", b"__unit__", b"__name__"],
                false,
            ),
            _ => (
                "without(id,empty,__type__,__unit__)",
                &[b"id", b"empty", b"__type__", b"__unit__"],
                true,
            ),
        };
        let mut input = Vec::new();
        for position in 0..6 {
            let index = if reverse { 5 - position } else { position };
            let mut labels = vec![(b"__name__".to_vec(), b"m".to_vec())];
            labels.extend(
                fields[index]
                    .iter()
                    .map(|(name, value)| (name.to_vec(), value.to_vec())),
            );
            labels.extend([
                (b"empty".to_vec(), vec![]),
                (b"__type__".to_vec(), b"counter".to_vec()),
                (b"__unit__".to_vec(), b"bytes".to_vec()),
                (b"id".to_vec(), index.to_string().into_bytes()),
            ]);
            input.push(labels);
        }
        let mut expected = Vec::<(u64, RawLabels)>::new();
        let mut bindings = Vec::new();
        for labels in &input {
            let kept: RawLabels = labels
                .iter()
                .filter(|(name, _)| {
                    if without {
                        name != b"__name__" && !selected.contains(&name.as_slice())
                    } else {
                        selected.contains(&name.as_slice())
                    }
                })
                .cloned()
                .collect();
            let hash = if case <= 1 {
                0
            } else {
                let mut bytes = Vec::new();
                for (name, value) in &kept {
                    bytes.extend_from_slice(name);
                    bytes.push(255);
                    bytes.extend_from_slice(value);
                    bytes.push(255);
                }
                label_hash::bytes(&bytes, control, account).unwrap()
            };
            let position = expected
                .iter()
                .position(|(prior, _)| *prior == hash)
                .unwrap_or_else(|| {
                    expected.push((hash, kept));
                    expected.len() - 1
                });
            bindings.push(position);
        }
        if case == 2 {
            assert_eq!(expected[0].0, 0xef46_db37_51d8_e999);
        }
        if matches!(case, 3 | 5) {
            assert_eq!(expected.len(), 4);
        }
        (
            rows(input, account, control),
            expected,
            bindings,
            grouping.into(),
        )
    }
}

/// Cancels once this thread has charged `remaining` work units, then counts the units charged
/// after the cancellation. Unlike `interrupt_after_work`, it sees streaming row charges when
/// they happen, not when the row is flushed.
struct UnitInterruption {
    remaining: u64,
    after: Option<u64>,
    cancellation: crate::storage::Cancellation,
}
thread_local! {
    static UNIT_INTERRUPTION: std::cell::RefCell<Option<UnitInterruption>> = const { std::cell::RefCell::new(None) };
    static UNIT_TRANSFER: std::cell::Cell<u32> = const { std::cell::Cell::new(0) };
}
pub(crate) fn units_observed(amount: u64) {
    if UNIT_TRANSFER.get() != 0 {
        return;
    }
    UNIT_INTERRUPTION.with_borrow_mut(|entry| {
        let Some(entry) = entry else { return };
        match &mut entry.after {
            Some(after) => *after += amount,
            None if amount >= entry.remaining => {
                entry.after = Some(amount - entry.remaining);
                entry.remaining = 0;
                entry.cancellation.cancel();
            }
            None => entry.remaining -= amount,
        }
    });
}
/// Work moved between counters (row flush and absorb) was observed when it was charged.
pub(crate) struct UnitTransfer;
impl Drop for UnitTransfer {
    fn drop(&mut self) {
        UNIT_TRANSFER.set(UNIT_TRANSFER.get() - 1);
    }
}
pub(crate) fn unit_transfer() -> UnitTransfer {
    UNIT_TRANSFER.set(UNIT_TRANSFER.get() + 1);
    UnitTransfer
}
/// Returns the operation's result and the work charged after the cancellation, if it landed.
pub(crate) fn interrupt_after_units<R>(
    control: &Control,
    remaining: u64,
    operation: impl FnOnce() -> R,
) -> (R, Option<u64>) {
    UNIT_INTERRUPTION.with_borrow_mut(|entry| {
        *entry = Some(UnitInterruption {
            remaining,
            after: None,
            cancellation: control.cancellation.clone(),
        })
    });
    let result = operation();
    let after =
        UNIT_INTERRUPTION.with_borrow_mut(|entry| entry.take().and_then(|entry| entry.after));
    (result, after)
}

struct WorkInterruption {
    query: usize,
    remaining: u64,
    cancellation: crate::storage::Cancellation,
}
thread_local! {
    static WORK_INTERRUPTION: std::cell::RefCell<Option<WorkInterruption>> = const { std::cell::RefCell::new(None) };
}
pub(crate) fn work_observed(account: &QueryAccounting, amount: u64) {
    WORK_INTERRUPTION.with_borrow_mut(|entry| {
        if let Some(entry) = entry
            && entry.query == account.test_identity()
        {
            entry.remaining = entry.remaining.saturating_sub(amount);
            if entry.remaining == 0 {
                entry.cancellation.cancel();
            }
        }
    });
}

pub(crate) fn interrupt_during<R>(
    account: &QueryAccounting,
    control: &Control,
    operation: impl FnOnce() -> R,
) -> R {
    interrupt_after_work(account, control, 8192, operation)
}

pub(crate) fn interrupt_after_work<R>(
    account: &QueryAccounting,
    control: &Control,
    remaining: u64,
    operation: impl FnOnce() -> R,
) -> R {
    struct Restore(Option<WorkInterruption>);
    impl Drop for Restore {
        fn drop(&mut self) {
            WORK_INTERRUPTION.with_borrow_mut(|entry| *entry = self.0.take());
        }
    }
    // Inject at actual observed work, independently of worker scheduling.
    let previous = WORK_INTERRUPTION.with_borrow_mut(|entry| {
        entry.replace(WorkInterruption {
            query: account.test_identity(),
            remaining,
            cancellation: control.cancellation.clone(),
        })
    });
    let _restore = Restore(previous);
    operation()
}

#[cfg(test)]
#[derive(Clone, Copy, Debug, Default, Eq, PartialEq)]
pub(crate) struct SampleOwnerCounts {
    pub created: u64,
    pub released: u64,
}
#[cfg(test)]
struct SampleOwnerObservation {
    query: usize,
    counts: SampleOwnerCounts,
    cancel_on_release: bool,
    cancellation: crate::storage::Cancellation,
}
#[cfg(test)]
thread_local! {
    static SAMPLE_OWNER_OBSERVATION: std::cell::RefCell<Option<SampleOwnerObservation>> = const { std::cell::RefCell::new(None) };
}
#[cfg(test)]
pub(crate) fn observe_sample_owners<R>(
    account: &QueryAccounting,
    control: &Control,
    cancel_on_release: bool,
    operation: impl FnOnce() -> R,
) -> (R, SampleOwnerCounts) {
    struct Restore(Option<SampleOwnerObservation>);
    impl Drop for Restore {
        fn drop(&mut self) {
            SAMPLE_OWNER_OBSERVATION.with_borrow_mut(|entry| *entry = self.0.take());
        }
    }
    let previous = SAMPLE_OWNER_OBSERVATION.with_borrow_mut(|entry| {
        entry.replace(SampleOwnerObservation {
            query: account.test_identity(),
            counts: SampleOwnerCounts::default(),
            cancel_on_release,
            cancellation: control.cancellation.clone(),
        })
    });
    let _restore = Restore(previous);
    let value = operation();
    let counts = SAMPLE_OWNER_OBSERVATION.with_borrow(|entry| entry.as_ref().unwrap().counts);
    (value, counts)
}
#[cfg(test)]
pub(crate) fn sample_owner_created(account: &QueryAccounting) {
    SAMPLE_OWNER_OBSERVATION.with_borrow_mut(|entry| {
        if let Some(entry) = entry
            && entry.query == account.test_identity()
        {
            entry.counts.created += 1;
        }
    });
}
#[cfg(test)]
pub(crate) fn sample_owner_resized(account: &QueryAccounting, previous: u64, next: u64) {
    if previous == 0 || next != 0 {
        return;
    }
    SAMPLE_OWNER_OBSERVATION.with_borrow_mut(|entry| {
        if let Some(entry) = entry
            && entry.query == account.test_identity()
        {
            entry.counts.released += 1;
            if entry.cancel_on_release {
                entry.cancellation.cancel();
            }
        }
    });
}

#[cfg(test)]
struct LabelObservation {
    cancellation: crate::storage::Cancellation,
    cancel_at: Option<usize>,
    reads: usize,
}
#[cfg(test)]
type LabelTransform = for<'a> fn(LabelRef<'a>) -> LabelRef<'a>;
#[cfg(test)]
thread_local! {
    static LABEL_OBSERVATION: std::cell::RefCell<Option<LabelObservation>> = const { std::cell::RefCell::new(None) };
    static LABEL_TRANSFORM: std::cell::Cell<Option<LabelTransform>> = const { std::cell::Cell::new(None) };
}
#[cfg(test)]
pub(crate) fn observe_label_reads<R>(
    control: &Control,
    cancel_at: Option<usize>,
    operation: impl FnOnce() -> R,
) -> (R, usize) {
    struct Restore(Option<LabelObservation>);
    impl Drop for Restore {
        fn drop(&mut self) {
            LABEL_OBSERVATION.with_borrow_mut(|entry| *entry = self.0.take());
        }
    }
    let previous = LABEL_OBSERVATION.with_borrow_mut(|entry| {
        entry.replace(LabelObservation {
            cancellation: control.cancellation.clone(),
            cancel_at,
            reads: 0,
        })
    });
    let _restore = Restore(previous);
    let value = operation();
    let reads = LABEL_OBSERVATION.with_borrow(|entry| entry.as_ref().unwrap().reads);
    (value, reads)
}
#[cfg(test)]
fn label_observed() {
    LABEL_OBSERVATION.with_borrow_mut(|entry| {
        if let Some(entry) = entry {
            entry.reads += 1;
            if entry.cancel_at == Some(entry.reads) {
                entry.cancellation.cancel();
            }
        }
    });
}

#[derive(Default, Debug)]
pub(crate) struct CursorCounts {
    pub opened: AtomicUsize,
    pub closed: AtomicUsize,
    pub active: AtomicUsize,
    pub peak: AtomicUsize,
    pub next_calls: AtomicUsize,
    pub samples_returned: AtomicUsize,
    #[cfg(test)]
    pub peak_pinned_pages: AtomicUsize,
}

pub(crate) struct GeneratedSeries {
    pub count: usize,
    pub page_size: usize,
    pub sample: fn(usize) -> Sample,
    pub seek_index: Option<fn(i64) -> usize>,
    pub counters: Arc<CursorCounts>,
    /// Lifetime next-operation fault used by the original cursor tests.
    pub fail_page: Option<usize>,
    /// Physical page fault that remains stable when a vector replays an earlier interval.
    pub fail_position: Option<usize>,
    #[cfg(test)]
    pub cancel_position: Option<usize>,
    #[cfg(test)]
    pub fail_acquisition: Option<usize>,
    #[cfg(test)]
    pub fail_seek_ms: Option<i64>,
    /// A replay of the vector that starts at this bound fails.
    #[cfg(test)]
    pub fail_window_ms: Option<i64>,
    /// The n-th replay of a vector (from 1) cancels the control it is given.
    #[cfg(test)]
    pub cancel_replay: Option<usize>,
    /// The deadline expires while this page loads; the provider itself does not report it.
    #[cfg(test)]
    pub expire_position: Option<usize>,
    pub failure_message: Option<&'static [u8]>,
    pub fail_open: bool,
    /// Terminal next fails after the opening interval has been consumed.
    pub fail_terminal: bool,
}

impl GeneratedSeries {
    pub(crate) fn new(count: usize, page_size: usize, sample: fn(usize) -> Sample) -> Self {
        Self {
            count,
            page_size,
            sample,
            seek_index: None,
            counters: Arc::new(CursorCounts::default()),
            fail_page: None,
            fail_position: None,
            #[cfg(test)]
            cancel_position: None,
            #[cfg(test)]
            fail_acquisition: None,
            #[cfg(test)]
            fail_seek_ms: None,
            #[cfg(test)]
            fail_window_ms: None,
            #[cfg(test)]
            cancel_replay: None,
            #[cfg(test)]
            expire_position: None,
            failure_message: None,
            fail_open: false,
            fail_terminal: false,
        }
    }

    fn failure_message(&self) -> &'static [u8] {
        self.failure_message.unwrap_or(b"injected page failure")
    }

    fn opened(&self) -> usize {
        let acquisition = self.counters.opened.fetch_add(1, Ordering::Relaxed);
        let active = self.counters.active.fetch_add(1, Ordering::Relaxed) + 1;
        self.counters.peak.fetch_max(active, Ordering::Relaxed);
        acquisition + 1
    }

    /// First index at or after `start` whose timestamp is at or after `time_ms`.
    fn landing(&self, start: usize, time_ms: i64) -> usize {
        let (mut low, mut high) = (start.min(self.count), self.count);
        while low < high {
            let middle = low + (high - low) / 2;
            if (self.sample)(middle).time_ms < time_ms {
                low = middle + 1;
            } else {
                high = middle;
            }
        }
        low
    }
}

pub(crate) struct GeneratedCursor<'a> {
    source: &'a GeneratedSeries,
    bounds: TimeBounds,
    index: usize,
    pages: usize,
    values: Vec<Sample>,
    #[cfg(test)]
    acquisition: usize,
}

/// Bounded-point owner with PGC-style page identities and no decoded page array.
pub(crate) struct GeneratedVector<'a> {
    source: &'a GeneratedSeries,
    opening_end: i64,
    /// Permanent lower bound; nothing below it stays retained.
    from_ms: i64,
    /// First retained point.
    from: usize,
    /// Forward decoder position: the next unread point.
    forward: usize,
    /// Last timestamp the forward decoder delivered.
    to: Option<i64>,
    /// Active replay decoder position and its first member.
    replay: usize,
    replay_first: i64,
    /// The single current point view both decoders borrow.
    decoded: Option<usize>,
    current: Option<Sample>,
    /// PGC ownership: pinned pages and this cursor's page-load ordinal.
    pins: BTreeSet<usize>,
    acquisitions: usize,
    #[cfg(test)]
    acquisition: usize,
    #[cfg(test)]
    replays: usize,
}

impl GeneratedVector<'_> {
    /// Landing search over the retained suffix; the streaming path never seeks.
    fn lower_bound(&self, time_ms: i64) -> usize {
        self.source.landing(self.from, time_ms)
    }

    fn time_at(&self, index: usize) -> Option<i64> {
        (index < self.source.count).then(|| (self.source.sample)(index).time_ms)
    }

    /// Acquire one page. Retained pages stay pinned and are never re-acquired.
    fn load(
        &mut self,
        index: usize,
        control: &Control,
        work: &mut dyn FnMut(u64),
    ) -> Result<(), StorageError> {
        let page = index / self.source.page_size;
        if self.pins.contains(&page) {
            return Ok(());
        }
        #[cfg(test)]
        if self.source.cancel_position == Some(page) {
            control.cancellation.cancel();
        }
        // U5 keeps the cancellation poll at page load, never per sample.
        control.check()?;
        let acquisition = self.acquisitions;
        self.acquisitions += 1;
        self.source
            .counters
            .next_calls
            .fetch_add(1, Ordering::Relaxed);
        if self.source.fail_page == Some(acquisition)
            || self.source.fail_position == Some(page)
            || self.fail_first_acquisition(acquisition)
        {
            return Err(StorageError::Provider(
                self.source.failure_message().to_vec().into(),
            ));
        }
        work(1);
        self.pins.insert(page);
        #[cfg(test)]
        self.source
            .counters
            .peak_pinned_pages
            .fetch_max(self.pins.len(), Ordering::Relaxed);
        Ok(())
    }

    /// Finding that no point follows within the opening bounds is a provider read too: it counts and fails
    /// as a page read at the forward position would. The position past the data is the page after the last.
    fn probe_end(&self) -> Result<(), StorageError> {
        let (count, page_size) = (self.source.count, self.source.page_size);
        let page = if self.forward < count {
            self.forward / page_size
        } else {
            count.div_ceil(page_size)
        };
        self.source
            .counters
            .next_calls
            .fetch_add(1, Ordering::Relaxed);
        if self.source.fail_page == Some(self.acquisitions)
            || self.source.fail_position == Some(page)
            || self.fail_first_acquisition(self.acquisitions)
        {
            return Err(StorageError::Provider(
                self.source.failure_message().to_vec().into(),
            ));
        }
        Ok(())
    }

    #[cfg(test)]
    fn fail_first_acquisition(&self, acquisition: usize) -> bool {
        acquisition == 0 && self.source.fail_acquisition == Some(self.acquisition)
    }

    #[cfg(not(test))]
    fn fail_first_acquisition(&self, _: usize) -> bool {
        false
    }

    /// Retain one decoded point; an already retained successor is never decoded twice.
    fn decode(&mut self, index: usize, work: &mut dyn FnMut(u64)) {
        if self.decoded == Some(index) {
            return;
        }
        self.current = Some((self.source.sample)(index));
        self.decoded = Some(index);
        work(1);
    }

    /// Drop every pinned page that ends below the permanent lower bound.
    fn trim(&mut self, from_ms: i64) {
        let count = self.source.count;
        if count == 0 {
            self.pins.clear();
            return;
        }
        let (page_size, sample) = (self.source.page_size, self.source.sample);
        self.pins.retain(|page| {
            let last = ((page + 1) * page_size).min(count) - 1;
            sample(last).time_ms >= from_ms
        });
    }

    fn point(&self) -> CursorNext<'_> {
        CursorNext::Point(Point {
            sample: self.current.as_ref().expect("decoded point").as_ref(),
            rollup_interval_s: 0,
        })
    }

    fn terminal(&self) -> Result<CursorNext<'_>, StorageError> {
        if self.source.fail_terminal {
            return Err(StorageError::Provider(
                self.source.failure_message().to_vec().into(),
            ));
        }
        Ok(CursorNext::End)
    }

    fn next_impl(
        &mut self,
        until_ms: i64,
        control: &Control,
        work: &mut dyn FnMut(u64),
    ) -> Result<CursorNext<'_>, StorageError> {
        let Some(time_ms) = self.time_at(self.forward) else {
            self.probe_end()?;
            return self.terminal();
        };
        if time_ms > self.opening_end {
            self.probe_end()?;
            return self.terminal();
        }
        self.load(self.forward, control, &mut *work)?;
        self.decode(self.forward, &mut *work);
        if time_ms > until_ms {
            // Interior-empty: the decoded successor stays in the forward decoder.
            return Ok(CursorNext::BeforeNext);
        }
        self.to = Some(time_ms);
        self.forward += 1;
        self.source
            .counters
            .samples_returned
            .fetch_add(1, Ordering::Relaxed);
        Ok(self.point())
    }

    fn release_impl(
        &mut self,
        from_ms: i64,
        control: &Control,
        work: &mut dyn FnMut(u64),
    ) -> Result<(), StorageError> {
        if from_ms < self.from_ms {
            return Ok(());
        }
        // An identical release still advances a forward decoder that lags the lower bound.
        let target = self.lower_bound(from_ms);
        // The point at from_ms stays unconsumed; unread points below it are discarded.
        let mut forward = self.forward;
        while forward < target {
            self.load(forward, control, &mut *work)?;
            forward += 1;
        }
        // Commit the new lower snapshot only after the whole advance succeeded.
        self.forward = forward;
        self.from = target;
        self.from_ms = from_ms;
        self.replay = target;
        if self.decoded.is_some_and(|index| index < target) {
            self.decoded = None;
            self.current = None;
        }
        self.trim(from_ms);
        Ok(())
    }

    fn window_impl(&mut self, first_ms: i64, control: &Control) -> Result<(), StorageError> {
        #[cfg(test)]
        {
            self.replays += 1;
            if self.source.cancel_replay == Some(self.replays) {
                control.cancellation.cancel();
            }
        }
        #[cfg(test)]
        if self.source.fail_window_ms == Some(first_ms) {
            return Err(StorageError::Provider(
                self.source.failure_message().to_vec().into(),
            ));
        }
        if first_ms < self.from_ms {
            return Err(StorageError::Invalid("replay before retained lower bound"));
        }
        self.replay = self.from;
        self.replay_first = first_ms;
        Ok(())
    }

    fn window_next_impl(
        &mut self,
        until_ms: i64,
        control: &Control,
        work: &mut dyn FnMut(u64),
    ) -> Result<CursorNext<'_>, StorageError> {
        let Some(to) = self.to else {
            return Ok(CursorNext::End);
        };
        let mut replay = self.replay;
        while let Some(time_ms) = self.time_at(replay) {
            if time_ms >= self.replay_first {
                break;
            }
            self.load(replay, control, &mut *work)?;
            replay += 1;
        }
        self.replay = replay;
        let Some(time_ms) = self.time_at(replay) else {
            return Ok(CursorNext::End);
        };
        if time_ms > to || time_ms > until_ms {
            return Ok(CursorNext::End);
        }
        self.load(replay, control, &mut *work)?;
        self.decode(replay, &mut *work);
        self.replay = replay + 1;
        self.source
            .counters
            .samples_returned
            .fetch_add(1, Ordering::Relaxed);
        Ok(self.point())
    }
}

impl VectorCursor for GeneratedVector<'_> {
    type Owner = crate::storage::TrackResources;

    fn resources(&self) -> ProviderResources {
        let mut bytes = size_of::<Self>();
        if let Some(sample) = &self.current {
            let (buffers, bounds) = histogram_buffers(&sample.value);
            bytes += buffers;
            if let Some(bounds) = bounds {
                bytes += size_of_val(bounds);
            }
        }
        ProviderResources {
            held_bytes: bytes as u64,
            shared_cache_bytes: (self.pins.len() * self.source.page_size * size_of::<Sample>())
                as u64,
        }
    }

    fn next(&mut self, until_ms: i64, control: &Control) -> Result<CursorNext<'_>, StorageError> {
        self.next_impl(until_ms, control, &mut |_| {})
    }

    fn next_with(
        &mut self,
        until_ms: i64,
        row: &mut crate::model::point::Row,
    ) -> Result<CursorNext<'_>, StorageError> {
        let control = row.control;
        let mut charge = |amount: u64| row.work(amount);
        let next = self.next_impl(until_ms, control, &mut charge)?;
        if matches!(next, CursorNext::Point(_)) {
            row.account.samples_fetched(1);
        }
        Ok(next)
    }

    fn release(&mut self, from_ms: i64, control: &Control) -> Result<(), StorageError> {
        self.release_impl(from_ms, control, &mut |_| {})
    }

    fn release_with(
        &mut self,
        from_ms: i64,
        row: &mut crate::model::point::Row,
    ) -> Result<(), StorageError> {
        let control = row.control;
        let mut charge = |amount: u64| row.work(amount);
        self.release_impl(from_ms, control, &mut charge)
    }

    fn window(&mut self, first_ms: i64, control: &Control) -> Result<(), StorageError> {
        self.window_impl(first_ms, control)
    }

    fn window_next(
        &mut self,
        until_ms: i64,
        control: &Control,
    ) -> Result<CursorNext<'_>, StorageError> {
        self.window_next_impl(until_ms, control, &mut |_| {})
    }

    fn window_next_with(
        &mut self,
        until_ms: i64,
        row: &mut crate::model::point::Row,
    ) -> Result<CursorNext<'_>, StorageError> {
        let control = row.control;
        let mut charge = |amount: u64| row.work(amount);
        let next = self.window_next_impl(until_ms, control, &mut charge)?;
        if matches!(next, CursorNext::Point(_)) {
            row.account.samples_fetched(1);
        }
        Ok(next)
    }
}

impl Drop for GeneratedVector<'_> {
    fn drop(&mut self) {
        self.source.counters.closed.fetch_add(1, Ordering::Relaxed);
        self.source.counters.active.fetch_sub(1, Ordering::Relaxed);
    }
}

impl Series for GeneratedSeries {
    type Owner = crate::storage::TrackResources;
    type Cursor<'a> = GeneratedCursor<'a>;
    type Vector<'a> = GeneratedVector<'a>;
    fn label_count(&self) -> usize {
        0
    }
    fn label(&self, _: usize) -> LabelRef<'_> {
        panic!("unlabelled generated series")
    }
    fn resources(&self) -> ProviderResources {
        ProviderResources::default()
    }
    fn cursor(
        &self,
        bounds: TimeBounds,
        control: &Control,
    ) -> Result<Self::Cursor<'_>, StorageError> {
        control.check()?;
        if self.fail_open {
            return Err(StorageError::Provider(
                self.failure_message().to_vec().into(),
            ));
        }
        let acquisition = self.opened();
        Ok(GeneratedCursor {
            source: self,
            bounds,
            index: 0,
            pages: 0,
            values: Vec::with_capacity(self.page_size),
            #[cfg(test)]
            acquisition,
        })
    }
    fn vector_cursor(
        &self,
        bounds: TimeBounds,
        control: &Control,
    ) -> Result<Self::Vector<'_>, StorageError> {
        control.check()?;
        if self.fail_open {
            return Err(StorageError::Provider(
                self.failure_message().to_vec().into(),
            ));
        }
        let acquisition = self.opened();
        let mut vector = GeneratedVector {
            source: self,
            opening_end: bounds.end_ms,
            from_ms: bounds.start_ms,
            from: 0,
            forward: 0,
            to: None,
            replay: 0,
            replay_first: bounds.start_ms,
            decoded: None,
            current: None,
            pins: BTreeSet::new(),
            acquisitions: 0,
            #[cfg(test)]
            acquisition,
            #[cfg(test)]
            replays: 0,
        };
        // The landing reads the generator: a generator that panics does so with the cursor open.
        let start = self.landing(0, bounds.start_ms);
        (vector.from, vector.forward, vector.replay) = (start, start, start);
        Ok(vector)
    }
}

impl SampleCursor for GeneratedCursor<'_> {
    type Owner = crate::storage::TrackResources;
    fn resources(&self) -> ProviderResources {
        let mut bytes = self.values.capacity() * size_of::<Sample>();
        for (index, sample) in self.values.iter().enumerate() {
            let (buffers, bounds) = histogram_buffers(&sample.value);
            bytes += buffers;
            if let Some(bounds) = bounds
                && !self.values[..index].iter().any(|previous| {
                    histogram_buffers(&previous.value)
                        .1
                        .is_some_and(|other| std::ptr::eq(bounds, other))
                })
            {
                bytes += size_of_val(bounds);
            }
        }
        ProviderResources {
            held_bytes: bytes as u64,
            shared_cache_bytes: 0,
        }
    }
    fn max_page_samples(&self) -> usize {
        self.source.page_size
    }
    fn seek(&mut self, time_ms: i64, control: &Control) -> Result<(), StorageError> {
        control.check()?;
        #[cfg(test)]
        if self.source.fail_seek_ms == Some(time_ms) {
            return Err(StorageError::Provider(
                self.source.failure_message().to_vec().into(),
            ));
        }
        self.values.clear();
        if let Some(seek_index) = self.source.seek_index {
            self.index = seek_index(time_ms).min(self.source.count);
            return Ok(());
        }
        self.index = self.source.landing(0, time_ms);
        Ok(())
    }
    fn next(
        &mut self,
        control: &Control,
        resources: &mut ProviderResources,
    ) -> Result<Option<SamplePage<'_>>, StorageError> {
        *resources = self.resources();
        control.check()?;
        self.source
            .counters
            .next_calls
            .fetch_add(1, Ordering::Relaxed);
        self.values.clear();
        *resources = self.resources();
        let position = if self.index == self.source.count {
            self.index.div_ceil(self.source.page_size)
        } else {
            self.index / self.source.page_size
        };
        #[cfg(test)]
        if self.source.cancel_position == Some(position) {
            control.cancellation.cancel();
            control.check()?;
        }
        #[cfg(test)]
        if self.source.expire_position == Some(position) {
            crate::storage::clock_reads::expire_after(0);
        }
        let fail_page = self.source.fail_page == Some(self.pages)
            || self.source.fail_position == Some(position);
        #[cfg(test)]
        let fail_page = fail_page
            || (self.pages == 0 && self.source.fail_acquisition == Some(self.acquisition));
        if fail_page {
            return Err(StorageError::Provider(
                self.source.failure_message().to_vec().into(),
            ));
        }
        while self.index < self.source.count && self.values.len() < self.source.page_size {
            let sample = (self.source.sample)(self.index);
            self.index += 1;
            if sample.time_ms > self.bounds.end_ms {
                break;
            }
            if sample.time_ms >= self.bounds.start_ms {
                self.values.push(sample);
            }
        }
        if self.values.is_empty() {
            if self.source.fail_terminal {
                return Err(StorageError::Provider(
                    self.source.failure_message().to_vec().into(),
                ));
            }
            return Ok(None);
        }
        self.pages += 1;
        self.source
            .counters
            .samples_returned
            .fetch_add(self.values.len(), Ordering::Relaxed);
        *resources = self.resources();
        Ok(Some(SamplePage {
            resources: self.resources(),
            samples: PageSamples::Samples(&self.values),
        }))
    }
}

fn histogram_buffers(value: &SampleValue) -> (usize, Option<&[f64]>) {
    let (positive_spans, negative_spans, positive, negative, bounds) = match value {
        SampleValue::Float(_) => return (0, None),
        SampleValue::FloatHistogram(h) => (
            h.positive_spans.as_ref().map_or(0, |v| v.capacity()),
            h.negative_spans.as_ref().map_or(0, |v| v.capacity()),
            h.positive_buckets.as_ref().map_or(0, |v| v.capacity()),
            h.negative_buckets.as_ref().map_or(0, |v| v.capacity()),
            h.custom_values.as_deref(),
        ),
        SampleValue::IntegerHistogram(h) => (
            h.positive_spans.as_ref().map_or(0, Vec::capacity),
            h.negative_spans.as_ref().map_or(0, Vec::capacity),
            h.positive_buckets.as_ref().map_or(0, Vec::capacity),
            h.negative_buckets.as_ref().map_or(0, Vec::capacity),
            h.custom_values.as_deref(),
        ),
    };
    let spans = positive_spans + negative_spans;
    (
        spans * size_of::<crate::histogram::Span>() + (positive + negative) * size_of::<f64>(),
        bounds,
    )
}

impl Drop for GeneratedCursor<'_> {
    fn drop(&mut self) {
        self.source.counters.closed.fetch_add(1, Ordering::Relaxed);
        self.source.counters.active.fetch_sub(1, Ordering::Relaxed);
    }
}

/// A provider operation of a `ScriptedSeries` cursor: cursors are numbered from 1 in opening order, the
/// reads of one cursor from 0.
#[cfg(test)]
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(crate) enum VectorOperation {
    Open(usize),
    Next(usize, usize),
    Release(usize, i64),
    Window(usize, i64),
    WindowNext(usize, usize),
    Close(usize),
}

/// A generated series that records every provider operation of its cursors and can fail or cancel at
/// one of them. A failing operation is recorded and does not reach the generated cursor.
#[cfg(test)]
pub(crate) struct ScriptedSeries {
    pub source: GeneratedSeries,
    pub failure: Option<VectorOperation>,
    pub cancel_at: Option<VectorOperation>,
    pub cancellation: crate::storage::Cancellation,
    pub message: &'static [u8],
    pub operations: std::cell::RefCell<Vec<VectorOperation>>,
}

#[cfg(test)]
impl ScriptedSeries {
    pub(crate) fn new(source: GeneratedSeries, control: &Control, message: &'static [u8]) -> Self {
        Self {
            source,
            failure: None,
            cancel_at: None,
            cancellation: control.cancellation.clone(),
            message,
            operations: std::cell::RefCell::new(Vec::new()),
        }
    }

    fn observe(&self, operation: VectorOperation) -> Result<(), StorageError> {
        self.operations.borrow_mut().push(operation);
        if self.cancel_at == Some(operation) {
            self.cancellation.cancel();
        }
        if self.failure == Some(operation) {
            return Err(StorageError::Provider(self.message.to_vec().into()));
        }
        Ok(())
    }
}

/// The first read of a pass over one window: the forward read's first `Next`, then for each later pass the
/// first `WindowNext` after its `Window`.
#[cfg(test)]
pub(crate) fn pass_first_read(operations: &[VectorOperation], pass: usize) -> VectorOperation {
    let mut passes = 0;
    let mut started = false;
    for &operation in operations {
        match operation {
            VectorOperation::Next(..) if !started => {
                started = true;
                passes += 1;
                if passes == pass {
                    return operation;
                }
            }
            VectorOperation::Window(..) => passes += 1,
            VectorOperation::WindowNext(..) if passes == pass => return operation,
            _ => {}
        }
    }
    panic!("pass {pass} reads no point")
}

#[cfg(test)]
pub(crate) struct ScriptedVector<'a> {
    inner: GeneratedVector<'a>,
    owner: &'a ScriptedSeries,
    ordinal: usize,
    next_calls: usize,
    window_next_calls: usize,
}

#[cfg(test)]
impl ScriptedVector<'_> {
    fn next_operation(&mut self) -> VectorOperation {
        self.next_calls += 1;
        VectorOperation::Next(self.ordinal, self.next_calls - 1)
    }
    fn window_next_operation(&mut self) -> VectorOperation {
        self.window_next_calls += 1;
        VectorOperation::WindowNext(self.ordinal, self.window_next_calls - 1)
    }
}

#[cfg(test)]
impl VectorCursor for ScriptedVector<'_> {
    type Owner = crate::storage::TrackResources;

    fn resources(&self) -> ProviderResources {
        self.inner.resources()
    }

    fn next(&mut self, until_ms: i64, control: &Control) -> Result<CursorNext<'_>, StorageError> {
        let operation = self.next_operation();
        self.owner.observe(operation)?;
        self.inner.next(until_ms, control)
    }

    fn next_with(
        &mut self,
        until_ms: i64,
        row: &mut crate::model::point::Row,
    ) -> Result<CursorNext<'_>, StorageError> {
        let operation = self.next_operation();
        self.owner.observe(operation)?;
        self.inner.next_with(until_ms, row)
    }

    fn release(&mut self, from_ms: i64, control: &Control) -> Result<(), StorageError> {
        self.owner
            .observe(VectorOperation::Release(self.ordinal, from_ms))?;
        self.inner.release(from_ms, control)
    }

    fn release_with(
        &mut self,
        from_ms: i64,
        row: &mut crate::model::point::Row,
    ) -> Result<(), StorageError> {
        self.owner
            .observe(VectorOperation::Release(self.ordinal, from_ms))?;
        self.inner.release_with(from_ms, row)
    }

    fn window(&mut self, first_ms: i64, control: &Control) -> Result<(), StorageError> {
        self.owner
            .observe(VectorOperation::Window(self.ordinal, first_ms))?;
        self.inner.window(first_ms, control)
    }

    fn window_with(
        &mut self,
        first_ms: i64,
        row: &mut crate::model::point::Row,
    ) -> Result<(), StorageError> {
        self.owner
            .observe(VectorOperation::Window(self.ordinal, first_ms))?;
        self.inner.window_with(first_ms, row)
    }

    fn window_next(
        &mut self,
        until_ms: i64,
        control: &Control,
    ) -> Result<CursorNext<'_>, StorageError> {
        let operation = self.window_next_operation();
        self.owner.observe(operation)?;
        self.inner.window_next(until_ms, control)
    }

    fn window_next_with(
        &mut self,
        until_ms: i64,
        row: &mut crate::model::point::Row,
    ) -> Result<CursorNext<'_>, StorageError> {
        let operation = self.window_next_operation();
        self.owner.observe(operation)?;
        self.inner.window_next_with(until_ms, row)
    }
}

#[cfg(test)]
impl Drop for ScriptedVector<'_> {
    fn drop(&mut self) {
        self.owner
            .observe(VectorOperation::Close(self.ordinal))
            .unwrap();
    }
}

#[cfg(test)]
impl Series for ScriptedSeries {
    type Owner = crate::storage::TrackResources;
    type Cursor<'a> = GeneratedCursor<'a>;
    type Vector<'a> = ScriptedVector<'a>;
    fn label_count(&self) -> usize {
        0
    }
    fn label(&self, _: usize) -> LabelRef<'_> {
        panic!("unlabelled scripted series")
    }
    fn resources(&self) -> ProviderResources {
        ProviderResources::default()
    }
    fn cursor(
        &self,
        bounds: TimeBounds,
        control: &Control,
    ) -> Result<Self::Cursor<'_>, StorageError> {
        self.source.cursor(bounds, control)
    }
    fn vector_cursor(
        &self,
        bounds: TimeBounds,
        control: &Control,
    ) -> Result<Self::Vector<'_>, StorageError> {
        let ordinal = self.source.counters.opened.load(Ordering::Relaxed) + 1;
        self.observe(VectorOperation::Open(ordinal))?;
        Ok(ScriptedVector {
            inner: self.source.vector_cursor(bounds, control)?,
            owner: self,
            ordinal,
            next_calls: 0,
            window_next_calls: 0,
        })
    }
}

pub(crate) fn counter(index: usize) -> Sample {
    Sample {
        time_ms: (index as i64 + 1) * 1000,
        start_time_ms: 0,
        value: SampleValue::Float(index as f64 + 1.0),
    }
}

#[cfg(test)]
pub(crate) fn adjacent_counter(index: usize) -> Sample {
    Sample {
        value: SampleValue::Float(f64::from_bits(0x3ff0_0000_0000_0000 + index as u64 % 2)),
        ..counter(index)
    }
}

#[cfg(test)]
pub(crate) fn subnormal_counter(index: usize) -> Sample {
    Sample {
        value: SampleValue::Float(f64::from_bits(index as u64 + 1)),
        ..counter(index)
    }
}

#[cfg(test)]
pub(crate) fn prefix_ladder(index: usize) -> Sample {
    let position = index % 17;
    Sample {
        value: SampleValue::Float(if position == 0 {
            0.0
        } else {
            f64::from_bits(1 << (4 * (position - 1)))
        }),
        ..counter(index)
    }
}

#[cfg(test)]
pub(crate) fn mad_prefix_ladder(index: usize) -> Sample {
    let position = index % 35;
    Sample {
        // A strict zero majority makes both deviation medians retain the full ladder.
        value: SampleValue::Float(if position < 19 {
            0.0
        } else {
            f64::from_bits(1 << (4 * (position - 19)))
        }),
        ..counter(index)
    }
}

#[cfg(test)]
pub(crate) fn two_classes(index: usize) -> Sample {
    Sample {
        value: SampleValue::Float(if index.is_multiple_of(2) { 1.0 } else { 2.0 }),
        ..counter(index)
    }
}

#[derive(Default)]
pub(crate) struct FixtureCounts {
    pub scopes_opened: AtomicUsize,
    pub scopes_closed: AtomicUsize,
    pub selections_opened: AtomicUsize,
    pub selections_closed: AtomicUsize,
    pub series_opened: AtomicUsize,
    pub series_closed: AtomicUsize,
    #[cfg(test)]
    pub folds: std::sync::atomic::AtomicU64,
    #[cfg(test)]
    pub max_windows: std::sync::atomic::AtomicU64,
}
pub(crate) struct FixtureSeries {
    pub labels: Vec<(Vec<u8>, Vec<u8>)>,
    pub source: GeneratedSeries,
}
pub(crate) struct FixtureProvider {
    pub series: Vec<FixtureSeries>,
    pub counts: Arc<FixtureCounts>,
    pub filter_selectors: bool,
}
pub(crate) struct FixtureQuery<'a> {
    provider: &'a FixtureProvider,
}
pub(crate) struct FixtureSelection<'a> {
    provider: &'a FixtureProvider,
    index: usize,
    matchers: Option<AccountedVec<Option<Matcher>>>,
    accounting: Option<QueryAccounting>,
}
pub(crate) struct FixtureHandle<'a> {
    data: &'a FixtureSeries,
    counts: &'a FixtureCounts,
}

impl crate::storage::Provider for FixtureProvider {
    type Query<'a> = FixtureQuery<'a>;
    fn open(
        &self,
        _bounds: crate::storage::TimeBounds,
        control: &Control,
    ) -> Result<Self::Query<'_>, StorageError> {
        control.check()?;
        self.counts.scopes_opened.fetch_add(1, Ordering::Relaxed);
        Ok(FixtureQuery { provider: self })
    }
}
impl crate::storage::QueryProvider for FixtureQuery<'_> {
    type Selection<'a>
        = FixtureSelection<'a>
    where
        Self: 'a;
    fn resources(&self) -> ProviderResources {
        ProviderResources::default()
    }
    #[cfg(test)]
    fn forward_range_work(&self, folds: u64, max_windows: u64, _: u64) {
        self.provider
            .counts
            .folds
            .fetch_add(folds, Ordering::Relaxed);
        self.provider
            .counts
            .max_windows
            .fetch_max(max_windows, Ordering::Relaxed);
    }
    fn select(
        &self,
        request: crate::storage::SelectionRequest<'_>,
        control: &Control,
    ) -> Result<Self::Selection<'_>, StorageError> {
        control.check()?;
        let matchers = if self.provider.filter_selectors {
            let context = request
                .accounting
                .map(|account| AllocationContext::new(account, MemoryKind::ProviderHeld));
            let mut copies = AccountedVec::new_in(context.as_ref());
            for matcher in request.matchers {
                control.check()?;
                if let Some(account) = request.accounting {
                    account.work(1);
                }
                copies.push(
                    matcher
                        .as_ref()
                        .map(|matcher| {
                            matcher.copy_for(request.accounting, MemoryKind::ProviderHeld, control)
                        })
                        .transpose()?,
                );
            }
            Some(copies)
        } else {
            None
        };
        let selection = FixtureSelection {
            provider: self.provider,
            index: 0,
            matchers,
            accounting: self
                .provider
                .filter_selectors
                .then(|| request.accounting.cloned())
                .flatten(),
        };
        self.provider
            .counts
            .selections_opened
            .fetch_add(1, Ordering::Relaxed);
        Ok(selection)
    }
}
impl<'a> crate::storage::SeriesSelection for FixtureSelection<'a> {
    type Owner = crate::storage::TrackResources;
    type Series = FixtureHandle<'a>;
    fn resources(&self) -> ProviderResources {
        if self.accounting.is_some() {
            return ProviderResources::default();
        }
        let bytes = self.matchers.as_ref().map_or(0, |matchers| {
            matchers.capacity() * size_of::<Option<Matcher>>()
                + matchers
                    .iter()
                    .flatten()
                    .map(|matcher| matcher.name.capacity() + matcher.value.capacity())
                    .sum::<usize>()
        });
        ProviderResources {
            held_bytes: bytes as u64,
            shared_cache_bytes: 0,
        }
    }
    fn next(&mut self, control: &Control) -> Result<Option<Self::Series>, StorageError> {
        loop {
            control.check()?;
            let Some(data) = self.provider.series.get(self.index) else {
                return Ok(None);
            };
            self.index += 1;
            if let Some(matchers) = &self.matchers {
                let context = self
                    .accounting
                    .as_ref()
                    .map(|account| AllocationContext::new(account, MemoryKind::Workspace));
                let labels = AccountedVec::from_iter_in(
                    data.labels
                        .iter()
                        .map(|(name, value)| LabelRef { name, value }),
                    context.as_ref(),
                );
                if !matches_checked(&labels, matchers, self.accounting.as_ref(), control)? {
                    continue;
                }
            }
            self.provider
                .counts
                .series_opened
                .fetch_add(1, Ordering::Relaxed);
            return Ok(Some(FixtureHandle {
                data,
                counts: &self.provider.counts,
            }));
        }
    }
}
impl Series for FixtureHandle<'_> {
    type Owner = crate::storage::TrackResources;
    type Cursor<'a>
        = GeneratedCursor<'a>
    where
        Self: 'a;
    type Vector<'a>
        = GeneratedVector<'a>
    where
        Self: 'a;
    fn label_count(&self) -> usize {
        self.data.labels.len()
    }
    fn label(&self, index: usize) -> LabelRef<'_> {
        #[cfg(test)]
        label_observed();
        let label = LabelRef {
            name: &self.data.labels[index].0,
            value: &self.data.labels[index].1,
        };
        #[cfg(test)]
        if let Some(transform) = LABEL_TRANSFORM.get() {
            return transform(label);
        }
        label
    }
    fn resources(&self) -> ProviderResources {
        ProviderResources::default()
    }
    fn cursor(
        &self,
        bounds: TimeBounds,
        control: &Control,
    ) -> Result<Self::Cursor<'_>, StorageError> {
        self.data.source.cursor(bounds, control)
    }
    fn vector_cursor(
        &self,
        bounds: TimeBounds,
        control: &Control,
    ) -> Result<Self::Vector<'_>, StorageError> {
        self.data.source.vector_cursor(bounds, control)
    }
}
impl Drop for FixtureQuery<'_> {
    fn drop(&mut self) {
        self.provider
            .counts
            .scopes_closed
            .fetch_add(1, Ordering::Relaxed);
    }
}
impl Drop for FixtureSelection<'_> {
    fn drop(&mut self) {
        self.provider
            .counts
            .selections_closed
            .fetch_add(1, Ordering::Relaxed);
    }
}
impl Drop for FixtureHandle<'_> {
    fn drop(&mut self) {
        self.counts.series_closed.fetch_add(1, Ordering::Relaxed);
    }
}
impl FixtureProvider {
    pub(crate) fn new(count: usize, page_size: usize, series_count: usize) -> Self {
        let cursors = Arc::new(CursorCounts::default());
        let series = (0..series_count)
            .map(|index| {
                let mut source = GeneratedSeries::new(count, page_size, counter);
                source.counters = cursors.clone();
                FixtureSeries {
                    labels: vec![
                        (b"__name__".to_vec(), b"counter_total".to_vec()),
                        (b"instance".to_vec(), index.to_string().into_bytes()),
                        (b"job".to_vec(), b"worker".to_vec()),
                    ],
                    source,
                }
            })
            .collect();
        Self {
            series,
            counts: Arc::new(FixtureCounts::default()),
            filter_selectors: false,
        }
    }
    pub(crate) fn assert_closed(&self) {
        assert_eq!(
            self.counts.scopes_opened.load(Ordering::Relaxed),
            self.counts.scopes_closed.load(Ordering::Relaxed)
        );
        assert_eq!(
            self.counts.selections_opened.load(Ordering::Relaxed),
            self.counts.selections_closed.load(Ordering::Relaxed)
        );
        assert_eq!(
            self.counts.series_opened.load(Ordering::Relaxed),
            self.counts.series_closed.load(Ordering::Relaxed)
        );
        for series in &self.series {
            assert_eq!(
                series.source.counters.opened.load(Ordering::Relaxed),
                series.source.counters.closed.load(Ordering::Relaxed)
            );
            assert_eq!(series.source.counters.active.load(Ordering::Relaxed), 0);
        }
    }
}

#[cfg(test)]
mod generated_vector_release_tests {
    use super::*;
    use crate::base::accounting::EngineAccounting;

    /// release(from) leaves the forward decoder at the first point at or after from,
    /// including when the requested bound equals the current permanent bound.
    #[test]
    fn identical_release_still_advances_a_lagging_forward_decoder() {
        let source = GeneratedSeries::new(8, 2, counter);
        let account = EngineAccounting::default().query();
        let control = Control::default();
        let mut vector = source
            .vector_cursor(
                TimeBounds {
                    start_ms: 0,
                    end_ms: 8000,
                },
                &control,
            )
            .unwrap();
        assert!(matches!(
            vector.next(8000, &control).unwrap(),
            CursorNext::Point(_)
        ));
        vector.release(3000, &control).unwrap();
        vector.release(3000, &control).unwrap();
        let mut seen = Vec::new();
        while let CursorNext::Point(point) = vector.next(8000, &control).unwrap() {
            seen.push(point.sample.time_ms);
        }
        assert!(seen.iter().all(|time| *time >= 3000), "{seen:?}");
        assert!(seen.windows(2).all(|pair| pair[0] < pair[1]), "{seen:?}");
        assert_eq!(seen.first().copied(), Some(3000), "{seen:?}");
        drop(account);
    }
}

#[cfg(test)]
mod work_injection_tests {
    use super::*;
    use crate::{base::accounting::EngineAccounting, storage::Interrupted};
    #[test]
    fn injection_is_query_specific_nested_and_unwind_scoped() {
        let engine = EngineAccounting::default();
        let outer = engine.query();
        let inner = engine.query();
        let first = Control::default();
        let second = Control::default();
        let result = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
            interrupt_during(&outer, &first, || {
                inner.work(20_000);
                assert!(first.check().is_ok());
                outer.work(8191);
                assert!(first.check().is_ok());
                interrupt_during(&inner, &second, || {
                    inner.work(8192);
                    assert_eq!(second.check(), Err(Interrupted::Cancelled));
                });
                assert!(first.check().is_ok());
                outer.work(1);
                assert_eq!(first.check(), Err(Interrupted::Cancelled));
                panic!("work fixture unwind");
            })
        }));
        assert!(result.is_err());
        let after = Control::default();
        interrupt_during(&outer, &after, || {
            inner.work(8192);
            assert!(after.check().is_ok());
        });
        outer.work(8192);
        assert!(after.check().is_ok());
        outer.snapshot().assert_memory_released();
        inner.snapshot().assert_memory_released();
        drop(outer);
        drop(inner);
        engine.snapshot().assert_memory_released();
    }
}
