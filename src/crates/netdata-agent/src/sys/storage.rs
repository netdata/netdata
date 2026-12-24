// SPDX-License-Identifier: GPL-3.0-or-later
//! The stored samples of a metric: `src/database/engine/demand-rust.c`.
//!
//! - All times are seconds since the epoch, and an interval has both of its ends.
//! - A *span* is the part of a series that one tier serves. The functions name it by its place in the list of
//!   `nd_agent_series_open`, and the caller never names one outside of that list.
//! - A *page* is a block of samples with a fixed distance, the *cadence*. A *slot* is one place on it. The sample of a
//!   slot stands for the interval that ends at the time of the slot.
//! - A cursor has at most one *reader* for each span. Below, "needs the reader" means that the caller has opened it.
//! - The data of a series and its cursors stays on one thread. No function returns while a lock is held, and none may be
//!   called from the `Poll`.
//! - A function that can fail writes `error` when it fails and only then. After `FAILED` the reader gives the same error
//!   to every later call.
use super::{hosts::RRDHOST, *};

agent_types! {
    /// A metric with the pages that a query may read. The storage engine marks it when it deletes one of them.
    RRDENG_SERIES = struct rrdeng_series;
    /// The open cursors that read ahead for each other: when one reads from the disk, it also takes the pages of the
    /// others that lie in the same block.
    RRDENG_SERIES_GROUP = struct rrdeng_series_group;
    /// The readers of a series, with their pages and decoders.
    RRDENG_SERIES_CURSOR = struct rrdeng_series_cursor;
}

/// The largest number of spans of a series.
pub const SERIES_MAX_SPANS: usize = 9;

/// The largest number of values that C gives at once.
pub const SERIES_MAX_VALUES: usize = 16;

/// The bits of a value that is NAN itself. Any other NAN says that the slot has no value. No arithmetic makes these bits.
pub const SERIES_NAN: u64 = 0x7ff8_0000_0000_0002;

/// Why the storage engine could not read.
#[repr(C)]
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum ReadCause {
    /// The storage engine did not say why.
    Unknown,
    /// The `Poll` ended the read, or the storage engine gave it up.
    Cancelled,
    /// The operating system could not read the file.
    Io,
    /// The block of the page is not what its index says.
    Extent,
    /// The checksum of the block is wrong.
    Checksum,
    /// The block cannot be decompressed.
    Decompression,
    /// The index of the file is wrong, or it asks for something that the reader cannot do.
    Descriptor,
    /// A slot has no valid content.
    Payload,
    /// The data was removed while it was read, because it is older than the retention.
    Expired,
}

/// A failed read. The numbers are 0 when they are not known.
#[repr(C)]
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub struct ReadError {
    /// What went wrong.
    pub cause: ReadCause,
    /// `errno` of the operating system.
    pub system_errno: i32,
    /// The number of the data file.
    pub file: u32,
    /// The place of the block in the file, in units of 4096 bytes.
    pub block: u32,
    /// The slot of the page.
    pub slot: u32,
}

/// What to open a series for.
#[repr(C)]
#[derive(Clone, Copy)]
pub struct SeriesRequest {
    /// The first second, at least 1.
    pub first: i64,
    /// The last second, not before `first`.
    pub last: i64,
    /// With `max_cadence`: the time of the last sample that somebody asks for.
    pub last_evaluation: i64,
    /// The only tier to use, or -1 for all.
    pub tier: i32,
    /// 0 for the finest data. Else one tier is enough, if its samples are at most this many seconds apart.
    pub max_cadence: u32,
    /// With `max_cadence`: finer tiers serve what the chosen one does not have yet at the end.
    pub fine_tail: bool,
    /// The metric is a counter.
    pub counter: bool,
}

/// A part of a series that one tier serves.
#[repr(C)]
#[derive(Clone, Copy, Debug)]
pub struct SeriesSpan {
    pub first: i64,
    pub last: i64,
    /// 0 is the finest one.
    pub tier: u32,
    /// Only for a counter, else 0: `last` plus this is the end of a coarse slot that reaches into the next span. If that
    /// slot has a value, it serves its complete interval.
    pub boundary: u32,
    /// The cadence that the tier has here.
    pub cadence: u32,
}

/// What `nd_agent_series_open` did.
#[cfg_attr(
    not(any(test, feature = "fake")),
    expect(dead_code, reason = "C makes the values")
)]
#[repr(C)]
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum SeriesOpen {
    Ready,
    /// The storage engine has nothing of this metric in the interval.
    NoData,
    Failed,
}

/// A page, or a hole between two pages.
#[repr(C)]
#[derive(Clone, Copy, Debug)]
pub struct SeriesPage {
    /// The time of the first slot, or the first second of the hole.
    pub first: i64,
    /// The time of the last slot, or the last second of the hole.
    pub last: i64,
    /// Never 0 for a page. Of a hole: the cadence of the page after it, or 0.
    pub cadence: u32,
    /// The number of slots. A hole has 0.
    pub entries: u32,
}

/// What `nd_agent_series_next_page` found.
#[cfg_attr(
    not(any(test, feature = "fake")),
    expect(dead_code, reason = "C makes the values")
)]
#[repr(C)]
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum SeriesNext {
    Page,
    Gap,
    /// The span has nothing more.
    End,
    Failed,
}

/// The running value of a counter. It belongs to a place in the series, so the caller keeps one for each place that it
/// wants to go on from.
#[repr(C)]
#[derive(Clone, Copy, Debug)]
pub struct SeriesCounter {
    pub value: f64,
    /// False before the first slot. C then takes the start from the page, if the page has one, and sets it.
    pub started: bool,
}

/// What a slot holds.
#[cfg_attr(
    not(any(test, feature = "fake")),
    expect(dead_code, reason = "C makes the values")
)]
#[repr(C)]
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum SlotState {
    Number,
    /// The slot is stored without a value.
    Empty,
    /// No page has this time. Only a replay gives it.
    Hole,
}

/// One slot.
#[repr(C)]
#[derive(Clone, Copy, Debug)]
pub struct SeriesSlot {
    pub time: i64,
    /// The mean of a gauge, or the running value of a counter. NAN when `state` is not `NUMBER`, when the slot of a
    /// counter was only read, and for a gauge when a coarse slot says that it is made of no samples.
    pub value: f64,
    pub cadence: u32,
    pub state: SlotState,
}

/// What reading a slot did.
#[cfg_attr(
    not(any(test, feature = "fake")),
    expect(dead_code, reason = "C makes the values")
)]
#[repr(C)]
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum SeriesRead {
    Slot,
    /// The window of the replay has nothing more.
    End,
    /// The slot could not be read.
    Failed,
    /// The slot was read, but the start of the counter on its page is not valid.
    StartFailed,
    /// The slot was read, but it cannot be added to the counter.
    AddFailed,
}

/// The work of all readers that a cursor had so far.
#[repr(C)]
#[derive(Clone, Copy, Debug, Default, Eq, PartialEq)]
pub struct SeriesWork {
    /// Readers that were opened.
    pub readers: u64,
    /// Pages that were looked up in the page cache.
    pub lookups: u64,
    /// Pages that were taken.
    pub pages: u64,
    /// Slots that a replay decoded.
    pub replayed: u64,
    /// Slots that were decoded only to get to a later one of the same page.
    pub codec_prefix: u64,
    /// Slots that were added up only to know a counter at a later one of the same page.
    pub counter_prefix: u64,
}

unsafe extern "C" {
    /// Opens the stored data of a metric in an interval, and decides which tier serves which part of it.
    ///
    /// The caller has the host pinned, and keeps it so until the series is closed. `uuid` is 16 bytes. Asks `poll`, and
    /// may read indexes from the disk.
    /// - `READY`: writes `series`, which the caller closes with `nd_agent_series_close`, and `count` of `spans`, which has
    ///   room for `SERIES_MAX_SPANS`. There is at least one. They are in the order of time, do not overlap, and are the
    ///   same as long as the series is open.
    /// - `NO_DATA`: writes nothing. `FAILED`: writes only `error`.
    pub fn nd_agent_series_open(
        host: *mut RRDHOST,
        uuid: *const u8,
        request: *const SeriesRequest,
        poll: *const Poll<'_>,
        series: *mut *mut RRDENG_SERIES,
        spans: *mut SeriesSpan,
        count: *mut u32,
        error: *mut ReadError,
    ) -> SeriesOpen;

    /// Closes a series. All of its cursors are freed before.
    pub fn nd_agent_series_close(series: *mut RRDENG_SERIES);

    /// Makes an empty group. The caller frees it with `nd_agent_series_group_free`.
    pub fn nd_agent_series_group_create() -> *mut RRDENG_SERIES_GROUP;

    /// Frees a group. All of its cursors are freed before.
    pub fn nd_agent_series_group_free(group: *mut RRDENG_SERIES_GROUP);

    /// Makes a cursor without a reader. The caller frees it with `nd_agent_series_cursor_free`, before the series and the
    /// group.
    ///
    /// The others of the group read ahead for it up to `last`. It counts as reading span 0 next.
    /// - `only_ends`: between the calls it keeps only the first and the last of its pages pinned, and gets the others again
    ///   when a replay needs them. Else it keeps all pages that a replay can need.
    /// - `absolute`: a negative slot of a counter in an old page counts up, as each slot of a new page does.
    pub fn nd_agent_series_cursor_create(
        group: *mut RRDENG_SERIES_GROUP,
        series: *const RRDENG_SERIES,
        last: i64,
        only_ends: bool,
        absolute: bool,
    ) -> *mut RRDENG_SERIES_CURSOR;

    /// Frees a cursor, and closes its readers.
    pub fn nd_agent_series_cursor_free(cursor: *mut RRDENG_SERIES_CURSOR);

    /// Says which span the cursor reads next, for the others that read ahead for it. The number of spans, or more, means
    /// that it reads nothing any more. The caller says it before any call for any cursor of the group that may read from
    /// the disk.
    pub fn nd_agent_series_cursor_ahead(cursor: *mut RRDENG_SERIES_CURSOR, span: u32);

    /// Writes the work of all readers that the cursor had, also of those that are closed.
    pub fn nd_agent_series_cursor_work(cursor: *const RRDENG_SERIES_CURSOR, work: *mut SeriesWork);

    /// Opens the reader of a span, which has none. When it returns false, there still is none. Asks `poll`.
    pub fn nd_agent_series_reader_open(
        cursor: *mut RRDENG_SERIES_CURSOR,
        span: u32,
        poll: *const Poll<'_>,
        error: *mut ReadError,
    ) -> bool;

    /// Closes the reader of a span. It needs the reader.
    pub fn nd_agent_series_reader_close(
        cursor: *mut RRDENG_SERIES_CURSOR,
        span: u32,
        poll: *const Poll<'_>,
    );

    /// With `only_ends`: says which spans have the first and the last page of the cursor. `UINT32_MAX` is none. Spans
    /// without a reader may be named.
    pub fn nd_agent_series_cursor_ends(
        cursor: *mut RRDENG_SERIES_CURSOR,
        first_span: u32,
        last_span: u32,
    );

    /// Goes on to the next page of a span, or to the next hole, and writes `page` for `PAGE` and `GAP`. It needs the
    /// reader. It never gives the same page twice. Asks `poll`, and may read from the disk.
    ///
    /// Gives up what is before `keep_from`, as `nd_agent_series_trim` does.
    pub fn nd_agent_series_next_page(
        cursor: *mut RRDENG_SERIES_CURSOR,
        span: u32,
        keep_from: i64,
        poll: *const Poll<'_>,
        page: *mut SeriesPage,
        error: *mut ReadError,
    ) -> SeriesNext;

    /// Writes the page that `nd_agent_series_next_page` gave last, if the reader still has it. Else returns false. It
    /// needs the reader.
    pub fn nd_agent_series_front_page(
        cursor: *const RRDENG_SERIES_CURSOR,
        span: u32,
        page: *mut SeriesPage,
    ) -> bool;

    /// Reads slots of the front page, and writes only their values, see `SERIES_NAN`. `count` is how many are wanted, and
    /// then how many were read: at least 1, and at most `SERIES_MAX_VALUES`. It can be fewer than there are: a run ends
    /// before a bad slot, so only a bad first one is a failure, and it may end after a slot without a value. It needs the
    /// reader and a front page with more than `position` slots.
    /// - `counter` is null for a gauge.
    /// - Else the slots are added to `counter`, which has started, and the values are the sums. The run ends after a slot
    ///   without a value, so `counter` is always the sum after the last slot that was read.
    ///
    /// Returns `SLOT`, `FAILED` or `ADD_FAILED`.
    pub fn nd_agent_series_values(
        cursor: *mut RRDENG_SERIES_CURSOR,
        span: u32,
        position: u32,
        counter: *mut SeriesCounter,
        values: *mut f64,
        count: *mut u32,
        error: *mut ReadError,
    ) -> SeriesRead;

    /// The caller did not use the last `count` slots of the last run of the replay, or of the front page. The reader is then
    /// as if they were never read. It must come before any other call that moves the same way: the one that read the run
    /// was the last. The two ways do not disturb each other.
    pub fn nd_agent_series_unread(
        cursor: *mut RRDENG_SERIES_CURSOR,
        span: u32,
        replay: bool,
        count: u32,
    );

    /// Reads one slot of the front page. It needs the reader and a front page with more than `position` slots.
    /// - The series is a gauge: `counter` is null.
    /// - The series is a counter: the slot is added to `counter`. A null `counter` only reads the slot, and the group
    ///   holds it for `nd_agent_series_take`.
    ///
    /// Returns anything but `END`. Asks `poll` when a counter starts.
    pub fn nd_agent_series_slot(
        cursor: *mut RRDENG_SERIES_CURSOR,
        span: u32,
        position: u32,
        counter: *mut SeriesCounter,
        poll: *const Poll<'_>,
        slot: *mut SeriesSlot,
        error: *mut ReadError,
    ) -> SeriesRead;

    /// Adds the slot that the group holds for the cursor to `counter`, and writes the new sum. The last call for any cursor
    /// of the group was the one that read the slot, whose state was `NUMBER`.
    ///
    /// Returns `SLOT`, `START_FAILED` or `ADD_FAILED`. Asks `poll` when a counter starts.
    pub fn nd_agent_series_take(
        cursor: *mut RRDENG_SERIES_CURSOR,
        counter: *mut SeriesCounter,
        poll: *const Poll<'_>,
        value: *mut f64,
        error: *mut ReadError,
    ) -> SeriesRead;

    /// Whether the reader has come to this time, so that a replay can begin there. It needs the reader.
    pub fn nd_agent_series_replay_reached(
        cursor: *const RRDENG_SERIES_CURSOR,
        span: u32,
        time: i64,
    ) -> bool;

    /// Begins to read a span again from `first` to `last`, and ends another replay of it. It needs the reader, which has
    /// come to `last` and has not given up `first`. Asks `poll`, and may read from the disk.
    pub fn nd_agent_series_replay_begin(
        cursor: *mut RRDENG_SERIES_CURSOR,
        span: u32,
        first: i64,
        last: i64,
        poll: *const Poll<'_>,
        error: *mut ReadError,
    ) -> bool;

    /// Moves the end of a replay that began to `last`, which is not before the old end. It needs the reader.
    pub fn nd_agent_series_replay_extend(
        cursor: *mut RRDENG_SERIES_CURSOR,
        span: u32,
        last: i64,
        error: *mut ReadError,
    ) -> bool;

    /// Reads the next slot of the replay. `counter` is as for `nd_agent_series_slot`, but a hole is never held and never
    /// added. It needs the reader and a replay that began. Asks `poll`, and may read from the disk.
    ///
    /// Also reads up to `count` slots that follow on the same page, each one cadence later, and says in `count` how many
    /// there are. `values` is for them, as for `nd_agent_series_values`. There are none for a slot that C holds.
    pub fn nd_agent_series_replay_next(
        cursor: *mut RRDENG_SERIES_CURSOR,
        span: u32,
        counter: *mut SeriesCounter,
        poll: *const Poll<'_>,
        slot: *mut SeriesSlot,
        values: *mut f64,
        count: *mut u32,
        error: *mut ReadError,
    ) -> SeriesRead;

    /// Ends the replay of a span, if there is one. With `keep_position` it only gives its page back, and can go on with
    /// `nd_agent_series_replay_extend`. It needs the reader.
    pub fn nd_agent_series_replay_stop(
        cursor: *mut RRDENG_SERIES_CURSOR,
        span: u32,
        keep_position: bool,
    );

    /// Gives up what is before `first`, keeps the state of the decoder there, and ends the replay. A later replay does not
    /// begin before `first`. It needs the reader, which has come to the second before `first`; it goes on by one page
    /// when it has come no further. Asks `poll`, and may read from the disk.
    pub fn nd_agent_series_release(
        cursor: *mut RRDENG_SERIES_CURSOR,
        span: u32,
        first: i64,
        poll: *const Poll<'_>,
        error: *mut ReadError,
    ) -> bool;

    /// Gives up the pages that end before `first`, without reading. A later replay does not begin before `first`. It needs
    /// the reader.
    pub fn nd_agent_series_trim(cursor: *mut RRDENG_SERIES_CURSOR, span: u32, first: i64);
}
