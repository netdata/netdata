// SPDX-License-Identifier: GPL-3.0-or-later
//! The readers of a cursor. All `unsafe` of the cursor is here.
use super::{ReadGroup, Series};
use crate::{
    ReadError, Stop,
    sys::storage::{self as sys, SeriesCounter, SeriesPage, SeriesSlot, SeriesWork, SlotState},
};
use std::{
    cell::Cell,
    mem::MaybeUninit,
    ptr::{self, NonNull},
};

/// The part of a cursor that C has: one reader for each span that is open.
///
/// Invariant: it owns `raw`, a cursor of `series` in `group`. Bit `n` of `open` says that span `n` has a reader. The
/// group says in `holder` which cursor has a slot that waits for [`take`](Self::take).
pub(super) struct Readers {
    raw: NonNull<sys::RRDENG_SERIES_CURSOR>,
    open: u16,
    series: Series,
    group: ReadGroup,
}

const _: () = assert!(sys::SERIES_MAX_SPANS <= u16::BITS as usize);

impl Drop for Readers {
    fn drop(&mut self) {
        // SAFETY: this value owns the cursor and frees it once. The series and the group are fields, so they are dropped
        // after this.
        unsafe { sys::nd_agent_series_cursor_free(self.raw.as_ptr()) }
    }
}

/// Values that C has read ahead. They are in the group until it reads the next ones.
#[derive(Clone, Copy, Default)]
pub(super) struct Run {
    turn: u64,
    next: u32,
    end: u32,
}

impl Run {
    #[inline(always)]
    pub(super) fn len(&self) -> u32 {
        self.end - self.next
    }
}

/// What comes next in a span.
pub(super) enum Found {
    Page(SeriesPage),
    Gap(SeriesPage),
    End,
}

/// A slot, see [`SeriesSlot`].
#[derive(Clone, Copy, Debug)]
pub(crate) struct Slot {
    pub(crate) time: i64,
    pub(crate) value: f64,
    pub(crate) cadence: u32,
    pub(crate) state: SlotState,
}

impl Slot {
    /// # Safety
    /// C has written the slot.
    #[inline(always)]
    unsafe fn from_c(slot: SeriesSlot) -> Result<Self, SlotError> {
        Ok(Self {
            time: slot.time,
            value: slot.value,
            cadence: slot.cadence,
            // SAFETY: the caller promises it.
            state: unsafe { SlotState::known(slot.state) }
                .ok_or(SlotError::Read(ReadError::UNKNOWN))?,
        })
    }
}

/// A slot that could not be read or added. The three count differently.
pub(super) enum SlotError {
    Read(ReadError),
    Start(ReadError),
    Add(ReadError),
}

fn counter_pointer(counter: Option<&mut SeriesCounter>) -> *mut SeriesCounter {
    counter.map_or(ptr::null_mut(), ptr::from_mut)
}

/// # Safety
/// `call` writes the error when it returns false.
unsafe fn check(call: impl FnOnce(*mut sys::ReadError) -> bool) -> Result<(), ReadError> {
    let mut error = MaybeUninit::uninit();
    if call(error.as_mut_ptr()) {
        return Ok(());
    }
    // SAFETY: the caller promises it.
    Err(unsafe { ReadError::from_c(error) })
}

/// `None` is `End`.
///
/// # Safety
/// `call` writes the value for `Slot`, and the error for the failures.
#[inline(always)]
unsafe fn read<T>(
    call: impl FnOnce(*mut T, *mut sys::ReadError) -> MaybeUninit<sys::SeriesRead>,
) -> Result<Option<T>, SlotError> {
    let (mut value, mut error) = (MaybeUninit::uninit(), MaybeUninit::uninit());
    let result = call(value.as_mut_ptr(), error.as_mut_ptr());
    // SAFETY: C has written what it returns.
    let result = unsafe { sys::SeriesRead::known(result) };
    if result == Some(sys::SeriesRead::Slot) {
        // SAFETY: the caller promises it.
        return Ok(Some(unsafe { value.assume_init() }));
    }
    // SAFETY: the caller promises it, and this is called for the failures only.
    let error = || unsafe { ReadError::from_c(error) };
    match result {
        Some(sys::SeriesRead::Slot | sys::SeriesRead::End) => Ok(None),
        Some(sys::SeriesRead::Failed) => Err(SlotError::Read(error())),
        Some(sys::SeriesRead::StartFailed) => Err(SlotError::Start(error())),
        Some(sys::SeriesRead::AddFailed) => Err(SlotError::Add(error())),
        None => Err(SlotError::Read(ReadError::UNKNOWN)),
    }
}

impl Readers {
    pub(super) fn new(
        series: Series,
        group: ReadGroup,
        last: i64,
        only_ends: bool,
        absolute: bool,
    ) -> Self {
        // SAFETY: both are held, and stay so until the cursor is freed. C never returns null.
        let raw = unsafe {
            NonNull::new_unchecked(sys::nd_agent_series_cursor_create(
                group.as_ptr(),
                series.as_ptr(),
                last,
                only_ends,
                absolute,
            ))
        };
        let readers = Self {
            raw,
            open: 0,
            series,
            group,
        };
        // A cursor that is gone may have had this address.
        readers.hold(false);
        readers
    }

    pub(super) fn series(&self) -> &Series {
        &self.series
    }

    #[inline(always)]
    pub(super) fn is_open(&self, span: usize) -> bool {
        span < sys::SERIES_MAX_SPANS && self.open >> span & 1 == 1
    }

    /// The span for a function of C that needs its reader. Without one, C would follow a null pointer.
    #[inline(always)]
    fn needs_reader(&self, span: usize) -> u32 {
        assert!(self.is_open(span), "the span has no reader");
        span as u32
    }

    pub(super) fn open(&mut self, span: usize, stop: &Stop<'_>) -> Result<(), ReadError> {
        assert!(span < self.series.spans().len() && !self.is_open(span));
        // SAFETY: the span is one of the series and has no reader, and the poll lives until the call returns.
        unsafe {
            check(|error| {
                sys::nd_agent_series_reader_open(
                    self.raw.as_ptr(),
                    span as u32,
                    &stop.as_poll(),
                    error,
                )
            })
        }?;
        self.open |= 1 << span;
        Ok(())
    }

    pub(super) fn close(&mut self, span: usize, stop: &Stop<'_>) {
        let number = self.needs_reader(span);
        self.hold(false);
        self.open &= !(1 << span);
        // SAFETY: the span has a reader, and the poll lives until the call returns.
        unsafe { sys::nd_agent_series_reader_close(self.raw.as_ptr(), number, &stop.as_poll()) }
    }

    /// Says which span is read next, `None` when none is.
    pub(super) fn set_ahead(&mut self, span: Option<usize>) {
        let span = span.map_or(u32::MAX, |span| span as u32);
        // SAFETY: the cursor is ours, and any number is allowed.
        unsafe { sys::nd_agent_series_cursor_ahead(self.raw.as_ptr(), span) }
    }

    /// Says which spans have the ends of the window.
    pub(super) fn set_ends(&mut self, first: Option<usize>, last: Option<usize>) {
        let number = |span: Option<usize>| span.map_or(u32::MAX, |span| span as u32);
        // SAFETY: the cursor is ours, and any number is allowed.
        unsafe { sys::nd_agent_series_cursor_ends(self.raw.as_ptr(), number(first), number(last)) }
    }

    pub(super) fn work(&self) -> SeriesWork {
        let mut work = SeriesWork::default();
        // SAFETY: the cursor is ours, and `work` is a place to write to.
        unsafe { sys::nd_agent_series_cursor_work(self.raw.as_ptr(), &mut work) };
        work
    }

    pub(super) fn next_page(
        &mut self,
        span: usize,
        keep_from: i64,
        stop: &Stop<'_>,
    ) -> Result<Found, ReadError> {
        let span = self.needs_reader(span);
        self.hold(false);
        let (mut page, mut error) = (MaybeUninit::uninit(), MaybeUninit::uninit());
        // SAFETY: the span has a reader, the poll lives until the call returns, and the others are places to write to.
        let next = unsafe {
            sys::nd_agent_series_next_page(
                self.raw.as_ptr(),
                span,
                keep_from,
                &stop.as_poll(),
                page.as_mut_ptr(),
                error.as_mut_ptr(),
            )
        };
        // SAFETY: C has written what it returns.
        match unsafe { sys::SeriesNext::known(next) } {
            // SAFETY: C has written the page.
            Some(sys::SeriesNext::Page) => Ok(Found::Page(unsafe { page.assume_init() })),
            // SAFETY: as above.
            Some(sys::SeriesNext::Gap) => Ok(Found::Gap(unsafe { page.assume_init() })),
            Some(sys::SeriesNext::End) => Ok(Found::End),
            // SAFETY: C has written the error.
            Some(sys::SeriesNext::Failed) => Err(unsafe { ReadError::from_c(error) }),
            None => Err(ReadError::UNKNOWN),
        }
    }

    pub(super) fn front_page(&self, span: usize) -> Option<SeriesPage> {
        let span = self.needs_reader(span);
        let mut page = MaybeUninit::uninit();
        // SAFETY: the span has a reader, and `page` is a place to write to.
        let there =
            unsafe { sys::nd_agent_series_front_page(self.raw.as_ptr(), span, page.as_mut_ptr()) };
        // SAFETY: C has written the page.
        there.then(|| unsafe { page.assume_init() })
    }

    /// Reads up to `count` values of the front page, which is there and has the first one. A `counter` has started, and is
    /// then after the last of them.
    pub(super) fn read_values(
        &mut self,
        span: usize,
        position: u32,
        count: u32,
        mut counter: Option<&mut SeriesCounter>,
        run: &mut Run,
    ) -> Result<(), SlotError> {
        let span = self.needs_reader(span);
        let mut count = count.min(sys::SERIES_MAX_VALUES as u32);
        self.hold(false);
        let turn = self.take_turn();
        // SAFETY: the span has a reader, the caller has seen the page, the group has room for the values, and C writes
        // as `read` needs it.
        unsafe {
            read(|_: *mut (), error| {
                sys::nd_agent_series_values(
                    self.raw.as_ptr(),
                    span,
                    position,
                    counter_pointer(counter.as_deref_mut()),
                    self.group.0.values.as_ptr().cast(),
                    &mut count,
                    error,
                )
            })
        }?;
        self.keep_sum(counter.as_deref());
        // Field by field: a copy of the whole run waits until its parts are in the memory, at each call.
        run.turn = turn;
        run.next = 0;
        run.end = count;
        Ok(())
    }

    /// Says that C holds a slot of this cursor, or that it holds none.
    fn hold(&self, holds: bool) {
        let holder = if holds {
            self.raw.as_ptr()
        } else {
            ptr::null_mut()
        };
        self.group.0.holder.set(holder);
    }

    fn take_turn(&self) -> u64 {
        let turn = &self.group.0.turn;
        turn.set(turn.get() + 1);
        turn.get()
    }

    #[inline(always)]
    fn keep_sum(&self, counter: Option<&SeriesCounter>) {
        if let Some(counter) = counter {
            self.group.0.sum.set(counter.value);
        }
    }

    /// The running sum after the last run that was read. Only for the cursor that has read it.
    #[inline(always)]
    pub(super) fn sum_after_run(&self) -> f64 {
        self.group.0.sum.get()
    }

    /// The run has values, and nobody has used their place since.
    #[inline(always)]
    pub(super) fn has(&self, run: &Run) -> bool {
        run.next < run.end && run.turn == self.group.0.turn.get()
    }

    /// The next value of a run that is there.
    #[inline(always)]
    pub(super) fn take_value(&self, run: &mut Run) -> Option<f64> {
        let values: &Cell<[f64]> = &self.group.0.values;
        let value = values.as_slice_of_cells()[run.next as usize % sys::SERIES_MAX_VALUES].get();
        run.next += 1;
        if value.is_nan() {
            return (value.to_bits() == sys::SERIES_NAN).then_some(f64::NAN);
        }
        Some(value)
    }

    /// Gives back the values of a run that nobody used. The reader has done nothing else on this way since.
    pub(super) fn unread(&mut self, span: usize, replay: bool, run: &mut Run) {
        let span = self.needs_reader(span);
        // SAFETY: the span has a reader.
        unsafe { sys::nd_agent_series_unread(self.raw.as_ptr(), span, replay, run.len()) }
        *run = Run::default();
    }

    /// A slot of the front page, which is there and has it. For a counter without `counter` it is held for
    /// [`take`](Self::take).
    pub(super) fn slot(
        &mut self,
        span: usize,
        position: u32,
        counter: Option<&mut SeriesCounter>,
        stop: &Stop<'_>,
    ) -> Result<Slot, SlotError> {
        let span = self.needs_reader(span);
        let holds = counter.is_none() && self.series.is_counter();
        // SAFETY: the span has a reader, the caller has seen the page, the poll lives until the call returns, and C
        // writes as `read` needs it.
        let slot: Option<SeriesSlot> = unsafe {
            read(|slot, error| {
                sys::nd_agent_series_slot(
                    self.raw.as_ptr(),
                    span,
                    position,
                    counter_pointer(counter),
                    &stop.as_poll(),
                    slot,
                    error,
                )
            })
        }?;
        // SAFETY: C has written the slot.
        let slot = unsafe { Slot::from_c(slot.expect("only a replay ends")) }?;
        self.hold(holds && slot.state == SlotState::Number);
        Ok(slot)
    }

    /// Adds the slot that the last call has read to `counter`, and returns the new sum.
    pub(super) fn take(
        &mut self,
        counter: &mut SeriesCounter,
        stop: &Stop<'_>,
    ) -> Result<f64, SlotError> {
        assert!(
            self.group.0.holder.get() == self.raw.as_ptr(),
            "there is no slot to add"
        );
        self.hold(false);
        // SAFETY: C holds the slot, the poll lives until the call returns, and C writes as `read` needs it.
        let value = unsafe {
            read(|value, error| {
                sys::nd_agent_series_take(self.raw.as_ptr(), counter, &stop.as_poll(), value, error)
            })
        }?;
        Ok(value.expect("only a replay ends"))
    }

    /// Whether a replay can begin at this time. Without a reader it cannot.
    pub(super) fn replay_reached(&self, span: usize, time: i64) -> bool {
        // SAFETY: the span has a reader.
        self.is_open(span)
            && unsafe { sys::nd_agent_series_replay_reached(self.raw.as_ptr(), span as u32, time) }
    }

    pub(super) fn replay_begin(
        &mut self,
        span: usize,
        first: i64,
        last: i64,
        stop: &Stop<'_>,
    ) -> Result<(), ReadError> {
        let span = self.needs_reader(span);
        self.hold(false);
        // SAFETY: the span has a reader, and the poll lives until the call returns. C checks the interval itself.
        unsafe {
            check(|error| {
                sys::nd_agent_series_replay_begin(
                    self.raw.as_ptr(),
                    span,
                    first,
                    last,
                    &stop.as_poll(),
                    error,
                )
            })
        }
    }

    pub(super) fn replay_extend(&mut self, span: usize, last: i64) -> Result<(), ReadError> {
        let span = self.needs_reader(span);
        self.hold(false);
        // SAFETY: the span has a reader. C checks the rest itself.
        unsafe {
            check(|error| sys::nd_agent_series_replay_extend(self.raw.as_ptr(), span, last, error))
        }
    }

    /// The next slot of the replay, and the values that follow it. `counter` is as for [`slot`](Self::slot), and is then
    /// after the last of them.
    pub(super) fn replay_next(
        &mut self,
        span: usize,
        mut counter: Option<&mut SeriesCounter>,
        reads_ahead: bool,
        stop: &Stop<'_>,
    ) -> Result<Option<(Slot, Run)>, SlotError> {
        let span = self.needs_reader(span);
        let holds = counter.is_none() && self.series.is_counter();
        let mut count = if reads_ahead {
            sys::SERIES_MAX_VALUES as u32
        } else {
            0
        };
        let turn = self.take_turn();
        // SAFETY: the span has a reader whose replay the caller began, the poll lives until the call returns, the group
        // has room for the values, and C writes as `read` needs it.
        let slot: Option<SeriesSlot> = unsafe {
            read(|slot, error| {
                sys::nd_agent_series_replay_next(
                    self.raw.as_ptr(),
                    span,
                    counter_pointer(counter.as_deref_mut()),
                    &stop.as_poll(),
                    slot,
                    self.group.0.values.as_ptr().cast(),
                    &mut count,
                    error,
                )
            })
        }?;
        // SAFETY: C has written the slot.
        let slot = slot.map(|slot| unsafe { Slot::from_c(slot) }).transpose()?;
        self.hold(holds && slot.is_some_and(|slot| slot.state == SlotState::Number));
        self.keep_sum(counter.as_deref());
        let run = Run {
            turn,
            next: 0,
            end: count,
        };
        Ok(slot.map(|slot| (slot, run)))
    }

    pub(super) fn replay_stop(&mut self, span: usize, keep_position: bool) {
        let span = self.needs_reader(span);
        self.hold(false);
        // SAFETY: the span has a reader.
        unsafe { sys::nd_agent_series_replay_stop(self.raw.as_ptr(), span, keep_position) }
    }

    pub(super) fn release(
        &mut self,
        span: usize,
        first: i64,
        stop: &Stop<'_>,
    ) -> Result<(), ReadError> {
        let span = self.needs_reader(span);
        self.hold(false);
        // SAFETY: the span has a reader, and the poll lives until the call returns. C checks the time itself.
        unsafe {
            check(|error| {
                sys::nd_agent_series_release(self.raw.as_ptr(), span, first, &stop.as_poll(), error)
            })
        }
    }

    pub(super) fn trim(&mut self, span: usize, first: i64) {
        let span = self.needs_reader(span);
        self.hold(false);
        // SAFETY: the span has a reader.
        unsafe { sys::nd_agent_series_trim(self.raw.as_ptr(), span, first) }
    }
}
