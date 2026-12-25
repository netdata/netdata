// SPDX-License-Identifier: GPL-3.0-or-later
//! The functions of `sys::storage`, and the stored data that a test sets up.
//!
//! The data belongs to the UUID of a metric. A series has the data of the moment when it was opened.
use super::{
    FakeMetric, State, gives,
    objects::{Data, Kind},
    opaque, with,
};
use crate::{
    ReadCause, ReadError, TIERS,
    storage::Slot,
    sys::{
        Poll,
        hosts::RRDHOST,
        storage::{
            self as sys, RRDENG_SERIES, RRDENG_SERIES_CURSOR, RRDENG_SERIES_GROUP,
            SERIES_MAX_SPANS, SERIES_MAX_VALUES, SERIES_NAN, SeriesCounter, SeriesNext, SeriesOpen,
            SeriesPage, SeriesRead, SeriesRequest, SeriesSpan, SeriesWork, SlotState,
        },
    },
};
use std::{collections::HashMap, mem::MaybeUninit, rc::Rc};

/// A page of the fake storage engine: slots with a fixed distance.
#[derive(Clone, Debug)]
pub struct StoredPage {
    /// The time of the first slot, in seconds.
    pub first: i64,
    /// The seconds from one slot to the next.
    pub cadence: u32,
    /// `Some` for a page of a counter in the new format: what the counter was before the first slot. A page in the old
    /// format does not know it, and looks like that of a gauge.
    pub start: Option<f64>,
    /// The slots, at least one.
    pub slots: Vec<StoredSlot>,
}

/// One slot of a page.
#[derive(Clone, Copy, Debug)]
pub struct StoredSlot {
    /// The sum of the samples of its interval. For a counter these are the increments of one second each.
    pub sum: Option<f64>,
    /// The number of samples in the sum.
    pub count: u32,
    /// The counter began again at 0 before this slot.
    pub reset: bool,
    /// The slot cannot be read.
    pub bad: bool,
}

impl StoredSlot {
    /// A slot with one sample.
    pub fn number(value: f64) -> Self {
        Self {
            sum: Some(value),
            count: 1,
            reset: false,
            bad: false,
        }
    }

    /// A slot without samples.
    pub fn empty() -> Self {
        Self {
            sum: None,
            count: 0,
            reset: false,
            bad: false,
        }
    }
}

/// All data of a metric.
#[derive(Clone, Default)]
struct Stored {
    tiers: [Vec<StoredPage>; TIERS],
}

impl FakeMetric {
    /// Replaces the samples in tier 0. Each stands for one second, and `None` is a second without a value. The seconds
    /// grow, and one that is left out is a hole. The values of a counter are its increments.
    ///
    /// A metric without samples has no data, so its series cannot be opened.
    pub fn set_samples(self, samples: &[(i64, Option<f64>)]) -> Self {
        let slot = |value: &Option<f64>| value.map_or_else(StoredSlot::empty, StoredSlot::number);
        let pages = samples.chunk_by(|one, next| one.0 + 1 == next.0);
        let pages = pages.map(|page| StoredPage {
            first: page[0].0,
            cadence: 1,
            start: None,
            slots: page.iter().map(|(_, value)| slot(value)).collect(),
        });
        self.set_pages(0, pages.collect())
    }

    /// Replaces the pages of a tier. They are in the order of time and do not overlap.
    pub fn set_pages(self, tier: usize, pages: Vec<StoredPage>) -> Self {
        let whole =
            |page: &StoredPage| page.first > 0 && page.cadence > 0 && !page.slots.is_empty();
        assert!(
            pages.iter().all(whole),
            "a page has slots, a time and a cadence"
        );
        assert!(pages.is_sorted_by(|one, next| one.last() < next.first));
        self.change_stored(|stored| stored.tiers[tier] = pages)
    }

    /// Whether a cursor holds a page of tier 0, for a metric that has no other tier.
    #[cfg(any(test, feature = "agent-tests"))]
    pub(super) fn holds_page(self, number: usize) -> bool {
        with(|state| {
            let address = self.0.address(state);
            let Data::Metric { uuid, .. } = &state.object(address).data else {
                unreachable!("this is a metric");
            };
            let uuid = uuid.expect("a metric without a UUID has no stored data");
            let stored = &state.storage.stored[&uuid];
            let pages = &stored.tiers[0];
            let in_window = |reader: &Reader, page: Option<&StoredPage>| {
                page.is_some_and(|page| {
                    reader.scanned_to >= page.first && reader.keep_from <= page.last()
                })
            };
            let holds = |only_ends: bool, reader: &Reader| {
                let is_end = !in_window(reader, number.checked_sub(1).map(|before| &pages[before]))
                    || !in_window(reader, pages.get(number + 1));
                in_window(reader, pages.get(number)) && (is_end || !only_ends)
            };
            let mut cursors = state.storage.cursors.values();
            cursors.any(|cursor| {
                let mut readers = cursor.readers.iter().flatten();
                Rc::ptr_eq(&cursor.stored, stored)
                    && readers.any(|reader| holds(cursor.only_ends, reader))
            })
        })
    }

    fn change_stored(self, change: impl FnOnce(&mut Stored)) -> Self {
        with(|state| {
            let address = self.0.address(state);
            let Data::Metric { uuid, .. } = &state.object(address).data else {
                unreachable!("this is a metric");
            };
            let uuid = uuid.expect("a metric without a UUID has no stored data");
            change(Rc::make_mut(state.storage.stored.entry(uuid).or_default()));
        });
        self
    }
}

impl StoredPage {
    fn last(&self) -> i64 {
        self.time(self.slots.len() - 1)
    }

    fn time(&self, position: usize) -> i64 {
        self.first + position as i64 * i64::from(self.cadence)
    }

    fn geometry(&self) -> SeriesPage {
        SeriesPage {
            first: self.first,
            last: self.last(),
            cadence: self.cadence,
            entries: self.slots.len() as u32,
        }
    }

    /// Adds a slot to a counter. False when it has nothing that can be added.
    fn add(&self, position: usize, counter: &mut f64, absolute: bool) -> bool {
        let slot = &self.slots[position];
        if slot.reset {
            *counter = 0.0;
        }
        let Some(sum) = slot.sum else { return true };
        let up = absolute || self.start.is_some();
        let sum = if up { sum.abs() } else { sum };
        *counter += sum / f64::from(slot.count) * f64::from(self.cadence);
        slot.count > 0
    }

    /// What the counter is before a slot. An error when a slot before it is bad, and no reset makes up for it.
    fn start_at(&self, position: usize) -> Result<f64, ReadError> {
        let Some(mut counter) = self.start else {
            return Ok(0.0);
        };
        let mut good = Ok(());
        for before in 0..position {
            if self.slots[before].bad {
                good = Err(payload(before));
            } else {
                if self.slots[before].reset {
                    good = Ok(());
                }
                self.add(before, &mut counter, true);
            }
        }
        good.map(|()| counter)
    }
}

impl From<ReadError> for sys::ReadError {
    fn from(error: ReadError) -> Self {
        Self {
            cause: gives(error.cause),
            system_errno: error.system_errno,
            file: error.file,
            block: error.block,
            slot: error.slot,
        }
    }
}

impl From<Slot> for sys::SeriesSlot {
    fn from(slot: Slot) -> Self {
        Self {
            time: slot.time,
            value: slot.value,
            cadence: slot.cadence,
            state: gives(slot.state),
        }
    }
}

fn read_error(cause: ReadCause) -> ReadError {
    ReadError {
        cause,
        ..ReadError::UNKNOWN
    }
}

fn payload(position: usize) -> ReadError {
    ReadError {
        slot: position as u32,
        ..read_error(ReadCause::Payload)
    }
}

/// What the storage engine has, by the address that Rust knows.
#[derive(Default)]
pub(super) struct Storage {
    stored: HashMap<[u8; 16], Rc<Stored>>,
    series: HashMap<usize, Box<Series>>,
    groups: HashMap<usize, Box<Group>>,
    cursors: HashMap<usize, Box<Cursor>>,
    /// What each opening of a series fails with.
    open_error: Option<ReadError>,
    /// What each read of a page fails with.
    read_error: Option<ReadError>,
    /// For each page that was read: the spans that were known of the cursors of the group.
    read_ahead: Vec<Vec<u32>>,
    /// The spans of the first and the last page that a cursor keeps, each time that they were said.
    ends: Vec<(u32, u32)>,
}

/// The cursors of a group, in the order of their creation.
#[derive(Default)]
struct Group {
    cursors: Vec<usize>,
}

struct Series {
    host: usize,
    stored: Rc<Stored>,
    spans: Vec<SeriesSpan>,
    counter: bool,
}

struct Cursor {
    group: usize,
    series: usize,
    stored: Rc<Stored>,
    spans: Vec<SeriesSpan>,
    counter: bool,
    absolute: bool,
    only_ends: bool,
    ahead: u32,
    readers: Vec<Option<Reader>>,
    held: Option<Held>,
    work: SeriesWork,
    /// The slots that the storage engine decodes for all this. To give back a run, it decodes the page up to there again.
    decoded: u64,
}

/// What a replay finds: a slot with its place, or a hole.
type Found = (Slot, Option<Held>);

/// A slot of a counter that was read and not added.
#[derive(Clone, Copy)]
struct Held {
    span: usize,
    page: usize,
    position: usize,
    replay: bool,
}

struct Reader {
    tier: u32,
    first: i64,
    last: i64,
    /// What is before this is given up.
    keep_from: i64,
    /// The reader has come to this second.
    scanned_to: i64,
    /// The page that was given last.
    front: Option<usize>,
    /// The next slot that the decoder gives without a detour.
    decoder: usize,
    /// The slots that were read ahead and can be given back.
    run: u32,
    replay: Option<Replay>,
    /// The same for the replay, and their cadence.
    replay_run: (u32, u32),
    error: Option<ReadError>,
}

/// The seconds from `next` to `last` are still to come.
struct Replay {
    next: i64,
    last: i64,
}

/// What is at or after a time.
enum Place {
    Slot {
        page: usize,
        position: usize,
    },
    /// The seconds before a page.
    Hole {
        from: i64,
        page: usize,
    },
    Nothing,
}

impl Reader {
    fn pages<'a>(&self, stored: &'a Stored) -> &'a [StoredPage] {
        &stored.tiers[self.tier as usize]
    }

    fn page_from(&self, stored: &Stored, time: i64) -> Option<usize> {
        let pages = self.pages(stored);
        let at = pages.iter().position(|page| page.last() >= time)?;
        (pages[at].first <= self.last).then_some(at)
    }

    fn place(&self, stored: &Stored, time: i64) -> Place {
        let Some(at) = self.page_from(stored, time) else {
            return Place::Nothing;
        };
        let page = &self.pages(stored)[at];
        if time < page.first {
            let before = at.checked_sub(1).map(|at| &self.pages(stored)[at]);
            let from = before.map_or(self.first, |page| self.first.max(page.last() + 1));
            return Place::Hole { from, page: at };
        }
        let distance = (time - page.first) as u64;
        Place::Slot {
            page: at,
            position: distance.div_ceil(u64::from(page.cadence)) as usize,
        }
    }

    fn trim(&mut self, stored: &Stored, first: i64) {
        self.keep_from = self.keep_from.max(first);
        let gone = |page: &usize| self.pages(stored)[*page].last() < self.keep_from;
        if self.front.as_ref().is_some_and(gone) {
            self.front = None;
        }
    }

    fn fail<T>(&mut self, error: ReadError) -> Result<T, ReadError> {
        self.error = Some(error);
        self.replay = None;
        Err(error)
    }

    /// The first error of a reader stays.
    fn check(&mut self, poll: Option<bool>) -> Result<(), ReadError> {
        if let Some(error) = self.error {
            return Err(error);
        }
        if poll == Some(false) {
            return self.fail(read_error(ReadCause::Cancelled));
        }
        Ok(())
    }
}

/// The spans of a series, chosen as the storage engine does it. The cadence of a tier is that of its last page.
fn plan(stored: &Stored, request: &SeriesRequest) -> Vec<SeriesSpan> {
    struct Tier {
        first: i64,
        last: i64,
        cadence: u32,
    }
    let tiers: Vec<Option<Tier>> = (0..TIERS)
        .map(|tier| {
            let pages = &stored.tiers[tier];
            let asked = request.tier < 0 || request.tier as usize == tier;
            let (first, last) = (pages.first()?, pages.last()?);
            asked.then(|| Tier {
                first: first.first,
                last: last.last(),
                cadence: last.cadence,
            })
        })
        .collect();
    let there = || {
        let tiers = tiers.iter().enumerate();
        tiers.filter_map(|(number, tier)| Some((number, tier.as_ref()?)))
    };
    let span = |first, last, tier: usize| SeriesSpan {
        first,
        last,
        tier: tier as u32,
        boundary: 0,
        cadence: tiers[tier].as_ref().map_or(0, |tier| tier.cadence),
    };

    // Each second belongs to the finest tier that has it.
    let mut spans: Vec<SeriesSpan> = Vec::new();
    for second in Seconds::new(request, there().map(|(_, tier)| (tier.first, tier.last))) {
        let mut owners =
            there().filter(|(_, tier)| tier.first <= second.0 && second.0 <= tier.last);
        let Some((owner, _)) = owners.next() else {
            continue;
        };
        match spans.last_mut() {
            Some(last) if last.tier as usize == owner && last.last + 1 == second.0 => {
                last.last = second.1;
            }
            _ => spans.push(span(second.0, second.1, owner)),
        }
    }

    // The span of the tier that is coarse enough.
    let mut chosen_at = None;
    if request.max_cadence > 0 && !spans.is_empty() {
        let first = spans[0].first;
        let last = request.last_evaluation.min(spans[spans.len() - 1].last);
        let step = there()
            .find(|(number, _)| *number == 0)
            .map_or(1, |(_, tier)| i64::from(tier.cadence));
        let best = there()
            .filter(|(_, tier)| {
                let interval = i64::from(tier.cadence);
                let collected = (last - step.min(interval)).max(0);
                tier.cadence <= request.max_cadence
                    && first <= last
                    && tier.last >= first
                    && tier.first <= last
                    && tier.last >= collected - collected % interval - interval
            })
            .fold(None::<(usize, &Tier)>, |best, tier| match best {
                Some(best) if best.1.cadence >= tier.1.cadence => Some(best),
                _ => Some(tier),
            });
        if let Some((number, tier)) = best.filter(|(number, _)| *number != 0) {
            // The first coarse slot begins one cadence before its time.
            let lower = tier.first - i64::from(tier.cadence);
            let end = last.min(tier.last);
            let old = spans
                .iter()
                .filter(|span| lower > first && span.first <= lower);
            let mut chosen: Vec<_> = old
                .map(|old| span(old.first, old.last.min(lower), old.tier as usize))
                .collect();
            chosen_at = Some(chosen.len());
            chosen.push(span(first.max(tier.first), end, number));
            let tail = spans.iter().filter(|span| {
                request.fine_tail
                    && end < last
                    && span.last > end
                    && span.first <= last
                    && span.cadence < tier.cadence
            });
            chosen.extend(tail.map(|tail| {
                span(
                    tail.first.max(end + 1),
                    tail.last.min(last),
                    tail.tier as usize,
                )
            }));
            spans = chosen;
        }
    }

    // The coarse slot that reaches into a finer span has its complete interval.
    for at in 1..spans.len() {
        let (coarse, fine) = (spans[at - 1], spans[at]);
        let (long, short) = (i64::from(coarse.cadence), i64::from(fine.cadence));
        let starts_here = |(number, tier): (usize, &Tier)| {
            number == fine.tier as usize && tier.first == fine.first
        };
        if !request.counter
            || coarse.tier <= fine.tier
            || !there().any(starts_here)
            || long <= short
            || long % short != 0
            || fine.first % short != 0
        {
            continue;
        }
        let lower = fine.first - short;
        let end = lower - lower % long + long;
        let coarse_last = there().find(|(number, _)| *number == coarse.tier as usize);
        if lower > 0
            && lower % long != 0
            && coarse.last >= lower
            && end > coarse.last
            && end <= fine.last
            && coarse_last.is_some_and(|(_, tier)| end <= tier.last)
            && has_cadence(stored, &fine, end, true)
        {
            spans[at - 1].boundary = (end - coarse.last) as u32;
        }
    }

    // The cadence of a tier is that of its last page. When older ones differ, the choice was wrong.
    let is_wrong =
        |span: &SeriesSpan| !has_cadence(stored, span, span.last + i64::from(span.boundary), false);
    if chosen_at.is_some_and(|at| is_wrong(&spans[at])) {
        let finest = SeriesRequest {
            max_cadence: 0,
            ..*request
        };
        return plan(stored, &finest);
    }
    spans
}

/// Whether all pages of a span up to `end` have its cadence, and, if asked, one of them has a slot at `end`.
fn has_cadence(stored: &Stored, span: &SeriesSpan, end: i64, slot_at_end: bool) -> bool {
    let pages = stored.tiers[span.tier as usize].iter();
    let mut pages = pages
        .filter(|page| span.first <= page.last() && page.first <= end)
        .peekable();
    let is_there = |page: &StoredPage| (end - page.first) % i64::from(page.cadence) == 0;
    let last = pages.clone().last();
    pages.peek().is_some()
        && pages.all(|page| page.cadence == span.cadence && (!slot_at_end || is_there(page)))
        && (!slot_at_end || last.is_some_and(|page| end <= page.last()))
}

/// The parts of the request in which the set of tiers with data stays the same.
struct Seconds(Vec<(i64, i64)>);

impl Seconds {
    fn new(request: &SeriesRequest, tiers: impl Iterator<Item = (i64, i64)>) -> Self {
        let mut starts: Vec<_> = tiers
            .flat_map(|(first, last)| [first, last + 1])
            .filter(|start| request.first < *start && *start <= request.last)
            .collect();
        starts.push(request.first);
        starts.sort_unstable();
        starts.dedup();
        let ends = starts.iter().skip(1).map(|start| start - 1);
        let ends: Vec<_> = ends.chain([request.last]).collect();
        Self(starts.into_iter().zip(ends).rev().collect())
    }
}

impl Iterator for Seconds {
    type Item = (i64, i64);

    fn next(&mut self) -> Option<Self::Item> {
        self.0.pop()
    }
}

/// Asks the caller whether the work goes on.
///
/// # Safety
/// `poll` is that of the running call.
unsafe fn goes_on(poll: *const Poll<'_>) -> bool {
    // SAFETY: the caller promises it.
    unsafe {
        let poll = &*poll;
        (poll.go_on)(poll.context)
    }
}

impl State {
    pub(super) fn open_storage(&self) -> impl Iterator<Item = String> {
        let storage = &self.storage;
        let open = |count: usize, what: &str| {
            (count > 0).then(|| format!("{what} is still open at the end ({count}x)"))
        };
        [
            open(storage.series.len(), "a series"),
            open(storage.groups.len(), "a read group"),
            open(storage.cursors.len(), "a cursor"),
        ]
        .into_iter()
        .flatten()
    }

    /// Whether a series of this host is open.
    pub(super) fn has_series(&self, host: usize) -> bool {
        self.storage
            .series
            .values()
            .any(|series| series.host == host)
    }

    /// The cursor, and the slot that the group holds for it. Each call for any cursor of the group ends the hold.
    fn cursor(
        &mut self,
        function: &str,
        cursor: *const RRDENG_SERIES_CURSOR,
    ) -> Option<(&mut Cursor, Option<Held>)> {
        if !self.storage.cursors.contains_key(&cursor.addr()) {
            self.fault(format!("{function} gets a cursor that is not open"));
            return None;
        }
        let group = self.storage.cursors[&cursor.addr()].group;
        for (address, other) in &mut self.storage.cursors {
            if other.group == group && *address != cursor.addr() {
                other.held = None;
            }
        }
        let cursor = self.storage.cursors.get_mut(&cursor.addr())?;
        let held = cursor.held.take();
        Some((cursor, held))
    }

    /// The cursor of a span that has a reader.
    fn reader(
        &mut self,
        function: &str,
        cursor: *const RRDENG_SERIES_CURSOR,
        span: u32,
    ) -> Option<&mut Cursor> {
        let has = |cursor: &Cursor| matches!(cursor.readers.get(span as usize), Some(Some(_)));
        if self
            .cursor(function, cursor)
            .is_some_and(|(cursor, _)| !has(cursor))
        {
            self.fault(format!("{function} needs a reader for span {span}"));
            return None;
        }
        Some(self.cursor(function, cursor)?.0)
    }
}

impl Cursor {
    fn at(&mut self, span: u32) -> (&mut Reader, &Rc<Stored>, &mut SeriesWork) {
        let reader = self.readers[span as usize].as_mut();
        (reader.expect("a reader"), &self.stored, &mut self.work)
    }

    fn next_page(
        &mut self,
        span: u32,
        keep_from: i64,
        broken: Option<ReadError>,
        goes_on: bool,
    ) -> Result<(SeriesNext, Option<SeriesPage>), ReadError> {
        let (reader, stored, work) = self.at(span);
        reader.trim(stored, keep_from);
        reader.check(Some(goes_on))?;
        if reader.scanned_to >= reader.last {
            return Ok((SeriesNext::End, None));
        }
        work.lookups += 1;
        let from = reader.scanned_to + 1;
        if let Some(error) = broken {
            return reader.fail(error);
        }
        reader.front = None;
        reader.run = 0;
        let Some(at) = reader.page_from(stored, from) else {
            reader.scanned_to = reader.last;
            return Ok((SeriesNext::End, None));
        };
        let page = reader.pages(stored)[at].geometry();
        if from < page.first {
            reader.scanned_to = (page.first - 1).min(reader.last);
            let hole = SeriesPage {
                first: from,
                last: page.first - 1,
                entries: 0,
                ..page
            };
            return Ok((SeriesNext::Gap, Some(hole)));
        }
        reader.scanned_to = page.last.min(reader.last);
        reader.front = Some(at);
        reader.decoder = 0;
        work.pages += 1;
        Ok((SeriesNext::Page, Some(page)))
    }

    /// Reads a slot of a page, and adds it to `counter`.
    fn read(
        &mut self,
        held: Held,
        counter: Option<&mut SeriesCounter>,
        goes_on: impl FnOnce() -> bool,
    ) -> Result<Slot, (SeriesRead, ReadError)> {
        let stored = self.stored.clone();
        let is_counter = self.counter;
        let Held {
            span,
            page,
            position,
            replay,
        } = held;
        let (reader, _, work) = self.at(span as u32);
        let page = &reader.pages(&stored)[page];
        let read = |error| (SeriesRead::Failed, error);
        reader.check(None).map_err(read)?;
        if !replay && reader.decoder != position {
            work.codec_prefix += position as u64;
            if page.start.is_some() {
                work.counter_prefix += position as u64;
            }
        }
        let mut decoded = 1;
        if !replay {
            if reader.decoder != position {
                decoded += position as u64;
            }
            reader.decoder = position + 1;
            reader.run = 0;
        }
        self.decoded += decoded;
        let (reader, ..) = self.at(span as u32);
        let slot = page.slots[position];
        if slot.bad {
            return reader.fail(payload(position)).map_err(read);
        }
        let mut result = Slot {
            time: page.time(position),
            value: f64::NAN,
            cadence: page.cadence,
            state: if slot.sum.is_some() {
                SlotState::Number
            } else {
                SlotState::Empty
            },
        };
        match counter {
            Some(counter) => result.value = self.add(held, counter, goes_on)?,
            None if is_counter => self.held = Some(held),
            None => {
                if let Some(sum) = slot.sum.filter(|_| slot.count > 0) {
                    result.value = sum / f64::from(slot.count);
                }
            }
        }
        Ok(result)
    }

    fn add(
        &mut self,
        held: Held,
        counter: &mut SeriesCounter,
        goes_on: impl FnOnce() -> bool,
    ) -> Result<f64, (SeriesRead, ReadError)> {
        let (absolute, stored) = (self.absolute, self.stored.clone());
        let (reader, ..) = self.at(held.span as u32);
        let page = &reader.pages(&stored)[held.page];
        if !counter.started {
            let start = |error| (SeriesRead::StartFailed, error);
            if page.start.is_some() {
                let poll = (!held.replay).then(goes_on);
                reader.check(poll).map_err(start)?;
            }
            counter.value = match page.start_at(held.position) {
                Ok(value) => value,
                Err(error) => return reader.fail(error).map_err(start),
            };
            counter.started = true;
        }
        if !page.add(held.position, &mut counter.value, absolute) {
            return Err((SeriesRead::AddFailed, payload(held.position)));
        }
        let has_value = page.slots[held.position].sum.is_some();
        Ok(if has_value { counter.value } else { f64::NAN })
    }

    /// The values after a slot that was read, as far as they are on its page and can be read. After an empty slot of a
    /// counter there are none.
    fn read_on(
        &mut self,
        from: Held,
        slot: &Slot,
        mut counter: Option<&mut SeriesCounter>,
        count: u32,
    ) -> Vec<f64> {
        let (stored, is_counter) = (self.stored.clone(), self.counter);
        let (reader, ..) = self.at(from.span as u32);
        let page = &reader.pages(&stored)[from.page];
        let last = match &reader.replay {
            Some(replay) if from.replay => replay.last,
            _ => i64::MAX,
        };
        let (mut values, mut state) = (Vec::new(), slot.state);
        for position in (from.position + 1..page.slots.len()).take(count as usize) {
            let is_empty = is_counter && state == SlotState::Empty;
            if is_empty || page.slots[position].bad || page.time(position) > last {
                break;
            }
            let before = counter.as_deref().copied();
            let next = Held { position, ..from };
            let Ok(slot) = self.read(next, counter.as_deref_mut(), || true) else {
                if let (Some(counter), Some(before)) = (counter, before) {
                    *counter = before;
                }
                if !from.replay {
                    self.at(from.span as u32).0.decoder = position;
                }
                break;
            };
            state = slot.state;
            values.push(coded(&slot));
        }
        values
    }

    fn replay_next(
        &mut self,
        span: u32,
        counter: Option<&mut SeriesCounter>,
        goes_on: impl FnOnce() -> bool,
    ) -> Result<Option<Found>, (SeriesRead, ReadError)> {
        let (reader, stored, work) = self.at(span);
        reader
            .check(None)
            .map_err(|error| (SeriesRead::Failed, error))?;
        let pages = reader.pages(stored);
        loop {
            let place = |time| reader.place(stored, time);
            let Some(replay) = &reader.replay else {
                let failed = reader.fail(read_error(ReadCause::Descriptor));
                return failed.map_err(|error| (SeriesRead::Failed, error));
            };
            let (next, last) = (replay.next, replay.last);
            let (time, page, position) = match place(next) {
                Place::Nothing => return Ok(None),
                Place::Slot { page, position } => (pages[page].time(position), page, position),
                Place::Hole { from, page } => {
                    let cadence = pages[page].cadence;
                    let length = pages[page].first - from;
                    let time = next.max(from + length % i64::from(cadence));
                    let end = pages[page].first;
                    if length < i64::from(cadence) || time >= end {
                        reader.replay = Some(Replay { next: end, last });
                        if end > last {
                            return Ok(None);
                        }
                        continue;
                    }
                    if time > last {
                        return Ok(None);
                    }
                    reader.replay = Some(Replay { next: end, last });
                    work.replayed += 1;
                    let hole = Slot {
                        time,
                        value: f64::NAN,
                        cadence,
                        state: SlotState::Hole,
                    };
                    return Ok(Some((hole, None)));
                }
            };
            if time > last {
                return Ok(None);
            }
            reader.replay = Some(Replay {
                next: time + 1,
                last,
            });
            work.replayed += 1;
            let held = Held {
                span: span as usize,
                page,
                position,
                replay: true,
            };
            let slot = self.read(held, counter, goes_on)?;
            return Ok(Some((slot, Some(held))));
        }
    }
}

/// Writes what a function gives, as C does it.
///
/// # Safety
/// Both are places to write to.
unsafe fn put<T: Into<C>, C>(
    result: Result<Option<T>, (SeriesRead, ReadError)>,
    value: *mut C,
    error: *mut sys::ReadError,
) -> MaybeUninit<SeriesRead> {
    // SAFETY: the caller promises it.
    let read = unsafe {
        match result {
            Ok(Some(found)) => {
                value.write(found.into());
                SeriesRead::Slot
            }
            Ok(None) => SeriesRead::End,
            Err((what, failure)) => {
                error.write(failure.into());
                what
            }
        }
    };
    gives(read)
}

/// As [`put`], for a function that returns false.
///
/// # Safety
/// `error` is a place to write to.
unsafe fn succeeded(result: Result<(), ReadError>, error: *mut sys::ReadError) -> bool {
    // SAFETY: the caller promises it.
    result
        .map_err(|failure| unsafe { error.write(failure.into()) })
        .is_ok()
}

fn is_run_length(count: u32) -> bool {
    (1..=SERIES_MAX_VALUES as u32).contains(&count)
}

/// How a value is written into a run.
fn coded(slot: &Slot) -> f64 {
    match slot.state {
        SlotState::Number if slot.value.is_nan() => f64::from_bits(SERIES_NAN),
        _ => slot.value,
    }
}

/// What a function returns after a fault. The test has failed already.
fn after_fault() -> (SeriesRead, ReadError) {
    (SeriesRead::Failed, read_error(ReadCause::Unknown))
}

fn address_of<T>(object: &T) -> usize {
    std::ptr::from_ref(object).addr()
}

impl super::Fake {
    /// Lets each opening of a series with stored data fail, or none.
    pub fn fail_open(&self, error: Option<ReadError>) {
        with(|state| state.storage.open_error = error);
    }

    /// Lets each cursor fail when it reads its next page, or none.
    pub fn fail_read(&self, error: Option<ReadError>) {
        with(|state| state.storage.read_error = error);
    }
}

#[cfg(test)]
impl super::Fake {
    /// For each page that was read: the next spans of all cursors in the group, `u32::MAX` for one that is done.
    pub(crate) fn read_ahead(&self) -> Vec<Vec<u32>> {
        with(|state| state.storage.read_ahead.clone())
    }

    /// The spans of the ends of the window, each time that a cursor said them.
    pub(crate) fn ends(&self) -> Vec<(u32, u32)> {
        with(|state| state.storage.ends.clone())
    }

    /// The slots that were decoded for all cursors that are open.
    pub(crate) fn decoded(&self) -> u64 {
        with(|state| {
            let cursors = state.storage.cursors.values();
            cursors.map(|cursor| cursor.decoded).sum()
        })
    }

    /// The second from which the readers of all cursors keep their pages.
    pub(crate) fn kept_from(&self) -> Vec<i64> {
        with(|state| {
            let cursors = state.storage.cursors.values();
            let readers = cursors.flat_map(|cursor| cursor.readers.iter().flatten());
            readers.map(|reader| reader.keep_from).collect()
        })
    }
}

agent_functions! { storage:
    fn nd_agent_series_open(
        host: *mut RRDHOST,
        uuid: *const u8,
        request: *const SeriesRequest,
        poll: *const Poll<'_>,
        series: *mut *mut RRDENG_SERIES,
        spans: *mut SeriesSpan,
        count: *mut u32,
        error: *mut sys::ReadError,
    ) -> MaybeUninit<SeriesOpen> {
        // SAFETY: the caller gives all of them.
        let (uuid, request, goes_on) =
            unsafe { (uuid.cast::<[u8; 16]>().read(), &*request, goes_on(poll)) };
        let opened = with(|state| {
            if !state.usable("nd_agent_series_open", Kind::Host, host) {
                return Err(read_error(ReadCause::Unknown));
            }
            if request.first < 1 || request.last < request.first {
                state.fault("nd_agent_series_open gets an empty interval");
            }
            let Some(stored) = state.storage.stored.get(&uuid).cloned() else {
                return Ok(None);
            };
            if let Some(error) = state.storage.open_error {
                return Err(error);
            }
            if !goes_on {
                return Err(read_error(ReadCause::Cancelled));
            }
            let spans = plan(&stored, request);
            assert!(spans.len() <= SERIES_MAX_SPANS);
            if spans.is_empty() {
                return Ok(None);
            }
            let series = Box::new(Series {
                host: host.addr(),
                stored,
                spans: spans.clone(),
                counter: request.counter,
            });
            let address = address_of(&*series);
            state.storage.series.insert(address, series);
            Ok(Some((address, spans)))
        });
        match opened {
            Ok(None) => gives(SeriesOpen::NoData),
            Err(failure) => {
                // SAFETY: the caller gives a place to write to.
                unsafe { error.write(failure.into()) };
                gives(SeriesOpen::Failed)
            }
            Ok(Some((address, found))) => {
                // SAFETY: the caller gives places to write to, and room for all spans.
                unsafe {
                    series.write(opaque(Some(address)));
                    count.write(found.len() as u32);
                    spans.copy_from_nonoverlapping(found.as_ptr(), found.len());
                }
                gives(SeriesOpen::Ready)
            }
        }
    }

    fn nd_agent_series_close(series: *mut RRDENG_SERIES) {
        with(|state| {
            let mut cursors = state.storage.cursors.values();
            if cursors.any(|cursor| cursor.series == series.addr()) {
                state.fault("nd_agent_series_close comes before a cursor of the series is freed");
            }
            if state.storage.series.remove(&series.addr()).is_none() {
                state.fault("nd_agent_series_close gets a series that is not open");
            }
        });
    }

    fn nd_agent_series_group_create() -> *mut RRDENG_SERIES_GROUP {
        opaque(Some(with(|state| {
            let group = Box::<Group>::default();
            let address = address_of(&*group);
            state.storage.groups.insert(address, group);
            address
        })))
    }

    fn nd_agent_series_group_free(group: *mut RRDENG_SERIES_GROUP) {
        with(|state| match state.storage.groups.remove(&group.addr()) {
            None => state.fault("nd_agent_series_group_free gets a group that is not there"),
            Some(group) if !group.cursors.is_empty() => {
                state.fault("nd_agent_series_group_free comes before a cursor of the group is freed");
            }
            Some(_) => {}
        });
    }

    fn nd_agent_series_cursor_create(
        group: *mut RRDENG_SERIES_GROUP,
        series: *const RRDENG_SERIES,
        _last: i64,
        only_ends: bool,
        absolute: bool,
    ) -> *mut RRDENG_SERIES_CURSOR {
        opaque(with(|state| {
            let storage = &mut state.storage;
            let (Some(in_group), Some(of)) = (
                storage.groups.get_mut(&group.addr()),
                storage.series.get(&series.addr()),
            ) else {
                state.fault("nd_agent_series_cursor_create needs an open series and a group");
                return None;
            };
            let cursor = Box::new(Cursor {
                group: group.addr(),
                series: series.addr(),
                stored: of.stored.clone(),
                spans: of.spans.clone(),
                counter: of.counter,
                absolute,
                only_ends,
                ahead: 0,
                readers: of.spans.iter().map(|_| None).collect(),
                held: None,
                decoded: 0,
                work: SeriesWork::default(),
            });
            let address = address_of(&*cursor);
            in_group.cursors.push(address);
            storage.cursors.insert(address, cursor);
            Some(address)
        }))
    }

    fn nd_agent_series_cursor_free(cursor: *mut RRDENG_SERIES_CURSOR) {
        with(|state| match state.storage.cursors.remove(&cursor.addr()) {
            None => state.fault("nd_agent_series_cursor_free gets a cursor that is not open"),
            Some(freed) => {
                if let Some(group) = state.storage.groups.get_mut(&freed.group) {
                    group.cursors.retain(|address| *address != cursor.addr());
                }
            }
        });
    }

    fn nd_agent_series_cursor_ahead(cursor: *mut RRDENG_SERIES_CURSOR, span: u32) {
        with(|state| {
            if let Some((cursor, _)) = state.cursor("nd_agent_series_cursor_ahead", cursor) {
                cursor.ahead = span;
            }
        });
    }

    fn nd_agent_series_cursor_work(cursor: *const RRDENG_SERIES_CURSOR, work: *mut SeriesWork) {
        with(|state| {
            if let Some((cursor, _)) = state.cursor("nd_agent_series_cursor_work", cursor) {
                // SAFETY: the caller gives a place to write to.
                unsafe { work.write(cursor.work) };
            }
        });
    }

    fn nd_agent_series_reader_open(
        cursor: *mut RRDENG_SERIES_CURSOR,
        span: u32,
        poll: *const Poll<'_>,
        error: *mut sys::ReadError,
    ) -> bool {
        // SAFETY: the poll is that of this call.
        let goes_on = unsafe { goes_on(poll) };
        let opened = with(|state| {
            let Some((cursor, _)) = state.cursor("nd_agent_series_reader_open", cursor) else {
                return Err(read_error(ReadCause::Unknown));
            };
            if !matches!(cursor.readers.get(span as usize), Some(None)) {
                state.fault(format!("nd_agent_series_reader_open: span {span} has a reader, or is none"));
                return Err(read_error(ReadCause::Unknown));
            }
            if !goes_on {
                return Err(read_error(ReadCause::Cancelled));
            }
            let part = cursor.spans[span as usize];
            cursor.readers[span as usize] = Some(Reader {
                tier: part.tier,
                first: part.first,
                last: part.last + i64::from(part.boundary),
                keep_from: part.first,
                scanned_to: part.first - 1,
                front: None,
                decoder: 0,
                run: 0,
                replay: None,
                replay_run: (0, 0),
                error: None,
            });
            cursor.work.readers += 1;
            Ok(())
        });
        // SAFETY: the caller gives a place to write to.
        unsafe { succeeded(opened, error) }
    }

    fn nd_agent_series_reader_close(
        cursor: *mut RRDENG_SERIES_CURSOR,
        span: u32,
        _poll: *const Poll<'_>,
    ) {
        with(|state| {
            if let Some(cursor) = state.reader("nd_agent_series_reader_close", cursor, span) {
                cursor.readers[span as usize] = None;
            }
        });
    }

    fn nd_agent_series_cursor_ends(
        cursor: *mut RRDENG_SERIES_CURSOR,
        first_span: u32,
        last_span: u32,
    ) {
        with(|state| {
            let found = state.cursor("nd_agent_series_cursor_ends", cursor);
            if found.is_some_and(|(cursor, _)| !cursor.only_ends) {
                state.fault("nd_agent_series_cursor_ends is for a cursor that keeps only the ends");
            }
            state.storage.ends.push((first_span, last_span));
        });
    }

    fn nd_agent_series_next_page(
        cursor: *mut RRDENG_SERIES_CURSOR,
        span: u32,
        keep_from: i64,
        poll: *const Poll<'_>,
        page: *mut SeriesPage,
        error: *mut sys::ReadError,
    ) -> MaybeUninit<SeriesNext> {
        // SAFETY: the poll is that of this call.
        let goes_on = unsafe { goes_on(poll) };
        let found = with(|state| {
            let broken = state.storage.read_error;
            let Some(cursor) = state.reader("nd_agent_series_next_page", cursor, span) else {
                return Err(read_error(ReadCause::Unknown));
            };
            let group = cursor.group;
            let found = cursor.next_page(span, keep_from, broken, goes_on)?;
            if found.0 == SeriesNext::Page {
                let storage = &mut state.storage;
                let ahead = |address: &usize| storage.cursors[address].ahead;
                let ahead = storage.groups[&group].cursors.iter().map(ahead).collect();
                storage.read_ahead.push(ahead);
            }
            Ok(found)
        });
        match found {
            Ok((next, found)) => {
                if let Some(found) = found {
                    // SAFETY: the caller gives a place to write to.
                    unsafe { page.write(found) };
                }
                gives(next)
            }
            Err(failure) => {
                // SAFETY: as above.
                unsafe { error.write(failure.into()) };
                gives(SeriesNext::Failed)
            }
        }
    }

    fn nd_agent_series_front_page(
        cursor: *const RRDENG_SERIES_CURSOR,
        span: u32,
        page: *mut SeriesPage,
    ) -> bool {
        let found = with(|state| {
            let cursor = state.reader("nd_agent_series_front_page", cursor, span)?;
            let (reader, stored, _) = cursor.at(span);
            Some(reader.pages(stored)[reader.front?].geometry())
        });
        // SAFETY: the caller gives a place to write to.
        found.map(|found| unsafe { page.write(found) }).is_some()
    }

    fn nd_agent_series_values(
        cursor: *mut RRDENG_SERIES_CURSOR,
        span: u32,
        position: u32,
        counter: *mut SeriesCounter,
        values: *mut f64,
        count: *mut u32,
        error: *mut sys::ReadError,
    ) -> MaybeUninit<SeriesRead> {
        // SAFETY: the caller gives a counter or null, and the count.
        let (mut counter, asked) = unsafe { (counter.as_mut(), *count) };
        let result = with(|state| {
            let function = "nd_agent_series_values";
            let held = state.front(function, cursor, span, position, counter.is_some())?;
            if counter.as_ref().is_some_and(|counter| !counter.started) || !is_run_length(asked) {
                state.fault(format!("{function} needs a counter that has started, and a count"));
                return Err(after_fault());
            }
            let cursor = state.reader(function, cursor, span).expect("it is there");
            let first = cursor.read(held, counter.as_deref_mut(), || true)?;
            let more = cursor.read_on(held, &first, counter, asked - 1);
            cursor.at(span).0.run = more.len() as u32;
            Ok([vec![coded(&first)], more].concat())
        });
        match result {
            Ok(found) => {
                // SAFETY: the caller gives places to write to, and room for as many values as it asked for.
                unsafe {
                    values.copy_from_nonoverlapping(found.as_ptr(), found.len());
                    count.write(found.len() as u32);
                }
                gives(SeriesRead::Slot)
            }
            // SAFETY: the caller gives a place to write to.
            Err(failure) => unsafe { put::<f64, f64>(Err(failure), values, error) },
        }
    }

    fn nd_agent_series_unread(
        cursor: *mut RRDENG_SERIES_CURSOR,
        span: u32,
        replay: bool,
        count: u32,
    ) {
        with(|state| {
            let function = "nd_agent_series_unread";
            let Some(cursor) = state.reader(function, cursor, span) else {
                return;
            };
            let stored = cursor.stored.clone();
            let (reader, _, work) = cursor.at(span);
            let run = if replay { &mut reader.replay_run.0 } else { &mut reader.run };
            if std::mem::take(run) < count {
                state.fault(format!("{function} gives back slots that were not read ahead"));
                return;
            }
            let mut again = 0;
            if !replay {
                reader.decoder -= count as usize;
                again = reader.decoder;
            } else if let Some(replay) = &mut reader.replay {
                replay.next -= i64::from(count) * i64::from(reader.replay_run.1);
                work.replayed -= u64::from(count);
                let next = replay.next;
                if let Place::Slot { position, .. } = reader.place(&stored, next) {
                    again = position;
                }
            }
            cursor.decoded += again as u64;
        });
    }

    fn nd_agent_series_slot(
        cursor: *mut RRDENG_SERIES_CURSOR,
        span: u32,
        position: u32,
        counter: *mut SeriesCounter,
        poll: *const Poll<'_>,
        slot: *mut sys::SeriesSlot,
        error: *mut sys::ReadError,
    ) -> MaybeUninit<SeriesRead> {
        // SAFETY: the caller gives a counter or null, and the poll of this call.
        let (counter, goes_on) = unsafe { (counter.as_mut(), || goes_on(poll)) };
        let result = with(|state| {
            let function = "nd_agent_series_slot";
            let held = state.front(function, cursor, span, position, counter.is_some())?;
            let cursor = state.reader(function, cursor, span).expect("it is there");
            cursor.read(held, counter, goes_on).map(Some)
        });
        // SAFETY: the caller gives places to write to.
        unsafe { put(result, slot, error) }
    }

    fn nd_agent_series_take(
        cursor: *mut RRDENG_SERIES_CURSOR,
        counter: *mut SeriesCounter,
        poll: *const Poll<'_>,
        value: *mut f64,
        error: *mut sys::ReadError,
    ) -> MaybeUninit<SeriesRead> {
        // SAFETY: the caller gives a counter, and the poll of this call.
        let (counter, goes_on) = unsafe { (&mut *counter, || goes_on(poll)) };
        let result = with(|state| {
            let found = state.cursor("nd_agent_series_take", cursor);
            let Some((cursor, Some(held))) = found else {
                state.fault("nd_agent_series_take needs a slot that the cursor holds");
                return Err(after_fault());
            };
            cursor.add(held, counter, goes_on).map(Some)
        });
        // SAFETY: the caller gives places to write to.
        unsafe { put(result, value, error) }
    }

    fn nd_agent_series_replay_reached(
        cursor: *const RRDENG_SERIES_CURSOR,
        span: u32,
        time: i64,
    ) -> bool {
        with(|state| {
            let cursor = state.reader("nd_agent_series_replay_reached", cursor, span);
            cursor.is_some_and(|cursor| {
                let (reader, ..) = cursor.at(span);
                reader.keep_from <= time && time <= reader.scanned_to
            })
        })
    }

    fn nd_agent_series_replay_begin(
        cursor: *mut RRDENG_SERIES_CURSOR,
        span: u32,
        first: i64,
        last: i64,
        poll: *const Poll<'_>,
        error: *mut sys::ReadError,
    ) -> bool {
        // SAFETY: the poll is that of this call.
        let goes_on = unsafe { goes_on(poll) };
        let result = with(|state| {
            let Some(cursor) = state.reader("nd_agent_series_replay_begin", cursor, span) else {
                return Err(read_error(ReadCause::Unknown));
            };
            let (reader, ..) = cursor.at(span);
            reader.check(Some(goes_on))?;
            if first < reader.keep_from || last > reader.scanned_to || last < first {
                return reader.fail(read_error(ReadCause::Descriptor));
            }
            reader.replay = Some(Replay { next: first, last });
            reader.replay_run.0 = 0;
            Ok(())
        });
        // SAFETY: the caller gives a place to write to.
        unsafe { succeeded(result, error) }
    }

    fn nd_agent_series_replay_extend(
        cursor: *mut RRDENG_SERIES_CURSOR,
        span: u32,
        last: i64,
        error: *mut sys::ReadError,
    ) -> bool {
        let result = with(|state| {
            let Some(cursor) = state.reader("nd_agent_series_replay_extend", cursor, span) else {
                return Err(read_error(ReadCause::Unknown));
            };
            let (reader, ..) = cursor.at(span);
            reader.check(None)?;
            match &mut reader.replay {
                Some(replay) if replay.last <= last && last <= reader.scanned_to => {
                    replay.last = last;
                    reader.replay_run.0 = 0;
                    Ok(())
                }
                _ => reader.fail(read_error(ReadCause::Descriptor)),
            }
        });
        // SAFETY: the caller gives a place to write to.
        unsafe { succeeded(result, error) }
    }

    fn nd_agent_series_replay_next(
        cursor: *mut RRDENG_SERIES_CURSOR,
        span: u32,
        counter: *mut SeriesCounter,
        poll: *const Poll<'_>,
        slot: *mut sys::SeriesSlot,
        values: *mut f64,
        count: *mut u32,
        error: *mut sys::ReadError,
    ) -> MaybeUninit<SeriesRead> {
        // SAFETY: the caller gives a counter or null, the count, and the poll of this call.
        let (mut counter, asked, goes_on) =
            unsafe { (counter.as_mut(), *count, || goes_on(poll)) };
        let result = with(|state| {
            let cursor = state.reader("nd_agent_series_replay_next", cursor, span);
            let cursor = cursor.ok_or_else(after_fault)?;
            let (is_counter, found) = (cursor.counter, cursor.replay_next(span, counter.as_deref_mut(), goes_on)?);
            let Some((found, held)) = found else {
                return Ok(None);
            };
            let more = match held {
                Some(held) if counter.is_some() == is_counter => cursor.read_on(held, &found, counter, asked),
                _ => Vec::new(),
            };
            let (reader, _, work) = cursor.at(span);
            reader.replay_run = (more.len() as u32, found.cadence);
            work.replayed += more.len() as u64;
            if let Some(replay) = &mut reader.replay {
                replay.next += more.len() as i64 * i64::from(found.cadence);
            }
            // SAFETY: the caller gives room for as many values as it asked for.
            unsafe {
                values.copy_from_nonoverlapping(more.as_ptr(), more.len());
                count.write(more.len() as u32);
            }
            Ok(Some(found))
        });
        // SAFETY: the caller gives places to write to.
        unsafe { put(result, slot, error) }
    }

    fn nd_agent_series_replay_stop(
        cursor: *mut RRDENG_SERIES_CURSOR,
        span: u32,
        keep_position: bool,
    ) {
        with(|state| {
            let cursor = state.reader("nd_agent_series_replay_stop", cursor, span);
            if let Some(cursor) = cursor.filter(|_| !keep_position) {
                cursor.at(span).0.replay = None;
            }
        });
    }

    fn nd_agent_series_release(
        cursor: *mut RRDENG_SERIES_CURSOR,
        span: u32,
        first: i64,
        poll: *const Poll<'_>,
        error: *mut sys::ReadError,
    ) -> bool {
        // SAFETY: the poll is that of this call.
        let goes_on = unsafe { goes_on(poll) };
        let result = with(|state| {
            let broken = state.storage.read_error;
            let Some(cursor) = state.reader("nd_agent_series_release", cursor, span) else {
                return Err(read_error(ReadCause::Unknown));
            };
            let (reader, ..) = cursor.at(span);
            reader.check(None)?;
            if first < reader.keep_from {
                return Ok(());
            }
            if first > reader.scanned_to {
                if first != reader.scanned_to + 1 || first > reader.last {
                    return reader.fail(read_error(ReadCause::Descriptor));
                }
                cursor.next_page(span, first, broken, goes_on)?;
            }
            let (reader, stored, _) = cursor.at(span);
            reader.check(Some(goes_on))?;
            reader.trim(stored, first);
            reader.replay = None;
            Ok(())
        });
        // SAFETY: the caller gives a place to write to.
        unsafe { succeeded(result, error) }
    }

    fn nd_agent_series_trim(cursor: *mut RRDENG_SERIES_CURSOR, span: u32, first: i64) {
        with(|state| {
            if let Some(cursor) = state.reader("nd_agent_series_trim", cursor, span) {
                let (reader, stored, _) = cursor.at(span);
                reader.trim(stored, first);
            }
        });
    }
}

impl State {
    /// A slot of the front page of a span, if the caller may read it.
    fn front(
        &mut self,
        function: &str,
        pointer: *mut RRDENG_SERIES_CURSOR,
        span: u32,
        position: u32,
        to_counter: bool,
    ) -> Result<Held, (SeriesRead, ReadError)> {
        let cursor = self
            .reader(function, pointer, span)
            .ok_or_else(after_fault)?;
        let is_counter = cursor.counter;
        let (reader, stored, _) = cursor.at(span);
        let page = reader.front;
        let geometry = page.map(|page| reader.pages(stored)[page].geometry());
        match (page, geometry) {
            (Some(page), Some(geometry)) if position < geometry.entries => {
                if to_counter && !is_counter {
                    self.fault(format!("{function} gets a counter for a gauge"));
                    return Err(after_fault());
                }
                let held = Held {
                    span: span as usize,
                    page,
                    position: position as usize,
                    replay: false,
                };
                Ok(held)
            }
            _ => {
                self.fault(format!(
                    "{function} needs a front page with slot {position}"
                ));
                Err(after_fault())
            }
        }
    }
}
