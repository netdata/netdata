// SPDX-License-Identifier: GPL-3.0-or-later
//! The way along a series.
use super::{
    ReadGroup, Series, TIERS,
    raw::{Found, Readers, Run, SlotError},
    series::{ceil_seconds, first_second, floor_seconds},
};
use crate::{
    ReadError, Stop,
    sys::storage::{SeriesCounter, SeriesPage, SeriesSlot, SeriesSpan, SlotState},
};

/// What a cursor reads, and how.
#[derive(Clone, Copy, Debug)]
pub struct CursorOptions {
    /// The first millisecond of the samples. What lies outside of the range of the series has no samples.
    pub start_ms: i64,
    /// The last millisecond of the samples, included.
    pub end_ms: i64,
    /// Keep all pages in memory that a replay can need. Else the cursor keeps only the first and the last one between two
    /// calls, and a replay gets the others from the page cache or from the disk again: slower, with less memory.
    pub pin_window: bool,
    /// Pages of older Agents can have a counter that goes down. With this it goes up by the same amount, as it does in
    /// new pages.
    pub absolute: bool,
}

/// A sample.
#[derive(Clone, Copy, Debug, PartialEq)]
pub struct Sample {
    /// The time in milliseconds. It is always a full second.
    pub time_ms: i64,
    /// The mean of a gauge. It is NAN only when a coarse slot says that it is made of no samples.
    ///
    /// For a counter it is the sum of all that was counted, starting anywhere, and smaller than the one before when the
    /// counter began again.
    ///
    /// `None`: nothing was collected at this time. A hole between two pages gives one such sample, whatever its length, at
    /// its first missing time.
    pub value: Option<f64>,
}

/// What a cursor found.
#[derive(Clone, Copy, Debug, PartialEq)]
pub enum Next {
    /// The next sample.
    Sample(Sample),
    /// There is no sample up to the asked time. There may be a later one.
    Later,
    /// There is no sample any more.
    End,
}

/// Why a cursor has no answer. It is this small because it is in the result for each sample.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum CursorError {
    /// The storage engine could not read, and [`Cursor::error`] says why. Each later call gives the same.
    Read,
    /// The replay would begin before the kept samples, or after those that were read. The cursor can still be used.
    OutsideWindow,
    /// [`Cursor::replay_next`] without [`Cursor::replay`], or after a release that ended the replay. The cursor can still
    /// be used.
    NoReplay,
}

/// The work of a cursor so far.
#[derive(Clone, Copy, Debug, Default, Eq, PartialEq)]
pub struct CursorUsage {
    /// The slots that were read from each tier. Those that a replay reads again do not count, except for the last slot of a
    /// coarse tier before a finer one.
    pub points: [u64; TIERS],
    /// The pages that were read from each tier.
    pub pages: [u64; TIERS],
    /// The slots that were added to the running sum of a counter, those of a replay included.
    pub folds: u64,
    /// The readers of the storage engine that were opened: one for each tier that the cursor came to.
    pub readers: u64,
    /// The pages that were looked up in the page cache.
    pub lookups: u64,
    /// The pages that were taken from the page cache or from the disk, those of a replay included.
    pub acquired_pages: u64,
    /// The slots that a replay decoded.
    pub replayed: u64,
    /// The slots that were decoded only to get to a later one of the same page.
    pub codec_prefix: u64,
    /// The slots that were added up only to know a counter at a later one of the same page.
    pub counter_prefix: u64,
}

/// Reads the samples of a [`Series`], forward and, within a window, again.
///
/// ```text
///         start              from            to                        end
///   ---------|----------------|===============|-------------------------|------
///              given up          the window      next() reads from here
/// ```
/// - [`next`](Self::next) reads the next sample, and the window grows with it.
/// - [`replay`](Self::replay) goes back into the window, and [`replay_next`](Self::replay_next) reads from there. This does
///   not move `next`.
/// - [`release`](Self::release) gives up the older part of the window, so that the storage engine can free its pages.
///
/// Values of a counter from `next` and from a replay fit together: each sample has the same value every time.
///
/// It keeps its series and its group.
pub struct Cursor {
    // What `next` needs for each sample comes first.
    readers: Readers,
    bound: Bound,
    /// What C has read ahead for `next`: the slots from `bound.position` on.
    forward_run: Run,
    /// The same for a replay: slots with this cadence, after the last one that was returned.
    replay_run: Run,
    replay_cadence: u32,
    /// The replay reads one slot at a time.
    replay_singly: bool,
    /// The slots that C has read ahead for replays, and that nobody asked for.
    replay_dropped: u64,
    /// The page of `next`, if `page_held`.
    page: SeriesPage,
    page_held: bool,
    replaying: bool,
    /// The window starts later than C knows.
    trim_owed: bool,
    /// Bit `n`: span `n` was begun by the current replay.
    begun: u16,
    /// Where a replay starts. `None`: where `next` is.
    from: Option<Position>,
    /// The window has the samples from here ...
    from_ms: i64,
    /// ... up to here.
    to_ms: i64,
    forward: Way,
    replay: Way,
    /// The last second of the cursor.
    last: i64,

    end_ms: i64,
    marker: Option<Marker>,
    /// What C knows about the next span.
    ahead: Option<usize>,
    only_ends: bool,
    error: Option<ReadError>,
    // Each second of the series counts once, so 32 bits are enough.
    points: [u32; TIERS],
    pages: [u32; TIERS],
    folds: u64,
    /// The last `until_ms` of this replay.
    #[cfg(debug_assertions)]
    replay_until_ms: i64,
}

/// A place in the series, with all that is needed to read on from there.
#[derive(Clone, Copy)]
struct Position {
    /// The first second that was not read. After the last second of the cursor there is nothing to read.
    next: i64,
    counter: SeriesCounter,
    /// The span that was read last.
    span: Option<u8>,
    /// The span before which the last coarse slot was looked at. 0 is none: nothing lies before the first span.
    checked_seam: u8,
}

/// One of the two ways along the series. Samples before `wanted` are read and not returned.
#[derive(Clone, Copy)]
struct Way {
    at: Position,
    wanted: i64,
}

#[derive(Clone, Copy, Eq, PartialEq)]
enum Which {
    Forward,
    Replay,
}

/// The slots of the held page that `next` reads without looking at anything else.
#[derive(Clone, Copy, Default)]
struct Bound {
    /// The next slot. There is none when it is not below `limit`.
    position: u32,
    limit: u32,
    /// The first slot that is not in the usage yet.
    counted: u32,
    /// `next_releasing` may give up a sample while it returns it.
    gives_up: bool,
    /// `next` reads one slot at a time.
    singly: bool,
}

/// `Position::next` of a way that has ended, wherever the cursor ends.
const NOTHING_LEFT: i64 = i64::MAX;

/// The start of a hole that was found and is after the asked time.
#[derive(Clone, Copy)]
struct Marker {
    time: i64,
    gap_end: i64,
}

/// The first slot of the page that is not before `next`.
#[inline(always)]
fn position_in(page: &SeriesPage, next: i64) -> u64 {
    let distance = (next - page.first).max(0) as u64;
    if page.cadence == 1 {
        distance
    } else {
        distance.div_ceil(u64::from(page.cadence))
    }
}

fn time_of(page: &SeriesPage, position: u64) -> i64 {
    page.first + position as i64 * i64::from(page.cadence)
}

fn value_of(slot: &SeriesSlot) -> Option<f64> {
    (slot.state == SlotState::Number).then_some(slot.value)
}

fn sample(time: i64, value: Option<f64>) -> Next {
    Next::Sample(Sample {
        time_ms: time * 1000,
        value,
    })
}

/// The last second that a span can serve, with the coarse slot that reaches into the next one.
fn reach(span: &SeriesSpan) -> i64 {
    span.last + i64::from(span.boundary)
}

impl Cursor {
    pub(super) fn new(series: Series, group: ReadGroup, options: CursorOptions) -> Self {
        let last = floor_seconds(options.end_ms).min(series.last()).max(0);
        let wanted = first_second(options.start_ms);
        // All cursors of a counter start at the same slot, so that they agree about its value.
        let start = series.first().min(series.spans()[0].first);
        let next = if series.is_counter() {
            start
        } else {
            start.max(wanted)
        };
        let at = Position {
            next: if wanted > last { NOTHING_LEFT } else { next },
            counter: SeriesCounter {
                value: 0.0,
                started: false,
            },
            span: None,
            checked_seam: 0,
        };
        let way = Way { at, wanted };
        let only_ends = !options.pin_window;
        let mut cursor = Self {
            readers: Readers::new(series, group, last, only_ends, options.absolute),
            bound: Bound::default(),
            forward_run: Run::default(),
            replay_run: Run::default(),
            replay_cadence: 0,
            replay_singly: false,
            replay_dropped: 0,
            page: SeriesPage {
                first: 0,
                last: 0,
                cadence: 0,
                entries: 0,
            },
            page_held: false,
            replaying: false,
            trim_owed: false,
            begun: 0,
            from: Some(at),
            from_ms: options.start_ms,
            // Nothing is read yet, so the window is empty.
            to_ms: options.start_ms.saturating_sub(1),
            forward: way,
            replay: way,
            last,
            end_ms: options.end_ms,
            marker: None,
            ahead: Some(0),
            only_ends,
            error: None,
            points: [0; TIERS],
            pages: [0; TIERS],
            folds: 0,
            #[cfg(debug_assertions)]
            replay_until_ms: i64::MIN,
        };
        cursor.tell_ahead();
        cursor
    }

    /// The next sample that is not after `until_ms`.
    ///
    /// `until_ms` must not be before the end of the window. That is the latest of: the last sample that was returned, an
    /// `until_ms` that was answered with [`Next::Later`], and what was released. After [`Next::End`] it is the end of the
    /// cursor. Before the first call it is the millisecond before the start. So `until_ms` can be smaller than in the call
    /// before, when that call returned a sample.
    #[inline]
    pub fn next(&mut self, until_ms: i64, stop: &Stop<'_>) -> Result<Next, CursorError> {
        self.next_bound::<false>(until_ms, stop)
    }

    /// As [`next`](Self::next), for a caller that never reads a sample again: where it costs nothing, the cursor gives up
    /// a sample while it returns it. Then [`is_window_empty`](Self::is_window_empty) is true. The caller releases the
    /// other ones itself, when it wants to.
    #[inline]
    pub fn next_releasing(&mut self, until_ms: i64, stop: &Stop<'_>) -> Result<Next, CursorError> {
        self.next_bound::<true>(until_ms, stop)
    }

    /// All samples that were returned are given up.
    #[inline]
    pub fn is_window_empty(&self) -> bool {
        self.from_ms > self.to_ms
    }

    /// Gives up the samples before `from_ms`, and ends the replay. It does nothing when they are given up already. When
    /// `from_ms` is after the last sample that was read, `next` goes on from there.
    ///
    /// `from_ms` must not be more than one millisecond after the end of the cursor. The storage engine takes that for an
    /// error, and the cursor fails.
    #[inline]
    pub fn release(&mut self, from_ms: i64, stop: &Stop<'_>) -> Result<(), CursorError> {
        if self.gives_up_last(from_ms) {
            self.from = None;
            self.from_ms = from_ms;
            self.trim_owed = true;
            return Ok(());
        }
        self.release_unbound(from_ms, stop)
    }

    /// The release comes directly after the last sample, all that is kept is on the bound page, and the page stays.
    #[inline(always)]
    fn gives_up_last(&self, from_ms: i64) -> bool {
        self.bound.position < self.bound.limit
            && self.spans().len() == 1
            && from_ms == self.forward.at.next * 1000 - 999
            && from_ms == self.to_ms + 1
            && self.from_ms > self.page.first * 1000
            && !self.replaying
    }

    #[inline(never)]
    fn release_unbound(&mut self, from_ms: i64, stop: &Stop<'_>) -> Result<(), CursorError> {
        self.check()?;
        if from_ms <= self.from_ms {
            return Ok(());
        }
        self.pay_trim();
        let first = ceil_seconds(from_ms);
        // Directly after the last read there is nothing to read again. The next page must not be opened only to give up
        // this one.
        let empty = from_ms.saturating_sub(1) == self.to_ms;
        self.drop_replay_run();
        if !empty {
            self.unread(Which::Forward);
        }
        if let Some(marker) = self.marker
            && marker.time * 1000 < from_ms
        {
            self.marker = None;
            self.advance(Which::Forward, marker.gap_end);
        }
        let mut from = if empty {
            self.forward.at
        } else if from_ms > self.to_ms {
            let from = self.skip_to(from_ms, stop)?;
            self.to_ms = from_ms.saturating_sub(1);
            from
        } else if self.is_on_page(first) {
            Position {
                next: first,
                ..self.forward.at
            }
        } else {
            self.start_replay();
            self.pass(Which::Replay, from_ms, stop)?;
            self.replay.at
        };
        // A coarse slot can end before the release. What is given up is never opened again.
        from.next = from.next.max(first);
        self.from = Some(from);
        self.tell_ahead();
        if self.spans().len() > 1 {
            self.tell_ends(first);
        }
        for i in 0..self.spans().len() {
            if !self.readers.is_open(i) {
                continue;
            }
            if first > reach(&self.span(i)) {
                self.close(i, stop);
            } else if empty {
                self.readers.replay_stop(i, false);
                self.readers.trim(i, first);
            } else if let Err(error) = self.readers.release(i, first, stop) {
                return self.fail(error);
            }
        }
        self.from_ms = from_ms;
        self.replaying = false;
        Ok(())
    }

    /// Starts to read the window again at `first_ms`. A replay that starts after the last read is empty, and stays so when
    /// `next` goes on.
    ///
    /// When the window starts inside of a hole, the rest of the hole is a sample without a value.
    pub fn replay(&mut self, first_ms: i64, stop: &Stop<'_>) -> Result<(), CursorError> {
        self.check()?;
        self.pay_trim();
        if first_ms < self.from_ms || first_ms > self.from_ms.max(self.to_ms) {
            return Err(CursorError::OutsideWindow);
        }
        self.drop_replay_run();
        self.replay_singly = false;
        self.replaying = true;
        #[cfg(debug_assertions)]
        {
            self.replay_until_ms = i64::MIN;
        }
        self.start_replay();
        if first_ms > self.to_ms {
            self.replay.at.next = NOTHING_LEFT;
            return Ok(());
        }
        let first = ceil_seconds(first_ms);
        self.pass(Which::Replay, first_ms, stop)?;
        // `replay_next` can be asked for a time before the start. C must not be: it has read up to here.
        self.replay.at.next = self.replay.at.next.max(first);
        Ok(())
    }

    /// The next sample of the replay that is not after `until_ms`, or [`Next::End`]. It is never [`Next::Later`]. After
    /// `End` a call with a later `until_ms` goes on.
    ///
    /// `until_ms` must not be smaller than in the call before, unless a new replay was started.
    pub fn replay_next(&mut self, until_ms: i64, stop: &Stop<'_>) -> Result<Next, CursorError> {
        self.check()?;
        if !self.replaying {
            return Err(CursorError::NoReplay);
        }
        self.check_replay_until(until_ms);
        let until_ms = until_ms.min(self.to_ms);
        if let Some(next) = self.replayed(floor_seconds(until_ms)) {
            return Ok(next);
        }
        let next = self.step(Which::Replay, until_ms, stop);
        if let Ok(Next::Sample(_)) = next {
            return next;
        }
        if self.only_ends
            && let Some(span) = self.replay.at.span.map(usize::from)
            && self.readers.is_open(span)
        {
            // The slots that were read ahead can end before C sees the end of the replay. Then its page stays in the memory.
            self.readers.replay_stop(span, true);
        }
        next.map(|_| Next::End)
    }

    /// Why the cursor failed, after [`CursorError::Read`]. When the cause is
    /// [`ReadCause::Cancelled`](crate::ReadCause::Cancelled), [`Stop::interrupted`] says more.
    pub fn error(&self) -> Option<ReadError> {
        self.error
    }

    /// The work so far. It is right at any time, but it takes a moment: ask once, at the end.
    pub fn usage(&self) -> CursorUsage {
        let work = self.readers.work();
        let mut usage = CursorUsage {
            points: self.points.map(u64::from),
            pages: self.pages.map(u64::from),
            folds: self.folds,
            readers: work.readers,
            lookups: work.lookups,
            acquired_pages: work.pages,
            // C has counted what it read ahead.
            replayed: work.replayed - self.replay_dropped - u64::from(self.replay_run.len()),
            codec_prefix: work.codec_prefix,
            counter_prefix: work.counter_prefix,
        };
        let uncounted = self.uncounted();
        usage.points[self.tier(self.bound_span())] += u64::from(uncounted);
        if self.is_counter() {
            usage.folds += u64::from(uncounted);
        }
        usage
    }

    fn spans(&self) -> &[SeriesSpan] {
        self.readers.series().spans()
    }

    fn span(&self, i: usize) -> SeriesSpan {
        self.spans()[i]
    }

    fn tier(&self, span: usize) -> usize {
        self.span(span).tier as usize
    }

    #[inline(always)]
    fn is_counter(&self) -> bool {
        self.readers.series().is_counter()
    }

    fn check_replay_until(&mut self, until_ms: i64) {
        #[cfg(debug_assertions)]
        {
            let before = std::mem::replace(&mut self.replay_until_ms, until_ms);
            assert!(
                until_ms >= before,
                "a replay is asked for less than before: {until_ms} after {before}"
            );
        }
        #[cfg(not(debug_assertions))]
        let _ = until_ms;
    }

    fn way(&self, which: Which) -> &Way {
        match which {
            Which::Forward => &self.forward,
            Which::Replay => &self.replay,
        }
    }

    fn has_ended(&self, which: Which) -> bool {
        self.way(which).at.next > self.last
    }

    fn at(&mut self, which: Which) -> &mut Position {
        match which {
            Which::Forward => &mut self.forward.at,
            Which::Replay => &mut self.replay.at,
        }
    }

    /// The next sample from the bound page. All else is in other functions, so that this stays small.
    #[inline(always)]
    fn next_bound<const RELEASING: bool>(
        &mut self,
        until_ms: i64,
        stop: &Stop<'_>,
    ) -> Result<Next, CursorError> {
        debug_assert!(
            self.error.is_some() || until_ms >= self.to_ms,
            "a cursor is asked for the time before the end of its window: {until_ms} before {}",
            self.to_ms
        );
        let Bound {
            position, limit, ..
        } = self.bound;
        if position >= limit {
            return self.next_unbound(until_ms, stop);
        }
        let time = time_of(&self.page, position.into());
        let time_ms = time * 1000;
        if time_ms > until_ms {
            self.to_ms = until_ms;
            return Ok(Next::Later);
        }
        if !self.readers.has(&self.forward_run) {
            self.read_values(until_ms)?;
        }
        let value = self.readers.take_value(&mut self.forward_run);
        // The page stays, and nothing older than this sample is kept.
        let released = RELEASING
            && self.from_ms == time_ms - 999
            && self.bound.gives_up
            && position + 1 < limit
            && !self.replaying
            && (time_ms < until_ms || value.is_some());
        // Saving the position costs time, so not when it is given up at once.
        if !released {
            self.keep_from_here();
        }
        self.bound.position = position + 1;
        self.pass_value(Which::Forward, time, value);
        self.to_ms = time_ms;
        if released {
            self.from = None;
            self.from_ms = time_ms + 1;
            self.trim_owed = true;
        }
        Ok(Next::Sample(Sample { time_ms, value }))
    }

    /// Reads the values from the next slot of the bound page on. It does not read on after `until_ms`: when the caller
    /// takes all samples up to there, C is at the place from which a release or a replay goes on.
    #[inline(always)]
    fn read_values(&mut self, until_ms: i64) -> Result<(), CursorError> {
        self.unread(Which::Forward);
        let Bound {
            position, limit, ..
        } = self.bound;
        let (time, cadence) = (time_of(&self.page, position.into()), self.page.cadence);
        let mut more = (floor_seconds(until_ms) - time).min(u32::MAX.into()) as u32;
        if cadence != 1 {
            more /= cadence;
        }
        let count = if self.bound.singly {
            1
        } else {
            more.min(limit - position - 1) + 1
        };
        let span = self.bound_span();
        let mut counter = self.forward.at.counter;
        let counter_or_none = self.is_counter().then_some(&mut counter);
        let run = &mut self.forward_run;
        match self
            .readers
            .read_values(span, position, count, counter_or_none, run)
        {
            Ok(()) => Ok(()),
            Err(error) => self.fail_slot(Some(span), error),
        }
    }

    /// Goes on after a value that was taken from a run.
    #[inline(always)]
    fn pass_value(&mut self, which: Which, time: i64, value: Option<f64>) {
        let (run, at) = match which {
            Which::Forward => (&self.forward_run, &mut self.forward.at),
            Which::Replay => (&self.replay_run, &mut self.replay.at),
        };
        at.next = time + 1;
        if self.readers.series().is_counter() {
            at.counter.value = match value {
                Some(value) if run.len() != 0 => value,
                // The last slot of a run can change the sum without a value.
                _ => self.readers.sum_after_run(),
            };
        }
    }

    /// Puts C back to where the cursor is, when it has read values that were not returned. It decodes the page again, so
    /// after that the cursor reads one slot at a time: until the next page, or the next replay.
    fn unread(&mut self, which: Which) {
        let (run, at) = match which {
            Which::Forward => (&mut self.forward_run, &self.forward.at),
            Which::Replay => (&mut self.replay_run, &self.replay.at),
        };
        if run.len() == 0 {
            return;
        }
        let span = at.span.map_or(0, usize::from);
        self.readers.unread(span, which == Which::Replay, run);
        match which {
            Which::Forward => self.bound.singly = true,
            Which::Replay => self.replay_singly = true,
        }
    }

    /// Forgets what C has read ahead for a replay that ends or starts again. C then has nothing to put back.
    fn drop_replay_run(&mut self) {
        self.replay_dropped += u64::from(self.replay_run.len());
        self.replay_run = Run::default();
    }

    /// The span of the bound page.
    fn bound_span(&self) -> usize {
        self.forward.at.span.map_or(0, usize::from)
    }

    /// The next sample of the replay, if C has read it ahead.
    #[inline(always)]
    fn replayed(&mut self, until: i64) -> Option<Next> {
        if !self.readers.has(&self.replay_run) {
            return None;
        }
        let time = self.replay.at.next - 1 + i64::from(self.replay_cadence);
        if time > until {
            return None;
        }
        let value = self.readers.take_value(&mut self.replay_run);
        self.pass_value(Which::Replay, time, value);
        self.folds += u64::from(self.is_counter());
        Some(sample(time, value))
    }

    #[inline(never)]
    fn next_unbound(&mut self, until_ms: i64, stop: &Stop<'_>) -> Result<Next, CursorError> {
        self.check()?;
        self.pay_trim();
        self.keep_from_here();
        // A counter was started before the first sample of this cursor. What lies between is not kept.
        if self
            .from
            .is_some_and(|from| from.next < self.forward.wanted)
        {
            self.from = Some(self.skip_to(self.from_ms, stop)?);
        }
        if let Some(marker) = self.marker {
            if marker.time * 1000 > until_ms {
                self.to_ms = until_ms;
                return Ok(Next::Later);
            }
            self.marker = None;
            self.advance(Which::Forward, marker.gap_end);
            self.to_ms = marker.time * 1000;
            self.tell_ahead();
            return Ok(sample(marker.time, None));
        }
        let next = self.step(Which::Forward, until_ms, stop)?;
        self.to_ms = match next {
            Next::Sample(sample) => sample.time_ms,
            Next::Later => until_ms,
            Next::End => self.end_ms,
        };
        if next != Next::End {
            self.bind();
        }
        self.tell_ahead();
        Ok(next)
    }

    /// Binds the held page, if `next` can read it without looking at anything else.
    fn bind(&mut self) {
        let (at, page) = (&self.forward.at, &self.page);
        let Some(i) = at.span.map(usize::from) else {
            return;
        };
        if !self.page_held {
            return;
        }
        debug_assert!(
            self.marker.is_none(),
            "a hole that waits comes before the page"
        );
        if self.is_counter() && !at.counter.started {
            return;
        }
        let span = self.span(i);
        let mut last = page.last.min(span.last).min(self.last);
        if i + 1 < self.spans().len() {
            // After the last second of a span C has to know the next one.
            last = last.min(span.last - 1);
        }
        if at.next > last {
            return;
        }
        let slots = (last - page.first) as u64 / u64::from(page.cadence) + 1;
        let limit = slots.min(u64::from(page.entries)) as u32;
        let position = position_in(page, at.next);
        if position < u64::from(limit) {
            let position = position as u32;
            self.bound = Bound {
                position,
                limit,
                counted: position,
                gives_up: self.spans().len() == 1 && page.cadence == 1,
                singly: false,
            };
        }
    }

    /// The slots of the bound page that were read since it was bound.
    fn uncounted(&self) -> u32 {
        self.bound.position - self.bound.counted
    }

    fn unbind(&mut self) {
        let uncounted = self.uncounted();
        if uncounted != 0 {
            let tier = self.tier(self.bound_span());
            self.points[tier] += uncounted;
            if self.is_counter() {
                self.folds += u64::from(uncounted);
            }
        }
        self.bound = Bound::default();
    }

    fn check(&self) -> Result<(), CursorError> {
        if self.error.is_some() {
            Err(CursorError::Read)
        } else {
            Ok(())
        }
    }

    #[cold]
    #[inline(never)]
    fn fail<T>(&mut self, error: ReadError) -> Result<T, CursorError> {
        self.error.get_or_insert(error);
        self.unbind();
        self.tell_ahead();
        Err(CursorError::Read)
    }

    /// `span` is given when the slot counts as a point.
    #[cold]
    #[inline(never)]
    fn fail_slot<T>(&mut self, span: Option<usize>, error: SlotError) -> Result<T, CursorError> {
        // A slot that was read counts, also when it could not be added.
        let (error, points, folds) = match error {
            SlotError::Read(error) => (error, 0, 0),
            SlotError::Start(error) => (error, 1, 0),
            SlotError::Add(error) => (error, 1, 1),
        };
        if let Some(span) = span {
            let tier = self.tier(span);
            self.points[tier] += points;
        }
        self.folds += folds;
        self.fail(error)
    }

    /// Says to C where `next` reads on. Other cursors read ahead for this one, so C must know it before any call that may
    /// read from the disk, and after each change.
    fn tell_ahead(&mut self) {
        let span = if self.error.is_some() || self.has_ended(Which::Forward) {
            None
        } else {
            self.next_span(Which::Forward)
        };
        if span != self.ahead {
            self.ahead = span;
            self.readers.set_ahead(span);
        }
    }

    /// Says to C which spans have the ends of the window that starts at `first`.
    fn tell_ends(&mut self, first: i64) {
        if self.only_ends {
            let lower = self.spans().iter().position(|span| first <= reach(span));
            self.readers
                .set_ends(lower, self.forward.at.span.map(usize::from));
        }
    }

    /// `next_bound` gives samples up without a word to C. Each call but the next bound sample has to say it first.
    fn pay_trim(&mut self) {
        if self.trim_owed {
            self.trim_owed = false;
            self.readers.trim(0, self.first_kept());
        }
    }

    fn first_kept(&self) -> i64 {
        first_second(self.from_ms)
    }

    #[inline(always)]
    fn keep_from_here(&mut self) {
        if self.from.is_none() {
            self.from = Some(self.forward.at);
        }
    }

    /// The span that has the next second. `None`: they are all before it.
    fn next_span(&self, which: Which) -> Option<usize> {
        let Position { next, span, .. } = self.way(which).at;
        let start = usize::from(span.unwrap_or(0));
        let rest = self.spans()[start..].iter();
        rest.take_while(|span| span.last < next)
            .count()
            .checked_add(start)
            .filter(|&span| span < self.spans().len())
    }

    /// Goes on after `time`.
    fn advance(&mut self, which: Which, time: i64) {
        self.at(which).next = time.min(self.last) + 1;
    }

    /// Opens the reader of a span, if it has none, and goes on there.
    fn enter(&mut self, which: Which, span: usize, stop: &Stop<'_>) -> Result<(), CursorError> {
        let opened = !self.readers.is_open(span);
        if !opened && self.way(which).at.span == Some(span as u8) {
            return Ok(());
        }
        self.at(which).span = Some(span as u8);
        if which == Which::Forward {
            self.page_held = false;
        }
        if opened && let Err(error) = self.readers.open(span, stop) {
            return self.fail(error);
        }
        if opened || which == Which::Forward {
            self.tell_ends(self.first_kept());
        }
        Ok(())
    }

    fn close(&mut self, span: usize, stop: &Stop<'_>) {
        if self.forward.at.span == Some(span as u8) {
            debug_assert!(
                self.forward_run.len() == 0,
                "the slots of a span are read or given back before its reader is closed"
            );
            self.unbind();
            self.page_held = false;
        }
        self.readers.close(span, stop);
    }

    /// The next page or hole that does not end before `time`.
    fn page_at(&mut self, span: usize, time: i64, stop: &Stop<'_>) -> Result<Found, CursorError> {
        self.tell_ahead();
        let keep_from = self.first_kept();
        loop {
            match self.readers.next_page(span, keep_from, stop) {
                Ok(Found::Page(page) | Found::Gap(page)) if page.last < time => {}
                Ok(found) => return Ok(found),
                Err(error) => return self.fail(error),
            }
        }
    }

    /// The next sample up to `until_ms`. One after it stays where it is.
    #[inline(never)]
    fn step(&mut self, which: Which, until_ms: i64, stop: &Stop<'_>) -> Result<Next, CursorError> {
        self.check()?;
        if which == Which::Forward {
            self.unbind();
        }
        let until = floor_seconds(until_ms);
        while !self.has_ended(which) {
            if which == Which::Replay && self.replay.at.next > until {
                return Ok(Next::End);
            }
            let Some(span) = self.next_span(which) else {
                return Ok(Next::End);
            };
            let found = match (self.seam_before(which, span), which) {
                (Some(time), _) => self.seam(which, span, time, until, stop)?,
                (None, Which::Forward) => self.forward_slot(span, until, stop)?,
                (None, Which::Replay) => self.replay_slot(span, until, stop)?,
            };
            match found {
                None => {}
                Some(Next::Sample(sample))
                    if sample.time_ms < self.way(which).wanted.saturating_mul(1000) => {}
                Some(next) => return Ok(next),
            }
        }
        Ok(Next::End)
    }

    /// Reads all samples before `ms`.
    fn pass(&mut self, which: Which, ms: i64, stop: &Stop<'_>) -> Result<(), CursorError> {
        while let Next::Sample(_) = self.step(which, ms.saturating_sub(1), stop)? {}
        Ok(())
    }

    /// Reads forward to the first sample that is not before `from_ms`, and returns this place.
    fn skip_to(&mut self, from_ms: i64, stop: &Stop<'_>) -> Result<Position, CursorError> {
        // A marker that waits is the first sample from here on. To step over it would leave its next page out.
        if self.marker.is_none() {
            self.pass(Which::Forward, from_ms, stop)?;
        }
        let mut from = self.forward.at;
        from.next = from.next.max(ceil_seconds(from_ms));
        Ok(from)
    }

    /// One slot or one hole of a span. `None`: nothing there, look again from the new place.
    fn forward_slot(
        &mut self,
        i: usize,
        until: i64,
        stop: &Stop<'_>,
    ) -> Result<Option<Next>, CursorError> {
        let span = self.span(i);
        let time = self.forward.at.next.max(span.first);
        self.forward.at.next = time;
        if time > self.last {
            return Ok(Some(Next::End));
        }
        self.enter(Which::Forward, i, stop)?;
        if !self.page_held || time < self.page.first || time > self.page.last {
            self.page_held = false;
            match self.page_at(i, time, stop)? {
                Found::End => {
                    self.advance(Which::Forward, span.last);
                    return Ok(None);
                }
                Found::Gap(gap) => return Ok(self.gap(&gap, span.last, until)),
                Found::Page(page) => {
                    self.page = page;
                    self.page_held = true;
                    self.pages[span.tier as usize] += 1;
                }
            }
        }
        let position = position_in(&self.page, time);
        if position >= u64::from(self.page.entries) {
            self.advance(Which::Forward, self.page.last.min(span.last));
            return Ok(None);
        }
        let time = time_of(&self.page, position);
        let last = span.last.min(self.last);
        if time > last {
            self.advance(Which::Forward, last);
            return Ok(None);
        }
        if time > until {
            return Ok(Some(Next::Later));
        }
        let is_counter = self.is_counter();
        let counter = is_counter.then_some(&mut self.forward.at.counter);
        let slot = match self.readers.slot(i, position as u32, counter, stop) {
            Ok(slot) => slot,
            Err(error) => return self.fail_slot(Some(i), error),
        };
        self.points[span.tier as usize] += 1;
        self.folds += u64::from(is_counter);
        self.advance(Which::Forward, time);
        Ok(Some(sample(time, value_of(&slot))))
    }

    /// A hole gives one sample without a value, at its first missing time, if one slot would fit into it.
    fn gap(&mut self, gap: &SeriesPage, span_last: i64, until: i64) -> Option<Next> {
        let (duration, cadence) = (gap.last - gap.first + 1, i64::from(gap.cadence));
        let end = gap.last.min(span_last);
        if cadence != 0 && duration >= cadence {
            let time = (gap.first + duration % cadence).max(self.forward.wanted);
            // A span with a boundary has a page at the end of the coarse slot: `rrdeng_read_check_cadence` when C opens a series.
            debug_assert!(
                time >= self.forward.at.next,
                "a hole goes on past the end of a coarse slot"
            );
            if time <= end.min(self.last) {
                if time > until {
                    self.marker = Some(Marker { time, gap_end: end });
                    return Some(Next::Later);
                }
                self.advance(Which::Forward, end);
                return Some(sample(time, None));
            }
        }
        self.advance(Which::Forward, end);
        None
    }

    /// As `forward_slot`. C has the pages of a replay, and gives the holes too.
    fn replay_slot(
        &mut self,
        i: usize,
        until: i64,
        stop: &Stop<'_>,
    ) -> Result<Option<Next>, CursorError> {
        let span = self.span(i);
        let time = self.replay.at.next.max(span.first);
        if time > self.last || time > until {
            return Ok(Some(Next::End));
        }
        if let Some(next) = self.replayed(until) {
            return Ok(Some(next));
        }
        self.unread(Which::Replay);
        self.enter(Which::Replay, i, stop)?;
        let last = span.last.min(self.last).min(until);
        let begun = if self.begun >> i & 1 == 0 {
            self.readers.replay_begin(i, time, last, stop)
        } else {
            self.readers.replay_extend(i, last)
        };
        if let Err(error) = begun {
            return self.fail(error);
        }
        self.begun |= 1 << i;
        let is_counter = self.is_counter();
        let mut counter = self.replay.at.counter;
        let counter_or_none = is_counter.then_some(&mut counter);
        let (slot, run) =
            match self
                .readers
                .replay_next(i, counter_or_none, !self.replay_singly, stop)
            {
                Ok(Some(found)) => found,
                // A later `until` can go on in this span.
                Ok(None) if last < span.last => return Ok(Some(Next::End)),
                Ok(None) => {
                    if self.only_ends {
                        self.readers.replay_stop(i, false);
                        self.begun &= !(1 << i);
                    }
                    self.advance(Which::Replay, span.last);
                    return Ok(None);
                }
                Err(error) => return self.fail_slot(None, error),
            };
        self.replay_run = run;
        self.replay_cadence = slot.cadence;
        if run.len() != 0 {
            counter.value = slot.value;
        }
        self.replay.at.counter = counter;
        self.folds += u64::from(is_counter && slot.state != SlotState::Hole);
        self.advance(Which::Replay, slot.time);
        Ok(Some(sample(slot.time, value_of(&slot))))
    }

    /// The end of the last coarse slot before a finer span, if it was not looked at yet.
    fn seam_before(&self, which: Which, span: usize) -> Option<i64> {
        let at = self.way(which).at;
        if span == 0 || span == usize::from(at.checked_seam) {
            return None;
        }
        let coarse = self.span(span - 1);
        let time = reach(&coarse);
        (coarse.boundary != 0 && at.next <= time).then_some(time)
    }

    /// The last coarse slot has its complete interval, if it has a value. Else the finer span starts where it was, and
    /// only `checked_seam` changes.
    fn seam(
        &mut self,
        which: Which,
        span: usize,
        time: i64,
        until: i64,
        stop: &Stop<'_>,
    ) -> Result<Option<Next>, CursorError> {
        let i = span - 1;
        // The page can be gone when only the ends are kept, so a replay gets it from C.
        let windowed = which == Which::Replay && self.only_ends;
        let slot = if windowed {
            self.seam_in_window(i, time, stop)?
        } else {
            self.seam_on_page(which, i, time, stop)?
        };
        let checked = span as u8;
        let Some(slot) = slot else {
            self.at(which).checked_seam = checked;
            return Ok(None);
        };
        if time > self.last.min(until) {
            // Only `until` can move, and then the slot is read again.
            let last = self.last;
            let at = self.at(which);
            if windowed {
                if time <= until {
                    at.checked_seam = checked;
                    at.next = NOTHING_LEFT;
                }
                self.readers.replay_stop(i, false);
                return Ok(Some(Next::End));
            }
            if time > last {
                at.next = NOTHING_LEFT;
                return Ok(Some(Next::End));
            }
            return Ok(Some(Next::Later));
        }
        self.at(which).checked_seam = checked;
        let value = if self.is_counter() {
            let counter = match which {
                Which::Forward => &mut self.forward.at.counter,
                Which::Replay => &mut self.replay.at.counter,
            };
            match self.readers.take(counter, stop) {
                Ok(value) => {
                    self.folds += 1;
                    Some(value)
                }
                // The slot is counted already.
                Err(error) => return self.fail_slot(None, error),
            }
        } else {
            value_of(&slot)
        };
        if windowed {
            self.readers.replay_stop(i, false);
        }
        self.advance(which, time);
        Ok(Some(sample(time, value)))
    }

    /// The slot of a seam that ends at `time`, from the window that C has. `None`: it has no value.
    fn seam_in_window(
        &mut self,
        i: usize,
        time: i64,
        stop: &Stop<'_>,
    ) -> Result<Option<SeriesSlot>, CursorError> {
        if !self.readers.replay_reached(i, time) {
            return Ok(None);
        }
        debug_assert!(
            self.replay_run.len() == 0,
            "a replay reads a span to its end before the seam"
        );
        self.enter(Which::Replay, i, stop)?;
        self.begun &= !(1 << i);
        if let Err(error) = self.readers.replay_begin(i, time, time, stop) {
            return self.fail(error);
        }
        let cadence = self.span(i).cadence;
        match self.readers.replay_next(i, None, false, stop) {
            Ok(Some((slot, _)))
                if slot.state == SlotState::Number
                    && slot.time == time
                    && slot.cadence == cadence =>
            {
                Ok(Some(slot))
            }
            Ok(_) => {
                self.readers.replay_stop(i, false);
                Ok(None)
            }
            Err(error) => self.fail_slot(None, error),
        }
    }

    /// The same from the page where the reader is.
    fn seam_on_page(
        &mut self,
        which: Which,
        i: usize,
        time: i64,
        stop: &Stop<'_>,
    ) -> Result<Option<SeriesSlot>, CursorError> {
        let span = self.span(i);
        self.enter(which, i, stop)?;
        let page = match self.readers.front_page(i) {
            Some(page) if page.first <= time && time <= page.last => page,
            _ => {
                if which == Which::Forward {
                    self.page_held = false;
                }
                let Found::Page(page) = self.page_at(i, time, stop)? else {
                    return Ok(None);
                };
                self.pages[span.tier as usize] += 1;
                page
            }
        };
        if which == Which::Forward {
            self.page = page;
            self.page_held = true;
        }
        let position = position_in(&page, time);
        if position >= u64::from(page.entries)
            || page.cadence != span.cadence
            || time_of(&page, position) != time
        {
            return Ok(None);
        }
        let slot = match self.readers.slot(i, position as u32, None, stop) {
            Ok(slot) => slot,
            Err(error) => return self.fail_slot(Some(i), error),
        };
        self.points[span.tier as usize] += 1;
        Ok((slot.state == SlotState::Number).then_some(slot))
    }

    fn start_replay(&mut self) {
        self.keep_from_here();
        self.replay = Way {
            at: self.from.unwrap_or(self.forward.at),
            wanted: self.forward.wanted,
        };
        if self.only_ends {
            for i in 0..self.spans().len() {
                if self.readers.is_open(i) {
                    self.readers.replay_stop(i, false);
                }
            }
        }
        self.begun = 0;
    }

    /// Whether the window can start at `first` without reading again. For a gauge it can, when the slot before it was
    /// read and lies on the held page.
    fn is_on_page(&self, first: i64) -> bool {
        let page = &self.page;
        let previous = first - 1;
        !self.is_counter()
            && self.spans().len() == 1
            && self.page_held
            && (page.first..=page.last).contains(&previous)
            && (previous - page.first) % i64::from(page.cadence) == 0
    }
}
