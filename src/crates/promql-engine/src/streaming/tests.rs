// SPDX-License-Identifier: GPL-3.0-or-later
use super::*;
use crate::{
    accounting::EngineAccounting,
    evaluator::EvaluationError,
    histogram::IntegerHistogram,
    value::{STALE_NAN_BITS, Sample, SampleValue, SampleValueRef},
};
use std::{cell::Cell, rc::Rc};

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
enum Datum {
    Float(u64),
    Histogram(u64),
}

type DiskPage = Rc<[(i64, Datum)]>;

#[derive(Default)]
struct Work {
    reads: Cell<usize>,
    releases: Cell<usize>,
    expired: Cell<bool>,
}

struct Pages<'a> {
    disk: &'a [DiskPage],
    pins: Vec<Option<DiskPage>>,
    keep: bool,
    work: &'a Work,
    opening_end: i64,
    from_index: usize,
    forward_index: usize,
    forward_to: Option<i64>,
    replay_index: usize,
    replay_first: i64,
    loaded: Option<usize>,
    current: Option<Sample>,
}

impl<'a> Pages<'a> {
    fn new(disk: &'a [DiskPage], keep: bool, work: &'a Work, bounds: TimeBounds) -> Self {
        Self {
            disk,
            pins: vec![None; disk.len()],
            keep,
            work,
            opening_end: bounds.end_ms,
            from_index: 0,
            forward_index: 0,
            forward_to: None,
            replay_index: 0,
            replay_first: bounds.start_ms,
            loaded: None,
            current: None,
        }
    }

    fn locate(&self, index: usize) -> Option<(usize, usize)> {
        let mut remaining = index;
        for (page, disk) in self.disk.iter().enumerate() {
            if remaining < disk.len() {
                return Some((page, remaining));
            }
            remaining -= disk.len();
        }
        None
    }

    fn len(&self) -> usize {
        self.disk.iter().map(|page| page.len()).sum()
    }

    fn time(&self, index: usize) -> Option<i64> {
        let (page, offset) = self.locate(index)?;
        Some(self.disk[page][offset].0)
    }

    fn touch(&mut self, page: usize) {
        if self.loaded != Some(page) {
            if self.pins[page].is_none() {
                self.work.reads.set(self.work.reads.get() + 1);
                if self.keep {
                    self.pins[page] = Some(self.disk[page].clone());
                }
            }
            self.loaded = Some(page);
        }
    }

    fn decode(&self, index: usize) -> Option<Sample> {
        let (page, offset) = self.locate(index)?;
        let (time_ms, datum) = self.disk[page][offset];
        let value = match datum {
            Datum::Float(bits) => SampleValue::Float(f64::from_bits(bits)),
            Datum::Histogram(count) => SampleValue::IntegerHistogram(IntegerHistogram {
                count,
                ..Default::default()
            }),
        };
        Some(Sample {
            time_ms,
            start_time_ms: time_ms.saturating_sub(1),
            value,
        })
    }

    fn lower_bound(&self, time_ms: i64) -> usize {
        (0..self.len())
            .find(|index| self.time(*index).is_none_or(|time| time >= time_ms))
            .unwrap_or(self.len())
    }
}

impl SeriesSource for Pages<'_> {
    type Owner = crate::storage::TrackResources;
    fn resources(&self) -> ProviderResources {
        ProviderResources {
            held_bytes: self
                .current
                .as_ref()
                .map_or(0, |sample| size_of_val(sample) as u64),
            shared_cache_bytes: self
                .pins
                .iter()
                .flatten()
                .map(|page| size_of_val(page.as_ref()) as u64)
                .sum(),
        }
    }

    fn next_point(
        &mut self,
        bounds: TimeBounds,
        row: &mut Row,
    ) -> Result<CursorNext<'_>, ExecutionError> {
        if self.work.expired.get() {
            return Err(StorageError::Invalid("fixture snapshot expired").into());
        }
        if bounds.start_ms > bounds.end_ms {
            return Ok(CursorNext::BeforeNext);
        }
        if self
            .time(self.forward_index)
            .is_none_or(|time| time > self.opening_end)
        {
            return Ok(CursorNext::End);
        }
        let index = self.forward_index;
        let Some(time_ms) = self.time(index) else {
            return Ok(CursorNext::End);
        };
        let (page, _) = self.locate(index).expect("located forward point");
        self.touch(page);
        if time_ms > bounds.end_ms {
            return Ok(CursorNext::BeforeNext);
        }
        self.current = self.decode(index);
        self.forward_to = Some(time_ms);
        self.forward_index += 1;
        Ok(CursorNext::Point(Point {
            sample: self.current.as_ref().expect("decoded point").as_ref(),
            rollup_interval_s: 0,
        }))
    }

    fn release(&mut self, from_ms: i64, row: &mut Row) -> Result<(), ExecutionError> {
        self.work.releases.set(self.work.releases.get() + 1);
        let target = self.lower_bound(from_ms);
        if self.forward_to.is_none_or(|to| from_ms > to) {
            // Fold through the discarded prefix and retain the first unread successor.
            while self.forward_index < target {
                let (page, _) = self.locate(self.forward_index).expect("forward point");
                self.touch(page);
                row.work(1);
                self.forward_index += 1;
            }
            self.forward_to = Some(from_ms);
        } else {
            // Advance the immutable lower snapshot with the active replay decoder.
            self.replay_index = self.from_index;
            while self.replay_index < target {
                let (page, _) = self.locate(self.replay_index).expect("replay point");
                self.touch(page);
                row.work(1);
                self.replay_index += 1;
            }
        }
        self.from_index = target;
        self.replay_index = target;
        self.loaded = None;
        for (page, pin) in self.pins.iter_mut().enumerate() {
            if pin
                .as_ref()
                .is_some_and(|disk| disk.last().expect("nonempty page").0 < from_ms)
            {
                *pin = None;
                self.loaded = self.loaded.filter(|loaded| *loaded != page);
            }
        }
        Ok(())
    }

    fn window(&mut self, first_ms: i64, _: &mut Row) -> Result<(), ExecutionError> {
        if first_ms < self.time(self.from_index).unwrap_or(self.opening_end) {
            return Err(StorageError::Invalid("replay before retained lower bound").into());
        }
        self.replay_first = first_ms;
        self.replay_index = self.from_index;
        self.loaded = None;
        Ok(())
    }

    fn window_next(
        &mut self,
        until_ms: i64,
        row: &mut Row,
    ) -> Result<CursorNext<'_>, ExecutionError> {
        if self.work.expired.get() {
            return Err(StorageError::Invalid("fixture snapshot expired").into());
        }
        loop {
            let Some(time_ms) = self.time(self.replay_index) else {
                return Ok(CursorNext::End);
            };
            if time_ms > self.opening_end || time_ms > until_ms {
                return Ok(CursorNext::End);
            }
            let (page, _) = self.locate(self.replay_index).expect("replay point");
            self.touch(page);
            if time_ms < self.replay_first {
                row.work(1);
                self.replay_index += 1;
                continue;
            }
            let index = self.replay_index;
            self.current = self.decode(index);
            self.replay_index += 1;
            return Ok(CursorNext::Point(Point {
                sample: self.current.as_ref().expect("decoded point").as_ref(),
                rollup_interval_s: 0,
            }));
        }
    }
}

fn bounds(start_ms: i64, end_ms: i64) -> TimeBounds {
    TimeBounds { start_ms, end_ms }
}
fn ignore(_: SampleRef<'_>, _: i64) -> Result<(), ExecutionError> {
    Ok(())
}
fn record(sample: SampleRef<'_>) -> (i64, i64, Datum) {
    let datum = match sample.value {
        SampleValueRef::Float(value) => Datum::Float(value.to_bits()),
        SampleValueRef::IntegerHistogram(h) => Datum::Histogram(h.count),
        SampleValueRef::FloatHistogram(_) => panic!("unexpected float histogram"),
    };
    (sample.time_ms, sample.start_time_ms, datum)
}

#[test]
fn pin_and_reload_deliver_the_same_typed_stream_and_release_without_a_read() {
    let stale = Datum::Float(STALE_NAN_BITS);
    let nan = Datum::Float(0x7ff8_0000_0000_0001);
    let initial = Datum::Float((-0.0f64).to_bits());
    let last = Datum::Histogram(13);
    let disk: [DiskPage; 2] = [
        Rc::from([(0, initial), (2, stale)]),
        Rc::from([(3, nan), (8, last)]),
    ];
    for keep in [true, false] {
        let account = EngineAccounting::default().query();
        let control = Control::default();
        let work = Work::default();
        let mut reader = SeriesReader::new(
            Pages::new(&disk, keep, &work, bounds(0, 9)),
            bounds(0, 9),
            &account,
        )
        .unwrap();
        assert_eq!((reader.keep_from(), reader.scanned_to()), (Some(0), None));
        assert!(
            reader
                .replay(bounds(0, 0), &control, &account, ignore)
                .is_err()
        );
        let mut samples = Vec::new();
        reader
            .advance_to(5, &control, &account, |s, _| {
                samples.push(record(s));
                Ok(())
            })
            .unwrap();
        assert_eq!(samples, [(0, -1, initial), (2, 1, stale), (3, 2, nan)]);
        assert_eq!(work.reads.get(), 2);
        for _ in 0..2 {
            samples.clear();
            reader
                .replay(bounds(2, 5), &control, &account, |s, _| {
                    samples.push(record(s));
                    Ok(())
                })
                .unwrap();
            assert_eq!(samples, [(2, 1, stale), (3, 2, nan)]);
            assert_eq!(
                (reader.keep_from(), reader.scanned_to()),
                (Some(0), Some(5))
            );
        }
        assert_eq!(work.reads.get(), if keep { 2 } else { 6 });
        reader
            .replay(bounds(4, 5), &control, &account, |_, _| {
                panic!("examined gap")
            })
            .unwrap();
        let reads = work.reads.get();
        reader.release_through(2, &control, &account).unwrap();
        // Folding the discarded prefix reacquires its unpinned page exactly once.
        let after_first_release = work.reads.get();
        assert_eq!(after_first_release, reads + usize::from(!keep));
        reader.release_through(2, &control, &account).unwrap();
        assert_eq!(work.releases.get(), 1);
        assert_eq!(work.reads.get(), after_first_release);
        assert_eq!(Rc::strong_count(&disk[0]), 1);
        assert_eq!(Rc::strong_count(&disk[1]), if keep { 2 } else { 1 });
        assert!(
            reader
                .replay(bounds(2, 3), &control, &account, ignore)
                .is_err()
        );
        assert!(reader.release_through(6, &control, &account).is_err());
        assert!(reader.advance_to(4, &control, &account, ignore).is_err());
        assert_eq!(work.reads.get(), after_first_release);
        reader
            .advance_to(7, &control, &account, |_, _| panic!("gap"))
            .unwrap();
        assert_eq!(reader.scanned_to(), Some(7));
        reader
            .advance_to(8, &control, &account, |s, _| {
                assert_eq!(record(s), (8, 7, last));
                Ok(())
            })
            .unwrap();
        reader.release_through(8, &control, &account).unwrap();
        assert_eq!(
            (reader.keep_from(), reader.scanned_to()),
            (Some(9), Some(8))
        );
        reader
            .advance_to(9, &control, &account, |_, _| panic!("trailing gap"))
            .unwrap();
        drop(reader);
        account.snapshot().assert_memory_released();
    }
}

#[test]
fn vector_next_and_window_preserve_one_point_streaming_and_permanent_release() {
    let disk: [DiskPage; 2] = [
        Rc::from([(0, Datum::Float(1)), (2, Datum::Float(2))]),
        Rc::from([(3, Datum::Float(3)), (8, Datum::Float(4))]),
    ];
    let account = EngineAccounting::default().query();
    let control = Control::default();
    let work = Work::default();
    let mut reader = SeriesReader::new(
        Pages::new(&disk, true, &work, bounds(0, 8)),
        bounds(0, 8),
        &account,
    )
    .unwrap();
    let mut row = Row::new(&control, &account);
    let mut points = Vec::new();
    for time in [0, 2, 3, 8] {
        let point = reader.next(&mut row).unwrap().expect("next stored point");
        assert_eq!(point.sample.time_ms, time);
        points.push(record(point.sample));
    }
    assert_eq!(work.reads.get(), 2);
    assert_eq!(reader.scanned_to(), Some(8));
    let mut replayed = Vec::new();
    reader
        .window(0, &mut row, &mut |point| {
            replayed.push(record(point.sample));
            Ok(ControlFlow::Continue(()))
        })
        .unwrap();
    assert_eq!(replayed, points);
    assert_eq!(work.reads.get(), 2);
    reader.release(3, &mut row).unwrap();
    assert_eq!(reader.keep_from(), Some(3));
    assert!(
        reader
            .window(0, &mut row, &mut |_| Ok(ControlFlow::Continue(())))
            .is_err()
    );
    assert!(reader.next(&mut row).unwrap().is_none());
    drop(reader);
    account.snapshot().assert_memory_released();
}

#[test]
fn abi_vector_next_uses_the_held_page_without_a_suffix_copy() {
    use crate::test_storage::GeneratedSeries;
    use std::sync::atomic::Ordering;
    for page_size in [1, 3, 17, 1024] {
        let input = GeneratedSeries::new(8, page_size, |i| Sample {
            time_ms: i as i64,
            start_time_ms: 0,
            value: SampleValue::Float(i as f64 + 0.5),
        });
        let account = EngineAccounting::default().query();
        let control = Control::default();
        let mut reader = open_cursor(&input, bounds(0, 7), &control, &account).unwrap();
        let mut row = Row::new(&control, &account);
        let mut actual = Vec::new();
        for expected in 0..8 {
            let point = reader.next(&mut row).unwrap().expect("ABI point");
            assert_eq!(point.sample.time_ms, expected as i64);
            actual.push(record(point.sample));
        }
        assert_eq!(input.counters.samples_returned.load(Ordering::Relaxed), 8);
        assert_eq!(
            input.counters.next_calls.load(Ordering::Relaxed),
            (8 + page_size - 1) / page_size
        );
        let mut window = Vec::new();
        reader
            .window(2, &mut row, &mut |point| {
                window.push(record(point.sample));
                Ok(ControlFlow::Continue(()))
            })
            .unwrap();
        assert_eq!(window.len(), 6);
        assert!(reader.next(&mut row).unwrap().is_none());
        drop(reader);
        account.snapshot().assert_memory_released();
    }
}

#[test]
fn computed_ring_rotates_without_growth_and_rejects_overflow() {
    let account = EngineAccounting::default().query();
    let control = Control::default();
    let mut produced = 0;
    let mut reader = computed_floats(bounds(0, 3), 2, &account, move |_, _, emit| {
        let time = produced;
        produced += 1;
        emit(time, 0, time as f64)
    })
    .unwrap();
    let mut row = Row::new(&control, &account);
    assert_eq!(reader.next(&mut row).unwrap().unwrap().sample.time_ms, 0);
    assert_eq!(reader.next(&mut row).unwrap().unwrap().sample.time_ms, 1);
    let allocated = account.snapshot().memory[MemoryKind::Workspace as usize].current;
    reader.release(1, &mut row).unwrap();
    assert_eq!(reader.next(&mut row).unwrap().unwrap().sample.time_ms, 2);
    let mut replayed = Vec::new();
    reader
        .window(1, &mut row, &mut |point| {
            replayed.push(point.sample.time_ms);
            Ok(ControlFlow::Continue(()))
        })
        .unwrap();
    assert_eq!(replayed, [1, 2]);
    reader.release(2, &mut row).unwrap();
    assert_eq!(reader.next(&mut row).unwrap().unwrap().sample.time_ms, 3);
    assert_eq!(
        account.snapshot().memory[MemoryKind::Workspace as usize].current,
        allocated
    );
    drop(reader);

    let mut overflow = computed_floats(bounds(0, 2), 2, &account, |_, _, emit| {
        for time in 0..3 {
            emit(time, 0, time as f64)?;
        }
        Ok(())
    })
    .unwrap();
    assert!(overflow.next(&mut row).unwrap().is_some());
    assert!(overflow.next(&mut row).unwrap().is_some());
    assert!(matches!(
        overflow.next(&mut row),
        Err(ExecutionError::Internal)
    ));
    drop(overflow);
    account.snapshot().assert_memory_released();
}

#[test]
fn direct_computed_ring_advances_gaps_replays_and_rejects_overflow() {
    let account = EngineAccounting::default().query();
    let control = Control::default();
    let mut row = Row::new(&control, &account);
    let mut reader = direct_floats(bounds(0, 3), 2, &account).unwrap();
    reader.produce(0, Some(10.0), &mut row).unwrap();
    reader.produce(1, None, &mut row).unwrap();
    reader.produce(2, Some(30.0), &mut row).unwrap();
    let mut values = Vec::new();
    reader
        .window(0, &mut row, &mut |point| {
            let SampleValueRef::Float(value) = point.sample.value else {
                panic!("direct computed float")
            };
            values.push((point.sample.time_ms, value.to_bits()));
            Ok(ControlFlow::Continue(()))
        })
        .unwrap();
    assert_eq!(values.len(), 2);
    assert_eq!(values[0].0, 0);
    assert_eq!(values[0].1, 10f64.to_bits());
    assert_eq!(values[1].0, 2);
    assert_eq!(values[1].1, 30f64.to_bits());
    reader.release(1, &mut row).unwrap();
    reader.produce(3, Some(40.0), &mut row).unwrap();
    drop(reader);

    let mut overflow = direct_floats(bounds(0, 2), 1, &account).unwrap();
    overflow.produce(0, Some(1.0), &mut row).unwrap();
    assert!(matches!(
        overflow.produce(1, Some(2.0), &mut row),
        Err(ExecutionError::Internal)
    ));
    assert!(matches!(
        overflow.produce(2, None, &mut row),
        Err(ExecutionError::Internal)
    ));
    drop(overflow);
    account.snapshot().assert_memory_released();
}

#[test]
fn both_ends_of_the_timestamp_domain_can_be_scanned_replayed_and_released() {
    let disk: [DiskPage; 1] = [Rc::from([
        (i64::MIN, Datum::Float(1)),
        (i64::MAX, Datum::Float(2)),
    ])];
    let account = EngineAccounting::default().query();
    let work = Work::default();
    let control = Control::default();
    let mut reader = SeriesReader::new(
        Pages::new(&disk, true, &work, bounds(i64::MIN, i64::MAX)),
        bounds(i64::MIN, i64::MAX),
        &account,
    )
    .unwrap();
    for time in [i64::MIN, i64::MAX] {
        let mut times = Vec::new();
        reader
            .advance_to(time, &control, &account, |s, _| {
                times.push(s.time_ms);
                Ok(())
            })
            .unwrap();
        reader
            .replay(bounds(time, time), &control, &account, |s, _| {
                times.push(s.time_ms);
                Ok(())
            })
            .unwrap();
        assert_eq!(times, [time, time]);
        reader.release_through(time, &control, &account).unwrap();
        assert!(
            reader
                .replay(bounds(time, time), &control, &account, ignore)
                .is_err()
        );
    }
    assert_eq!(
        (reader.keep_from(), reader.scanned_to()),
        (None, Some(i64::MAX))
    );
    reader
        .advance_to(i64::MAX, &control, &account, |_, _| {
            panic!("duplicate endpoint")
        })
        .unwrap();
    assert_eq!(Rc::strong_count(&disk[0]), 1);
}

#[test]
fn a_failed_replay_closes_only_its_reader_and_reports_the_error() {
    let disk: [DiskPage; 1] = [Rc::from([(2, Datum::Float(0))])];
    let first = Work::default();
    let second = Work::default();
    let control = Control::default();
    let account = EngineAccounting::default().query();
    let mut a = SeriesReader::new(
        Pages::new(&disk, true, &first, bounds(0, 8)),
        bounds(0, 8),
        &account,
    )
    .unwrap();
    let mut b = SeriesReader::new(
        Pages::new(&disk, true, &second, bounds(0, 8)),
        bounds(0, 8),
        &account,
    )
    .unwrap();
    a.advance_to(3, &control, &account, ignore).unwrap();
    b.advance_to(2, &control, &account, ignore).unwrap();
    assert_eq!(Rc::strong_count(&disk[0]), 3);
    first.expired.set(true);
    assert!(matches!(
        a.replay(bounds(2, 2), &control, &account, ignore),
        Err(ExecutionError::Evaluation(EvaluationError::Storage(
            StorageError::Invalid("fixture snapshot expired")
        )))
    ));
    assert_eq!(Rc::strong_count(&disk[0]), 2);
    assert!(a.advance_to(4, &control, &account, ignore).is_err());
    assert_eq!((b.keep_from(), b.scanned_to()), (Some(0), Some(2)));
    b.replay(bounds(2, 2), &control, &account, ignore).unwrap();
    control.cancellation.cancel();
    assert!(matches!(
        b.release_through(2, &control, &account),
        Err(ExecutionError::Evaluation(EvaluationError::Interrupted(
            crate::storage::Interrupted::Cancelled
        )))
    ));
    assert_eq!(Rc::strong_count(&disk[0]), 1);
    assert_eq!(second.releases.get(), 0);
    account.snapshot().assert_memory_released();
}

#[test]
fn borrowed_cursor_reuses_one_open_handle_across_clipped_pages_and_replay() {
    use crate::test_storage::GeneratedSeries;
    use std::sync::atomic::Ordering;
    let mut held = Vec::new();
    for page_size in [1, 3, 17, 1024] {
        let input = GeneratedSeries::new(8, page_size, |i| Sample {
            time_ms: i as i64,
            start_time_ms: 0,
            value: SampleValue::Float(i as f64 + 0.5),
        });
        let account = EngineAccounting::default().query();
        let control = Control::default();
        let mut reader = open_cursor(&input, bounds(0, 7), &control, &account).unwrap();
        // A bounded-point cursor holds its own state; page residency is shared-cache reference.
        held.push(account.snapshot().memory[MemoryKind::ProviderHeld as usize].current);
        let mut output = Vec::new();
        let mut collect = |s: SampleRef<'_>, interval_ms: i64| -> Result<(), ExecutionError> {
            assert_eq!(interval_ms, 0);
            output.push((s.time_ms, record(s).2));
            Ok(())
        };
        reader
            .advance_to(2, &control, &account, &mut collect)
            .unwrap();
        reader.release_through(0, &control, &account).unwrap();
        reader
            .replay(bounds(1, 1), &control, &account, &mut collect)
            .unwrap();
        reader
            .advance_to(5, &control, &account, &mut collect)
            .unwrap();
        reader.advance_to(7, &control, &account, collect).unwrap();
        assert_eq!(
            output,
            [0, 1, 2, 1, 3, 4, 5, 6, 7].map(|i| (i, Datum::Float((i as f64 + 0.5).to_bits())))
        );
        drop(reader);
        assert_eq!(input.counters.opened.load(Ordering::Relaxed), 1);
        assert_eq!(input.counters.closed.load(Ordering::Relaxed), 1);
        account.snapshot().assert_memory_released();
    }
}

#[test]
fn error_after_last_sample_is_observed_before_the_stream_advances() {
    use crate::test_storage::{GeneratedSeries, counter};
    use std::sync::atomic::Ordering;
    let mut input = GeneratedSeries::new(2, 2, counter);
    input.fail_terminal = true;
    let control = Control::default();
    let account = EngineAccounting::default().query();
    let mut reader = open_cursor(
        &input,
        bounds(counter(0).time_ms, counter(1).time_ms),
        &control,
        &account,
    )
    .unwrap();
    let mut provisional = 0;
    let result = reader.advance_to(counter(1).time_ms, &control, &account, |_, _| {
        provisional += 1;
        Ok(())
    });
    assert!(matches!(
        result,
        Err(ExecutionError::Evaluation(EvaluationError::Storage(
            StorageError::Provider(_)
        )))
    ));
    drop(result);
    assert_eq!(provisional, 2);
    assert_eq!(reader.scanned_to(), None);
    assert_eq!(input.counters.closed.load(Ordering::Relaxed), 1);
    account.snapshot().assert_memory_released();
}

#[test]
fn computed_replay_uses_its_own_live_outputs_and_reuses_released_slots() {
    use crate::{float_functions::FloatFunction, test_storage::GeneratedSeries};
    use std::sync::atomic::Ordering;
    let input = GeneratedSeries::new(9, 3, |i| Sample {
        time_ms: i as i64,
        start_time_ms: 0,
        value: SampleValue::Float(-(i as f64)),
    });
    let control = Control::default();
    let account = EngineAccounting::default().query();
    let mut stored = open_cursor(&input, bounds(0, 8), &control, &account).unwrap();
    let produced = Cell::new(0);
    let mut mapped = computed_floats(bounds(0, 8), 16, &account, |span, control, emit| {
        stored.advance_to(span.end_ms, control, &account, |s, _| {
            let SampleValueRef::Float(value) = s.value else {
                unreachable!()
            };
            produced.set(produced.get() + 1);
            emit(
                s.time_ms,
                0,
                FloatFunction::Abs.apply(value, [0.0; 2]).unwrap(),
            )
        })?;
        stored.release_through(span.end_ms, control, &account)
    })
    .unwrap();
    mapped.advance_to(2, &control, &account, ignore).unwrap();
    let after_three = account.snapshot().memory[MemoryKind::Workspace as usize].current;
    assert!(after_three >= 3 * size_of::<crate::range_float::Point>() as u64);
    let mut values = Vec::new();
    let before_replay = input.counters.next_calls.load(Ordering::Relaxed);
    mapped
        .replay(bounds(0, 2), &control, &account, |s, _| {
            values.push(record(s));
            Ok(())
        })
        .unwrap();
    assert_eq!(
        values,
        [0, 1, 2].map(|i| (i, 0, Datum::Float((i as f64).to_bits())))
    );
    assert_eq!(produced.get(), 3);
    assert_eq!(
        input.counters.next_calls.load(Ordering::Relaxed),
        before_replay
    );
    mapped.release_through(2, &control, &account).unwrap();
    mapped.advance_to(5, &control, &account, ignore).unwrap();
    mapped.release_through(5, &control, &account).unwrap();
    mapped.advance_to(8, &control, &account, ignore).unwrap();
    assert_eq!(
        account.snapshot().memory[MemoryKind::Workspace as usize].current,
        after_three
    );
    assert_eq!(produced.get(), 9);
    assert_eq!(input.counters.samples_returned.load(Ordering::Relaxed), 9);
    assert!(
        mapped
            .replay(bounds(5, 6), &control, &account, ignore)
            .is_err()
    );
    drop(mapped);
    drop(stored);
    account.snapshot().assert_memory_released();
}

#[test]
fn downstream_error_stops_upstream_production_and_releases_computed_state() {
    let control = Control::default();
    let account = EngineAccounting::default().query();
    let produced = Cell::new(0);
    let mut reader = computed_floats(bounds(0, 9), 16, &account, |span, _, emit| {
        for time in span.start_ms..=span.end_ms {
            produced.set(produced.get() + 1);
            emit(time, 0, time as f64)?;
        }
        Ok(())
    })
    .unwrap();
    let mut result = Ok(());
    for tick in 0..=9 {
        result = reader.advance_to(tick, &control, &account, |s, _| {
            if s.time_ms == 2 {
                return Err(EvaluationError::Invalid("failed consumer").into());
            }
            Ok(())
        });
        if result.is_err() {
            break;
        }
    }
    assert!(matches!(
        result,
        Err(ExecutionError::Evaluation(EvaluationError::Invalid(
            "failed consumer"
        )))
    ));
    assert_eq!(produced.get(), 3);
    assert_eq!(reader.scanned_to(), None);
    assert!(reader.advance_to(9, &control, &account, ignore).is_err());
    account.snapshot().assert_memory_released();
}

#[test]
fn ignoring_a_rejected_publication_cannot_commit_a_partial_interval() {
    let control = Control::default();
    let account = EngineAccounting::default().query();
    let mut reader = computed_floats(bounds(0, 3), 4, &account, |span, _, emit| {
        for time in span.start_ms..=span.end_ms {
            let _ = emit(time, 0, 1.0);
        }
        Ok(())
    })
    .unwrap();
    let mut calls = 0;
    let error = reader.advance_to(3, &control, &account, |_, _| {
        calls += 1;
        Err(EvaluationError::Invalid("rejected value").into())
    });
    assert!(matches!(
        error,
        Err(ExecutionError::Evaluation(EvaluationError::Invalid(
            "rejected value"
        )))
    ));
    assert_eq!(calls, 1);
    assert_eq!(reader.scanned_to(), None);
    account.snapshot().assert_memory_released();
}

#[test]
fn counter_reset_replay_and_computed_rate_use_independent_anchors() {
    use crate::{
        float_functions::FloatFunction,
        range_float::{FloatStep, RateKind, RateValue, RateWindow},
        test_storage::GeneratedSeries,
    };
    use std::sync::atomic::Ordering;

    for page_size in [1, 3, 17, 1024] {
        let input = GeneratedSeries::new(5, page_size, |i| Sample {
            time_ms: (i as i64 + 1) * 60_000,
            start_time_ms: 0,
            value: SampleValue::Float([60., 120., 30., 90., 150.][i]),
        });
        let account = EngineAccounting::default().query();
        let control = Control::default();
        let window = RateWindow {
            start_ms: 0,
            end_ms: 300_000,
            range_ns: 300_000_000_000,
            start_timestamps: false,
        };
        let input_bounds = bounds(1, window.end_ms);
        let output_bounds = bounds(window.end_ms, window.end_ms);
        let mut stored = open_cursor(&input, input_bounds, &control, &account).unwrap();
        let query = &account;
        let mut rate = computed_floats(output_bounds, 16, query, move |span, control, emit| {
            let mut kernel = FloatStep::new(window.into(), RateKind::Rate);
            stored.advance_to(span.end_ms, control, query, |s, _| {
                Ok(kernel.receive(s, control, query)?)
            })?;
            assert!(kernel.finish_pass().is_none());
            stored.replay(input_bounds, control, query, |s, _| {
                Ok(kernel.receive(s, control, query)?)
            })?;
            let RateValue::Float(value) = kernel.finish_pass().unwrap().value else {
                panic!("expected a counter rate");
            };
            stored.release_through(span.end_ms, control, query)?;
            emit(span.end_ms, 0, value)
        })
        .unwrap();
        rate.advance_to(window.end_ms, &control, &account, ignore)
            .unwrap();
        let reads = input.counters.next_calls.load(Ordering::Relaxed);
        let mut answers = Vec::new();
        rate.replay(output_bounds, &control, &account, |s, _| {
            let SampleValueRef::Float(value) = s.value else {
                panic!("expected a computed float");
            };
            answers.push(FloatFunction::Abs.apply(value, [0.; 2]).unwrap().to_bits());
            Ok(())
        })
        .unwrap();
        // The reset contributes 120. The observed 210 units span 240 seconds.
        assert_eq!(answers, [0.875_f64.to_bits()]);
        assert_eq!(input.counters.next_calls.load(Ordering::Relaxed), reads);
        assert_eq!(input.counters.opened.load(Ordering::Relaxed), 1);
        rate.release_through(window.end_ms, &control, &account)
            .unwrap();
        drop(rate);
        assert_eq!(input.counters.closed.load(Ordering::Relaxed), 1);
        account.snapshot().assert_memory_released();
    }
}

use crate::{frontend::ast::NodeId, query_scopes::Grid, storage::Interrupted};
/// Presence for the current tick; no time-indexed missing-set is retained.
pub(super) struct Absence {
    argument: NodeId,
    grid: Grid,
    fixed: bool,
    present: bool,
}

impl Absence {
    fn new(argument: NodeId, grid: Grid, fixed: bool, _account: &QueryAccounting) -> Self {
        Self {
            argument,
            grid,
            fixed,
            present: false,
        }
    }

    fn present(
        &mut self,
        _time: i64,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), Interrupted> {
        control.check()?;
        account.work(1);
        self.present = true;
        Ok(())
    }
}

#[cfg(test)]
mod staged_absence_tests {
    use super::*;
    use super::*;

    #[test]
    fn absence_state_is_independent_of_the_output_grid() {
        let account = EngineAccounting::default().query();
        let control = Control::default();
        let grid = Grid {
            start_ms: 0,
            end_ms: 1_000_000_000,
            interval_ms: 10,
        };
        let mut absence = Absence::new(NodeId(0), grid, false, &account);
        absence.present(0, &control, &account).unwrap();
        assert!(absence.present);
        absence.present = false;
        assert_eq!(
            account.snapshot().memory[MemoryKind::Workspace as usize].current,
            0
        );
        drop(absence);
        account.snapshot().assert_memory_released();
    }
}
