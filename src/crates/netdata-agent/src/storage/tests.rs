// SPDX-License-Identifier: GPL-3.0-or-later
//! The way along a series, on the fake storage engine.
use super::{
    raw::{Found, Readers, Run, SlotError},
    series::*,
    *,
};
use crate::{
    ReadCause, ReadError, Stop, Uuid,
    fake::{Fake, FakeMetric, StoredPage, StoredSlot},
    sys::storage::{self as sys, SeriesCounter, SeriesSpan},
};
use std::mem::{self, MaybeUninit};
use std::sync::atomic::{AtomicBool, Ordering};

const UUID: [u8; 16] = [7; 16];

fn metric(fake: &Fake, counter: bool) -> FakeMetric {
    let chart = fake.host("host").context("context").instance("chart");
    let metric = chart.metric("metric").set_uuid(Some(UUID));
    metric.set_counter(counter)
}

fn request(start: i64, end: i64, counter: bool) -> SeriesRequest {
    SeriesRequest {
        start_ms: start * 1000,
        end_ms: end * 1000,
        counter,
        tier: None,
        resolution: None,
    }
}

fn try_open(fake: &Fake, request: &SeriesRequest) -> Result<Option<Series>, ReadError> {
    let host = fake.agent().host(b"host").unwrap().open().unwrap();
    Series::open(&host, Uuid(UUID), request, &Stop::never())
}

fn open(fake: &Fake, request: &SeriesRequest) -> Series {
    try_open(fake, request).unwrap().expect("there is data")
}

fn options(start: i64, end: i64) -> CursorOptions {
    CursorOptions {
        start_ms: start * 1000,
        end_ms: end * 1000,
        pin_window: true,
        absolute: false,
    }
}

/// A cursor over the seconds 1 to `end` of the metric.
fn cursor(fake: &Fake, end: i64, counter: bool) -> Cursor {
    cursor_from(fake, 1, end, counter)
}

/// The same for a cursor that starts later than its series.
fn cursor_from(fake: &Fake, start: i64, end: i64, counter: bool) -> Cursor {
    let series = open(fake, &request(1, end, counter));
    series.cursor(&ReadGroup::new(fake.agent()), options(start, end))
}

/// A page whose slots have one sample each. A slot of a counter counts it for each second of its interval.
fn page(first: i64, cadence: u32, start: Option<f64>, values: &[f64]) -> StoredPage {
    let slots = values.iter().copied().map(StoredSlot::number).collect();
    StoredPage {
        first,
        cadence,
        start,
        slots,
    }
}

/// The seconds and values of all samples up to `until`.
fn read(cursor: &mut Cursor, until: i64) -> Vec<(i64, Option<f64>)> {
    let mut samples = Vec::new();
    while let Next::Sample(sample) = cursor.next(until * 1000, &Stop::never()).unwrap() {
        samples.push((sample.time_ms / 1000, sample.value));
    }
    samples
}

fn replayed(cursor: &mut Cursor, first: i64, until: i64) -> Vec<(i64, Option<f64>)> {
    let stop = Stop::never();
    cursor.replay(first * 1000, &stop).unwrap();
    let mut samples = Vec::new();
    while let Next::Sample(sample) = cursor.replay_next(until * 1000, &stop).unwrap() {
        samples.push((sample.time_ms / 1000, sample.value));
    }
    samples
}

fn numbers(samples: &[(i64, f64)]) -> Vec<(i64, Option<f64>)> {
    let samples = samples.iter();
    samples.map(|(time, value)| (*time, Some(*value))).collect()
}

// ---- the way forward

#[test]
fn a_hole_is_one_sample_at_its_first_missing_time() {
    let fake = Fake::start();
    let pages = vec![
        page(10, 10, None, &[1.0, 2.0]),
        page(60, 10, None, &[3.0]),
        // Less than one slot is missing here.
        page(69, 10, None, &[4.0]),
    ];
    metric(&fake, false).set_pages(0, pages);
    let mut cursor = cursor(&fake, 100, false);
    let expected = [
        (10, Some(1.0)),
        (20, Some(2.0)),
        (30, None),
        (60, Some(3.0)),
        (69, Some(4.0)),
    ];
    assert_eq!(read(&mut cursor, 100), expected);
    assert_eq!(replayed(&mut cursor, 1, 100), expected);
}

#[test]
fn a_later_sample_stays_for_the_next_call() {
    let fake = Fake::start();
    let pages = vec![page(10, 10, None, &[1.0, 2.0]), page(60, 10, None, &[3.0])];
    metric(&fake, false).set_pages(0, pages);
    let mut cursor = cursor(&fake, 100, false);
    let never = Stop::never();
    for (until, expected) in [(9, 0), (19, 1), (29, 1), (59, 1)] {
        assert_eq!(read(&mut cursor, until).len(), expected, "until {until}");
        assert_eq!(cursor.next(until * 1000, &never), Ok(Next::Later));
    }
    assert_eq!(read(&mut cursor, 100), [(60, Some(3.0))]);
    assert_eq!(cursor.next(100_000, &never), Ok(Next::End));
}

#[test]
fn the_ends_of_time_are_allowed() {
    let fake = Fake::start();
    metric(&fake, false).set_samples(&[(1, Some(1.0)), (2, Some(2.0))]);
    let request = SeriesRequest {
        start_ms: i64::MIN,
        end_ms: i64::MAX,
        ..request(1, 1, false)
    };
    let options = CursorOptions {
        start_ms: i64::MIN,
        end_ms: i64::MAX,
        ..options(1, 1)
    };
    let stop = Stop::never();
    let mut cursor = open(&fake, &request).cursor(&ReadGroup::new(fake.agent()), options);
    assert_eq!(cursor.next(i64::MIN, &stop), Ok(Next::Later));
    assert_eq!(read(&mut cursor, 3).len(), 2);
    assert_eq!(cursor.next(i64::MAX, &stop), Ok(Next::End));
    assert_eq!(cursor.replay(i64::MIN, &stop), Ok(()));
    assert!(matches!(
        cursor.replay_next(i64::MAX, &stop),
        Ok(Next::Sample(_))
    ));
    assert_eq!(cursor.release(i64::MAX, &stop), Ok(()));
    assert_eq!(cursor.next(i64::MAX, &stop), Ok(Next::End));
}

#[test]
fn a_cursor_outside_of_its_series_is_empty() {
    let fake = Fake::start();
    metric(&fake, false).set_samples(&[(5, Some(1.0))]);
    let series = open(&fake, &request(1, 5, false));
    let group = ReadGroup::new(fake.agent());
    for options in [options(6, 9), options(5, 4), options(-9, -1)] {
        let mut cursor = series.cursor(&group, options);
        assert_eq!(read(&mut cursor, 9), [], "{options:?}");
        assert_eq!(cursor.usage(), CursorUsage::default(), "{options:?}");
    }
}

// ---- release

#[test]
fn a_release_before_a_hole_keeps_the_page_after_it() {
    let fake = Fake::start();
    let pages = vec![page(10, 10, None, &[1.0, 2.0]), page(60, 10, None, &[3.0])];
    metric(&fake, false).set_pages(0, pages);
    let mut cursor = cursor(&fake, 100, false);
    let stop = Stop::never();
    assert_eq!(read(&mut cursor, 25).len(), 2);
    cursor.release(26_001, &stop).unwrap();
    cursor.release(27_001, &stop).unwrap();
    assert_eq!(read(&mut cursor, 100), [(30, None), (60, Some(3.0))]);
}

#[test]
fn a_release_into_a_hole_leaves_the_rest_of_it_out() {
    let fake = Fake::start();
    let pages = vec![page(10, 10, None, &[1.0, 2.0]), page(60, 10, None, &[3.0])];
    metric(&fake, false).set_pages(0, pages);
    let mut cursor = cursor(&fake, 100, false);
    assert_eq!(read(&mut cursor, 25).len(), 2);
    cursor.release(45_000, &Stop::never()).unwrap();
    assert_eq!(read(&mut cursor, 100), [(60, Some(3.0))]);
    assert_eq!(replayed(&mut cursor, 45, 100), [(60, Some(3.0))]);
}

#[test]
fn a_release_directly_after_the_last_sample_opens_no_page() {
    let fake = Fake::start();
    let pages = vec![page(10, 1, None, &[1.0; 5]), page(15, 1, None, &[2.0; 5])];
    metric(&fake, false).set_pages(0, pages);
    let mut cursor = cursor(&fake, 100, false);
    let stop = Stop::never();
    for _ in 0..5 {
        assert!(matches!(cursor.next(99_000, &stop), Ok(Next::Sample(_))));
    }
    cursor.release(14_001, &stop).unwrap();
    assert_eq!(cursor.usage().pages[0], 1);
    assert_eq!(read(&mut cursor, 100).len(), 5);
}

#[test]
fn a_release_before_the_first_read_gives_up_its_samples() {
    let fake = Fake::start();
    metric(&fake, false).set_samples(&[(1, Some(1.0)), (2, Some(2.0))]);
    let mut cursor = cursor(&fake, 9, false);
    cursor.release(1001, &Stop::never()).unwrap();
    assert_eq!(read(&mut cursor, 9), [(2, Some(2.0))]);
}

#[test]
fn a_sample_that_is_given_up_with_its_return_is_told_before_the_next_call() {
    let calls: [fn(&mut Cursor, &Stop<'_>); 3] = [
        |cursor, stop| assert_eq!(cursor.replay(8001, stop), Ok(())),
        |cursor, stop| assert_eq!(cursor.release(8500, stop), Ok(())),
        |cursor, stop| while cursor.next(99_000, stop) != Ok(Next::End) {},
    ];
    for (at, call) in calls.into_iter().enumerate() {
        let fake = Fake::start();
        metric(&fake, false).set_pages(0, vec![page(1, 1, None, &[1.0; 20])]);
        let mut cursor = cursor(&fake, 99, false);
        let stop = Stop::never();
        let mut released = 0;
        while let Next::Sample(sample) = cursor.next_releasing(8000, &stop).unwrap() {
            released += usize::from(cursor.is_window_empty());
            if !cursor.is_window_empty() {
                cursor.release(sample.time_ms + 1, &stop).unwrap();
            }
        }
        assert_eq!((released, fake.kept_from()), (7, vec![2]));
        // The window is empty, so a replay has nothing.
        assert_eq!(cursor.replay_next(9000, &stop), Err(CursorError::NoReplay));
        call(&mut cursor, &stop);
        assert_eq!(fake.kept_from(), [9], "call {at}");
    }
}

// ---- replay

#[test]
fn a_replay_goes_on_when_its_end_moves() {
    let fake = Fake::start();
    let slots = [1.0, 2.0, 3.0, 4.0, 5.0, 6.0];
    for counter in [false, true] {
        metric(&fake, counter).set_pages(0, vec![page(1, 1, Some(0.0), &slots)]);
        for pin_window in [false, true] {
            let series = open(&fake, &request(1, 9, counter));
            let options = CursorOptions {
                pin_window,
                ..options(1, 9)
            };
            let mut cursor = series.cursor(&ReadGroup::new(fake.agent()), options);
            let all = read(&mut cursor, 6);
            assert_eq!(all.len(), 6);
            let stop = Stop::never();
            cursor.replay(2000, &stop).unwrap();
            let mut again = Vec::new();
            for until in [3, 3, 6] {
                while let Next::Sample(sample) = cursor.replay_next(until * 1000, &stop).unwrap() {
                    again.push((sample.time_ms / 1000, sample.value));
                }
            }
            assert_eq!(
                again,
                all[1..],
                "counter {counter}, pin_window {pin_window}"
            );
        }
    }
}

#[test]
fn a_replay_outside_of_the_window_is_refused() {
    let fake = Fake::start();
    metric(&fake, false).set_pages(0, vec![page(1, 1, None, &[1.0; 9])]);
    let mut cursor = cursor(&fake, 9, false);
    let stop = Stop::never();
    assert_eq!(cursor.replay_next(9000, &stop), Err(CursorError::NoReplay));
    read(&mut cursor, 6);
    cursor.release(3000, &stop).unwrap();
    assert_eq!(cursor.replay(2999, &stop), Err(CursorError::OutsideWindow));
    assert_eq!(cursor.replay(6001, &stop), Err(CursorError::OutsideWindow));
    assert_eq!(cursor.error(), None);
    assert_eq!(replayed(&mut cursor, 3, 9).len(), 4);
    // The release ends the replay.
    cursor.release(4000, &stop).unwrap();
    assert_eq!(cursor.replay_next(9000, &stop), Err(CursorError::NoReplay));
    assert_eq!(read(&mut cursor, 9).len(), 3);
}

#[test]
fn a_replay_before_the_first_read_is_empty() {
    let fake = Fake::start();
    for counter in [false, true] {
        let slots = vec![page(1, 1, Some(0.0), &[1.0; 9])];
        metric(&fake, counter).set_pages(0, slots);
        let mut cursor = cursor_from(&fake, 5, 9, counter);
        assert_eq!(replayed(&mut cursor, 5, 9), []);
        assert_eq!(read(&mut cursor, 9).len(), 5, "counter {counter}");
    }
}

#[test]
fn a_replay_that_is_asked_for_the_time_before_its_start_goes_on_later() {
    let fake = Fake::start();
    let stop = Stop::never();
    for counter in [false, true] {
        let slots = vec![page(10, 10, Some(0.0), &[1.0, 1.0, 1.0])];
        metric(&fake, counter).set_pages(0, slots);
        let mut cursor = cursor(&fake, 99, counter);
        let samples = read(&mut cursor, 99);
        cursor.replay(25_000, &stop).unwrap();
        let before = cursor.replay_next(22_000, &stop);
        assert_eq!(before, Ok(Next::End), "counter {counter}");
        let Ok(Next::Sample(sample)) = cursor.replay_next(99_000, &stop) else {
            panic!("the last sample is in the window");
        };
        assert_eq!((sample.time_ms / 1000, sample.value), samples[2]);
    }
}

// ---- counters

#[test]
fn a_counter_has_the_same_values_wherever_a_cursor_starts() {
    let fake = Fake::start();
    let pages = vec![
        page(1, 1, None, &[1.0, 2.0, 3.0]),
        page(4, 1, Some(100.0), &[4.0, 5.0]),
    ];
    metric(&fake, true).set_pages(0, pages);
    let all = numbers(&[(1, 1.0), (2, 3.0), (3, 6.0), (4, 10.0), (5, 15.0)]);
    for start in 1..=5 {
        let mut cursor = cursor_from(&fake, start, 5, true);
        let rest = &all[start as usize - 1..];
        assert_eq!(read(&mut cursor, 5), rest, "from {start}");
        assert_eq!(replayed(&mut cursor, start, 5), rest, "from {start} again");
    }
}

#[test]
fn a_counter_starts_with_what_a_new_page_says_and_restarts_at_a_reset() {
    let fake = Fake::start();
    let mut first = page(1, 1, Some(100.0), &[1.0, 2.0, 3.0]);
    first.slots[2].reset = true;
    metric(&fake, true).set_pages(0, vec![first]);
    let expected = numbers(&[(1, 101.0), (2, 103.0), (3, 3.0)]);
    assert_eq!(read(&mut cursor(&fake, 9, true), 9), expected);
}

#[test]
fn an_old_counter_that_goes_down_goes_up_when_asked() {
    let fake = Fake::start();
    metric(&fake, true).set_samples(&[(1, Some(5.0)), (2, Some(-2.0))]);
    let series = open(&fake, &request(1, 9, true));
    let group = ReadGroup::new(fake.agent());
    for (absolute, last) in [(false, 3.0), (true, 7.0)] {
        let options = CursorOptions {
            absolute,
            ..options(1, 9)
        };
        let mut cursor = series.cursor(&group, options);
        assert_eq!(read(&mut cursor, 9), numbers(&[(1, 5.0), (2, last)]));
    }
}

// ---- more than one tier

/// Tier 1 has the seconds 1 to 60, and tier 0 goes on in the middle of the slot at 60.
fn two_tiers(fake: &Fake, counter: bool, fine: Vec<StoredPage>) {
    let metric = metric(fake, counter);
    metric.set_pages(1, vec![page(10, 10, None, &[1.0; 6])]);
    metric.set_pages(0, fine);
}

#[test]
fn the_last_coarse_slot_serves_its_complete_interval() {
    let fake = Fake::start();
    two_tiers(&fake, true, vec![page(55, 1, None, &[1.0; 8])]);
    let mut cursor = cursor(&fake, 99, true);
    let expected = [
        (10, 10.0),
        (20, 20.0),
        (30, 30.0),
        (40, 40.0),
        (50, 50.0),
        (60, 60.0),
        (61, 61.0),
        (62, 62.0),
    ];
    assert_eq!(read(&mut cursor, 99), numbers(&expected));
    assert_eq!(cursor.usage().points[..2], [2, 6]);
    assert_eq!(replayed(&mut cursor, 1, 99), numbers(&expected));
    // The coarse slot is read from its page again.
    assert_eq!(cursor.usage().points[..2], [2, 7]);
}

#[test]
fn a_coarse_slot_that_is_only_looked_at_is_not_added() {
    let fake = Fake::start();
    two_tiers(&fake, true, vec![page(55, 1, None, &[1.0; 8])]);
    let mut cursor = cursor(&fake, 99, true);
    let stop = Stop::never();
    assert_eq!(read(&mut cursor, 50).len(), 5);
    for until in [52, 55, 59] {
        assert_eq!(cursor.next(until * 1000, &stop), Ok(Next::Later));
    }
    assert_eq!(cursor.usage().folds, 5);
    assert_eq!(read(&mut cursor, 60), numbers(&[(60, 60.0)]));
    assert_eq!(cursor.usage().folds, 6);
    // And the same for a replay.
    cursor.replay(50_000, &stop).unwrap();
    let mut again = Vec::new();
    for until in [55, 59, 60] {
        while let Next::Sample(sample) = cursor.replay_next(until * 1000, &stop).unwrap() {
            again.push((sample.time_ms / 1000, sample.value));
        }
    }
    assert_eq!(again, numbers(&[(50, 50.0), (60, 60.0)]));
}

#[test]
fn a_coarse_slot_without_a_value_leaves_its_interval_to_the_finer_tier() {
    let fake = Fake::start();
    two_tiers(&fake, true, vec![page(55, 1, None, &[1.0; 8])]);
    let mut coarse = page(10, 10, None, &[1.0; 6]);
    coarse.slots[5] = StoredSlot::empty();
    let metric = fake
        .host("host")
        .context("context")
        .instance("chart")
        .metric("metric");
    metric.set_pages(1, vec![coarse]);
    let samples = read(&mut cursor(&fake, 99, true), 99);
    assert_eq!(samples[4..6], numbers(&[(50, 50.0), (55, 51.0)]));
    assert_eq!(samples.len(), 5 + 8);
}

#[test]
fn a_hole_inside_the_last_coarse_slot_gives_no_sample() {
    let fake = Fake::start();
    let fine = vec![page(52, 1, None, &[1.0; 4]), page(58, 1, None, &[1.0; 6])];
    two_tiers(&fake, true, fine);
    let samples = read(&mut cursor(&fake, 99, true), 99);
    let expected = [(60, 60.0), (61, 61.0), (62, 62.0), (63, 63.0)];
    assert_eq!(samples[5..], numbers(&expected));
}

#[test]
fn a_request_chooses_the_tier() {
    let fake = Fake::start();
    let metric = metric(&fake, false);
    metric.set_pages(1, vec![page(10, 10, None, &[1.0; 6])]);
    metric.set_pages(0, vec![page(1, 1, None, &[1.0; 65])]);
    let points = |tier, resolution| {
        let request = SeriesRequest {
            tier,
            resolution,
            ..request(1, 99, false)
        };
        let series = try_open(&fake, &request).unwrap()?;
        let mut cursor = series.cursor(&ReadGroup::new(fake.agent()), options(1, 99));
        read(&mut cursor, 99);
        Some(cursor.usage().points[..2].to_vec())
    };
    let coarse = |max_cadence_s, fine_tail| {
        Some(Resolution {
            max_cadence_s,
            last_ms: 65_000,
            fine_tail,
        })
    };
    assert_eq!(points(None, None), Some(vec![65, 0]));
    assert_eq!(points(Some(0), None), Some(vec![65, 0]));
    assert_eq!(points(Some(1), None), Some(vec![0, 6]));
    assert_eq!(points(Some(2), None), None);
    assert_eq!(points(Some(u32::MAX), None), None);
    assert_eq!(points(None, coarse(9, true)), Some(vec![65, 0]));
    assert_eq!(points(None, coarse(10, true)), Some(vec![5, 6]));
}

// ---- failures

const IO: ReadError = ReadError {
    cause: ReadCause::Io,
    system_errno: 5,
    file: 1,
    block: 2,
    slot: 3,
};

#[test]
fn a_series_can_have_no_data_or_fail_to_open() {
    let fake = Fake::start();
    let metric = metric(&fake, false);
    assert!(try_open(&fake, &request(1, 9, false)).unwrap().is_none());
    metric.set_samples(&[(5, Some(1.0))]);
    assert!(try_open(&fake, &request(1, 4, false)).unwrap().is_none());
    assert!(try_open(&fake, &request(9, 1, false)).unwrap().is_none());
    fake.fail_open(Some(IO));
    assert_eq!(try_open(&fake, &request(1, 9, false)).err(), Some(IO));
}

#[test]
fn a_failed_cursor_stays_failed() {
    let fake = Fake::start();
    let mut slots = page(1, 1, None, &[1.0; 9]);
    slots.slots[4].bad = true;
    metric(&fake, false).set_pages(0, vec![slots]);
    let mut cursor = cursor(&fake, 9, false);
    let stop = Stop::never();
    assert_eq!(read(&mut cursor, 4).len(), 4);
    assert_eq!(cursor.next(9000, &stop), Err(CursorError::Read));
    let error = cursor.error().expect("the cursor failed");
    assert_eq!((error.cause, error.slot), (ReadCause::Payload, 4));
    assert_eq!(cursor.next(9000, &stop), Err(CursorError::Read));
    assert_eq!(cursor.release(3000, &stop), Err(CursorError::Read));
    assert_eq!(cursor.replay(1000, &stop), Err(CursorError::Read));
    assert_eq!(cursor.replay_next(9000, &stop), Err(CursorError::Read));
    assert_eq!(cursor.error(), Some(error));
}

#[test]
fn a_cursor_can_fail_at_its_first_read() {
    let fake = Fake::start();
    metric(&fake, false).set_samples(&[(1, Some(1.0))]);
    fake.fail_read(Some(IO));
    let mut cursor = cursor(&fake, 9, false);
    assert_eq!(cursor.next(9000, &Stop::never()), Err(CursorError::Read));
    assert_eq!(cursor.error(), Some(IO));
}

#[test]
fn a_stop_ends_a_read_and_the_samples_before_it_are_right() {
    let fake = Fake::start();
    let pages = (0..4).map(|at| page(1 + at * 3, 1, None, &[at as f64; 3]));
    metric(&fake, false).set_pages(0, pages.collect());
    let whole = read(&mut cursor(&fake, 12, false), 12);
    let flag = AtomicBool::new(false);
    let stop = Stop::new(&flag, None);
    let mut cursor = cursor(&fake, 12, false);
    let mut samples = Vec::new();
    while let Ok(Next::Sample(sample)) = cursor.next(12_000, &stop) {
        samples.push((sample.time_ms / 1000, sample.value));
        flag.store(samples.len() >= 5, Ordering::Release);
    }
    // The page that is open is read to its end.
    assert_eq!(samples, whole[..6]);
    assert_eq!(cursor.error().unwrap().cause, ReadCause::Cancelled);
    assert_eq!(stop.interrupted(), Some(crate::Interrupted::Cancelled));
}

// ---- work, and the ends of the handles

#[test]
fn the_usage_is_right_after_each_sample() {
    let fake = Fake::start();
    for counter in [false, true] {
        let pages = vec![
            page(1, 1, Some(0.0), &[1.0; 5]),
            page(6, 1, Some(0.0), &[1.0; 5]),
        ];
        metric(&fake, counter).set_pages(0, pages);
        let mut cursor = cursor(&fake, 99, counter);
        for at in 1..=10 {
            assert!(matches!(
                cursor.next(99_000, &Stop::never()),
                Ok(Next::Sample(_))
            ));
            let usage = cursor.usage();
            assert_eq!(usage.points[0], at);
            assert_eq!(usage.folds, if counter { at } else { 0 });
            assert_eq!(usage.pages[0], if at <= 5 { 1 } else { 2 });
            assert_eq!((usage.readers, usage.replayed), (1, 0));
        }
        // A replay begins to read where the window does.
        replayed(&mut cursor, 8, 99);
        let usage = cursor.usage();
        assert_eq!((usage.points[0], usage.replayed), (10, 10));
    }
}

/// 40 slots on one page, with an empty one at second 10, where the counter begins again.
fn forty(fake: &Fake, counter: bool) -> StoredPage {
    let mut page = page(1, 1, counter.then_some(0.0), &[1.0; 40]);
    page.slots[9] = StoredSlot {
        sum: None,
        reset: true,
        ..StoredSlot::number(0.0)
    };
    metric(fake, counter).set_pages(0, vec![page.clone()]);
    page
}

fn forty_samples(counter: bool, first: i64, last: i64) -> Vec<(i64, Option<f64>)> {
    let value = |time| match time {
        10 => None,
        _ if !counter => Some(1.0),
        1..10 => Some(time as f64),
        _ => Some((time - 10) as f64),
    };
    (first..=last).map(|time| (time, value(time))).collect()
}

#[test]
fn cursors_of_a_group_can_take_turns_at_each_sample() {
    let fake = Fake::start();
    for counter in [false, true] {
        forty(&fake, counter);
        let series = open(&fake, &request(1, 99, counter));
        let group = ReadGroup::new(fake.agent());
        let stop = Stop::never();
        let mut cursors = [(); 3].map(|()| series.cursor(&group, options(1, 99)));
        for cursor in &mut cursors {
            read(cursor, 5);
            cursor.replay(1000, &stop).unwrap();
        }
        let mut samples = vec![Vec::new(); 3];
        for _ in 6..=40 {
            for (cursor, samples) in cursors.iter_mut().zip(&mut samples) {
                // The replay is between the samples of `next` too.
                cursor.replay_next(99_000, &stop).unwrap();
                let Ok(Next::Sample(sample)) = cursor.next(99_000, &stop) else {
                    panic!("a sample is missing after {samples:?}");
                };
                samples.push((sample.time_ms / 1000, sample.value));
            }
        }
        for (cursor, samples) in cursors.iter().zip(samples) {
            assert_eq!(samples, forty_samples(counter, 6, 40));
            let usage = cursor.usage();
            assert_eq!((usage.points[0], usage.replayed), (40, 35));
            assert_eq!(usage.folds, if counter { 75 } else { 0 });
        }
    }
}

/// To give back what was read ahead, C decodes the page again. At each sample that costs far more than it saves, and the
/// answers are the same: only this test sees it.
#[test]
fn no_way_of_reading_decodes_a_page_again_and_again() {
    const SLOTS: i64 = 1000;
    type Way = fn(&mut [Cursor; 2], &Stop<'_>);
    fn each(cursor: &mut Cursor, stop: &Stop<'_>, mut then: impl FnMut(&mut Cursor, i64)) {
        while let Next::Sample(sample) = cursor.next(9_999_000, stop).unwrap() {
            then(cursor, sample.time_ms);
        }
    }
    // The number says how often the page may be decoded. It has the slots that the way itself reads again.
    let ways: [(&str, Way, u64); 9] = [
        ("all", |[one, _], stop| each(one, stop, |_, _| ()), 1),
        (
            // As a range query over many series: all are asked for their first sample before the steps begin.
            "the first sample of two cursors, then steps in turns",
            |cursors, stop| {
                for cursor in &mut *cursors {
                    cursor.next(9_999_000, stop).unwrap();
                }
                for step in 1..=SLOTS / 15 + 1 {
                    for cursor in &mut *cursors {
                        while let Next::Sample(_) = cursor.next(step * 15_000, stop).unwrap() {}
                    }
                }
            },
            2,
        ),
        (
            "release each sample",
            |[one, _], stop| {
                each(one, stop, |one, time| one.release(time + 1, stop).unwrap());
            },
            1,
        ),
        (
            "release the 61st sample",
            |[one, _], stop| {
                each(one, stop, |one, time| {
                    one.release(time - 60_000, stop).unwrap()
                });
            },
            2,
        ),
        (
            "release each, two cursors in turns",
            |[one, two], stop| {
                each(one, stop, |_, time| {
                    two.next(9_999_000, stop).unwrap();
                    two.release(time + 1, stop).unwrap();
                });
            },
            2,
        ),
        (
            "replay all",
            |[one, _], stop| {
                each(one, stop, |_, _| ());
                one.replay(1000, stop).unwrap();
                while one.replay_next(9_999_000, stop).unwrap() != Next::End {}
            },
            2,
        ),
        (
            "replay, two cursors in turns",
            |[one, two], stop| {
                each(one, stop, |_, _| ());
                each(two, stop, |_, _| ());
                one.replay(1000, stop).unwrap();
                two.replay(1000, stop).unwrap();
                while one.replay_next(9_999_000, stop).unwrap() != Next::End {
                    two.replay_next(9_999_000, stop).unwrap();
                }
            },
            4,
        ),
        (
            "replay the last sample and release it",
            |[one, _], stop| {
                each(one, stop, |one, time| {
                    one.replay(time, stop).unwrap();
                    one.replay_next(time, stop).unwrap();
                    one.release(time + 1, stop).unwrap();
                });
            },
            2,
        ),
        (
            "replay ten samples and release the first",
            |[one, _], stop| {
                each(one, stop, |one, time| {
                    one.replay((time - 9000).max(1000), stop).unwrap();
                    while one.replay_next(time, stop).unwrap() != Next::End {}
                    one.release(time - 9000, stop).unwrap();
                });
            },
            13,
        ),
    ];
    let fake = Fake::start();
    for counter in [false, true] {
        let start = counter.then_some(0.0);
        let values = [1.0; SLOTS as usize];
        metric(&fake, counter).set_pages(0, vec![page(1, 1, start, &values)]);
        let series = open(&fake, &request(1, SLOTS, counter));
        for (name, way, most) in ways {
            let group = ReadGroup::new(fake.agent());
            let mut cursors = [(); 2].map(|()| series.cursor(&group, options(1, SLOTS)));
            way(&mut cursors, &Stop::never());
            let decoded = fake.decoded();
            assert!(decoded <= most * SLOTS as u64 + 100, "{name}: {decoded}");
        }
    }
}

#[test]
fn what_is_read_ahead_and_not_returned_does_not_count() {
    let fake = Fake::start();
    let stop = Stop::never();
    for counter in [false, true] {
        forty(&fake, counter);
        let mut cursor = cursor(&fake, 99, counter);
        for _ in 1..=20 {
            cursor.next(99_000, &stop).unwrap();
        }
        assert_eq!(cursor.usage().points[0], 20);
        for _ in 1..=2 {
            cursor.replay(1000, &stop).unwrap();
            for _ in 1..=3 {
                cursor.replay_next(99_000, &stop).unwrap();
            }
        }
        let usage = cursor.usage();
        assert_eq!((usage.points[0], usage.replayed), (20, 6));
        assert_eq!(usage.folds, if counter { 26 } else { 0 });
        cursor.release(15_000, &stop).unwrap();
        assert_eq!(
            replayed(&mut cursor, 15, 99),
            forty_samples(counter, 15, 20)
        );
        assert_eq!(read(&mut cursor, 99), forty_samples(counter, 21, 40));
    }
}

#[test]
fn a_release_after_each_sample_does_not_call_c_each_time() {
    let fake = Fake::start();
    let stop = Stop::never();
    for counter in [false, true] {
        forty(&fake, counter);
        let mut cursor = cursor(&fake, 99, counter);
        let calls = || fake.calls("nd_agent_series_trim") + fake.calls("nd_agent_series_release");
        let before = calls();
        while let Next::Sample(sample) = cursor.next(99_000, &stop).unwrap() {
            cursor.release(sample.time_ms + 1, &stop).unwrap();
        }
        // One at the start of the page and two at its end.
        assert!(calls() - before <= 3, "{} calls", calls() - before);
    }
}

#[test]
fn a_release_of_a_gauge_on_its_page_reads_nothing_again() {
    let fake = Fake::start();
    let stop = Stop::never();
    let metric = metric(&fake, false);
    // Inside of the page, after the last second of the cursor, and in a coarse tier.
    for (tier, cadence, release_ms) in [(0, 1, 12_001), (0, 1, 15_500), (1, 10, 12_001)] {
        metric.set_pages(1 - tier, Vec::new());
        metric.set_pages(tier, vec![page(2, cadence, None, &[1.0; 20])]);
        let series = open(&fake, &request(1, 15, false));
        let options = CursorOptions {
            end_ms: 15_900,
            ..options(1, 15)
        };
        let mut cursor = series.cursor(&ReadGroup::new(fake.agent()), options);
        while cursor.next(15_900, &stop).unwrap() != Next::End {}
        cursor.release(release_ms, &stop).unwrap();
        assert_eq!(cursor.usage().replayed, 0, "tier {tier}, {release_ms}");
    }
}

#[test]
fn a_replay_that_keeps_only_the_ends_lets_its_page_go_at_each_end() {
    let fake = Fake::start();
    let stop = Stop::never();
    forty(&fake, false);
    let series = open(&fake, &request(1, 99, false));
    let options = CursorOptions {
        pin_window: false,
        ..options(1, 99)
    };
    let mut cursor = series.cursor(&ReadGroup::new(fake.agent()), options);
    read(&mut cursor, 99);
    cursor.replay(1000, &stop).unwrap();
    let stops = || fake.calls("nd_agent_series_replay_stop");
    for until in [3, 7] {
        let before = stops();
        while cursor.replay_next(until * 1000, &stop).unwrap() != Next::End {
            assert_eq!(stops(), before);
        }
        assert_eq!(stops(), before + 1, "until {until}");
    }
}

#[test]
fn an_error_comes_at_its_sample() {
    let fake = Fake::start();
    let stop = Stop::never();
    for counter in [false, true] {
        let mut page = forty(&fake, counter);
        page.slots[24].bad = true;
        metric(&fake, counter).set_pages(0, vec![page]);
        let mut cursor = cursor(&fake, 99, counter);
        let mut samples = Vec::new();
        while let Ok(Next::Sample(sample)) = cursor.next(99_000, &stop) {
            samples.push((sample.time_ms / 1000, sample.value));
        }
        assert_eq!(samples, forty_samples(counter, 1, 24));
        assert_eq!(cursor.error().map(|error| error.slot), Some(24));
        assert_eq!(cursor.usage().points[0], 24);
    }
}

#[test]
fn the_asked_time_can_go_back_to_the_last_sample() {
    let fake = Fake::start();
    let stop = Stop::never();
    for counter in [false, true] {
        forty(&fake, counter);
        // The samples that are read with a far time, before the near one: in the first call and in the middle of a run.
        for far in [1, 2, 7] {
            for release in [false, true] {
                let mut cursor = cursor(&fake, 99, counter);
                let mut samples = Vec::new();
                for _ in 1..=far {
                    let Next::Sample(sample) = cursor.next(99_000, &stop).unwrap() else {
                        panic!("a sample is missing after {samples:?}");
                    };
                    samples.push((sample.time_ms / 1000, sample.value));
                }
                assert_eq!(cursor.next(far * 1000, &stop), Ok(Next::Later));
                assert_eq!(cursor.next(far * 1000 + 999, &stop), Ok(Next::Later));
                if release {
                    cursor.release(far * 1000, &stop).unwrap();
                    assert_eq!(
                        replayed(&mut cursor, far, 99),
                        forty_samples(counter, far, far)
                    );
                } else {
                    assert_eq!(replayed(&mut cursor, 1, 99), samples);
                }
                samples.extend(read(&mut cursor, far + 2));
                samples.extend(read(&mut cursor, 40));
                assert_eq!(samples, forty_samples(counter, 1, 40));
                assert_eq!(cursor.usage().points[0], 40);
            }
        }
    }
}

#[cfg(debug_assertions)]
#[test]
#[should_panic(expected = "before the end of its window: 4999 before 5000")]
fn the_asked_time_must_not_be_before_the_window_ends() {
    let fake = Fake::start();
    forty(&fake, false);
    let mut cursor = cursor(&fake, 99, false);
    read(&mut cursor, 5);
    let _ = cursor.next(4999, &Stop::never());
}

#[test]
fn a_failed_cursor_repeats_its_error_whatever_it_is_asked() {
    let fake = Fake::start();
    forty(&fake, false);
    let mut cursor = cursor(&fake, 99, false);
    let stop = Stop::never();
    fake.fail_read(Some(IO));
    assert_eq!(cursor.next(99_000, &stop), Err(CursorError::Read));
    assert_eq!(cursor.next(-1000, &stop), Err(CursorError::Read));
}

#[cfg(debug_assertions)]
#[test]
#[should_panic(expected = "a replay is asked for less than before: 2000 after 3000")]
fn the_asked_time_of_a_replay_must_not_go_back() {
    let fake = Fake::start();
    forty(&fake, false);
    let mut cursor = cursor(&fake, 99, false);
    read(&mut cursor, 5);
    cursor.replay(1000, &Stop::never()).unwrap();
    cursor.replay_next(3000, &Stop::never()).unwrap();
    let _ = cursor.replay_next(2000, &Stop::never());
}

#[test]
fn others_know_where_a_cursor_is_when_they_read() {
    let fake = Fake::start();
    two_tiers(
        &fake,
        false,
        vec![page(61, 1, None, &[1.0; 5]), page(66, 1, None, &[1.0; 5])],
    );
    let series = open(&fake, &request(1, 99, false));
    let group = ReadGroup::new(fake.agent());
    let mut first = series.cursor(&group, options(1, 99));
    let mut second = series.cursor(&group, options(1, 99));
    let mut early = series.cursor(&group, options(1, 60));
    read(&mut early, 60);
    // The coarse tier is read, so what comes next is the finer one.
    read(&mut first, 60);
    read(&mut second, 99);
    let done = u32::MAX;
    assert_eq!(
        fake.read_ahead(),
        [
            [0, 0, 0],
            [0, 0, done],
            [1, 0, done],
            [1, 0, done],
            [1, 1, done],
            [1, 1, done],
        ]
    );
}

#[test]
fn others_know_it_when_a_read_goes_on_in_the_next_tier() {
    let fake = Fake::start();
    two_tiers(&fake, true, vec![page(61, 1, None, &[1.0; 5])]);
    // The counter is added up from the first slot, so one call reads through the coarse tier.
    let mut cursor = cursor_from(&fake, 61, 99, true);
    assert!(matches!(
        cursor.next(61_000, &Stop::never()),
        Ok(Next::Sample(_))
    ));
    assert_eq!(fake.read_ahead(), [[0], [1]]);
}

#[test]
fn others_know_it_after_the_last_sample_of_a_tier() {
    let fake = Fake::start();
    two_tiers(&fake, false, vec![page(61, 1, None, &[1.0; 5])]);
    let series = open(&fake, &request(1, 99, false));
    let group = ReadGroup::new(fake.agent());
    let [mut first, mut second] = [(); 2].map(|()| series.cursor(&group, options(1, 99)));
    let stop = Stop::never();
    for _ in 1..=6 {
        first.next(99_000, &stop).unwrap();
    }
    second.next(99_000, &stop).unwrap();
    assert_eq!(fake.read_ahead(), [[0, 0], [1, 0]]);
}

#[test]
fn the_ends_of_a_window_are_in_the_tiers_of_its_first_and_last_sample() {
    let fake = Fake::start();
    two_tiers(&fake, false, vec![page(61, 1, None, &[1.0; 5])]);
    let series = open(&fake, &request(1, 99, false));
    let options = CursorOptions {
        pin_window: false,
        ..options(1, 99)
    };
    let mut cursor = series.cursor(&ReadGroup::new(fake.agent()), options);
    read(&mut cursor, 62);
    cursor.release(61_000, &Stop::never()).unwrap();
    assert_eq!(fake.ends(), [(0, 0), (0, 1), (1, 1)]);
}

#[test]
fn others_do_not_read_for_a_cursor_that_is_done() {
    let ends: [fn(&mut Cursor, &Stop<'_>); 2] = [
        |cursor, stop| assert_eq!(cursor.release(5001, stop), Ok(())),
        |cursor, stop| assert_eq!(cursor.next(5000, stop), Err(CursorError::Read)),
    ];
    for (at, end) in ends.into_iter().enumerate() {
        let fake = Fake::start();
        let mut slots = page(1, 1, None, &[1.0; 9]);
        slots.slots[2].bad = at == 1;
        metric(&fake, false).set_pages(0, vec![slots]);
        let series = open(&fake, &request(1, 9, false));
        let group = ReadGroup::new(fake.agent());
        let mut first = series.cursor(&group, options(1, 5));
        let mut second = series.cursor(&group, options(1, 9));
        assert_eq!(read(&mut first, 2).len(), 2);
        end(&mut first, &Stop::never());
        assert_eq!(read(&mut second, 2).len(), 2);
        assert_eq!(fake.read_ahead(), [[0, 0], [u32::MAX, 0]], "end {at}");
    }
}

#[test]
fn a_slot_that_cannot_be_added_is_in_the_usage() {
    let fake = Fake::start();
    let mut slots = page(1, 1, None, &[1.0; 3]);
    // A sum of no samples.
    slots.slots[2].count = 0;
    metric(&fake, true).set_pages(0, vec![slots]);
    let mut cursor = cursor(&fake, 9, true);
    assert_eq!(read(&mut cursor, 2).len(), 2);
    assert_eq!(cursor.next(9000, &Stop::never()), Err(CursorError::Read));
    let usage = cursor.usage();
    assert_eq!((usage.points[0], usage.folds), (3, 3));
}

#[test]
fn a_run_before_a_slot_that_cannot_be_added_leaves_the_sum_before_it() {
    let fake = Fake::start();
    let mut slots = page(1, 1, None, &[1.0; 5]);
    // The counter begins again, and then there is a sum of no samples.
    slots.slots[3].reset = true;
    slots.slots[3].count = 0;
    metric(&fake, true).set_pages(0, vec![slots]);
    let series = open(&fake, &request(1, 9, true));
    let group = ReadGroup::new(fake.agent());
    let stop = Stop::never();
    let mut cursor = series.cursor(&group, options(1, 9));
    let samples = [(1, Some(1.0)), (2, Some(2.0)), (3, Some(3.0))];
    assert_eq!(read(&mut cursor, 3), samples);
    assert_eq!(cursor.next(9000, &stop), Err(CursorError::Read));

    // A cursor cannot show the sum itself: its next slot is the one that fails.
    let mut readers = Readers::new(series, group, 9, false, false);
    assert_eq!(readers.open(0, &stop), Ok(()));
    let page = readers.next_page(0, 1, &stop);
    assert!(matches!(page, Ok(Found::Page(_))));
    let mut counter = SeriesCounter {
        value: 0.0,
        started: false,
    };
    let first = readers.slot(0, 0, Some(&mut counter), &stop);
    assert!(first.is_ok_and(|slot| slot.value == 1.0));
    let mut run = Run::default();
    let more = readers.read_values(0, 1, 9, Some(&mut counter), &mut run);
    assert!(more.is_ok());
    assert_eq!((run.len(), counter.value), (2, 3.0));
    assert_eq!(readers.sum_after_run(), 3.0);
    let failed = readers.slot(0, 3, Some(&mut counter), &stop);
    assert!(matches!(failed, Err(SlotError::Add(_))));
}

#[test]
fn handles_may_be_dropped_in_any_order() {
    let fake = Fake::start();
    metric(&fake, false).set_samples(&[(1, Some(1.0))]);
    let host = fake.agent().host(b"host").unwrap().open().unwrap();
    let series = Series::open(&host, Uuid(UUID), &request(1, 9, false), &Stop::never());
    let series = series.unwrap().expect("there is data");
    let group = ReadGroup::new(fake.agent());
    let mut cursor = series.cursor(&group, options(1, 9));
    drop((host, group, series));
    assert_eq!(read(&mut cursor, 9), [(1, Some(1.0))]);
    drop(cursor);
    assert_eq!(fake.finish(), [""; 0]);
}

// ---- what the fake refuses

/// What the fake says when the raw functions are used in a wrong way, for a cursor of a counter.
fn faults(
    misuse: impl FnOnce(&Series, *mut sys::RRDENG_SERIES_GROUP, *mut sys::RRDENG_SERIES_CURSOR),
) -> Vec<String> {
    let fake = Fake::start();
    metric(&fake, true).set_samples(&[(1, Some(1.0)), (2, Some(2.0))]);
    let series = open(&fake, &request(1, 9, true));
    let group = ReadGroup::new(fake.agent());
    // SAFETY: the series and the group are held.
    let cursor = unsafe {
        sys::nd_agent_series_cursor_create(group.as_ptr(), series.as_ptr(), 9, false, false)
    };
    misuse(&series, group.as_ptr(), cursor);
    // The misuse has freed some of them already.
    mem::forget((series, group));
    let mut found = fake.finish();
    found.retain(|fault| fault.starts_with("nd_agent_"));
    found
}

#[test]
fn the_fake_refuses_owners_that_go_before_a_cursor() {
    let found = faults(|series, group, _| {
        // SAFETY: the fake only looks up the addresses.
        unsafe {
            sys::nd_agent_series_group_free(group);
            sys::nd_agent_series_close(series.as_ptr().cast_mut());
            sys::nd_agent_series_close(series.as_ptr().cast_mut());
        }
    });
    let expected = [
        "nd_agent_series_group_free comes before a cursor of the group is freed",
        "nd_agent_series_close comes before a cursor of the series is freed",
        "nd_agent_series_close comes before a cursor of the series is freed",
        "nd_agent_series_close gets a series that is not open",
    ];
    assert_eq!(found, expected);
}

#[test]
fn the_fake_refuses_a_host_that_goes_before_its_series() {
    let fake = Fake::start();
    metric(&fake, false).set_samples(&[(1, Some(1.0))]);
    let host = fake.agent().host(b"host").unwrap().open().unwrap();
    let series = Series::open(&host, Uuid(UUID), &request(1, 9, false), &Stop::never());
    // SAFETY: the fake only looks up the address. The clone in the series gives it back a second time.
    unsafe { crate::sys::hosts::nd_agent_host_unpin(host.as_ptr()) };
    mem::forget((host, series));
    let found = fake.finish();
    let expected = "nd_agent_host_unpin comes before a series of the host is closed";
    assert!(found.iter().any(|fault| fault == expected), "{found:?}");
}

#[test]
fn the_fake_refuses_a_span_without_a_reader() {
    let found = faults(|_, _, cursor| {
        // SAFETY: the fake only looks up the address.
        unsafe { sys::nd_agent_series_trim(cursor, 0, 1) };
    });
    assert_eq!(found, ["nd_agent_series_trim needs a reader for span 0"]);
}

#[test]
fn the_fake_refuses_to_add_a_slot_that_is_not_held() {
    let found = faults(|_, _, cursor| {
        let stop = Stop::never();
        let poll = stop.as_poll();
        let mut counter = sys::SeriesCounter {
            value: 0.0,
            started: true,
        };
        let (mut value, mut error) = (0.0, MaybeUninit::uninit());
        let (mut page, mut slot) = (MaybeUninit::uninit(), MaybeUninit::uninit());
        // SAFETY: the cursor is open, and all others are places to write to.
        unsafe {
            let at = error.as_mut_ptr();
            assert!(sys::nd_agent_series_reader_open(cursor, 0, &poll, at));
            let next = sys::nd_agent_series_next_page(cursor, 0, 1, &poll, page.as_mut_ptr(), at);
            assert_eq!(sys::SeriesNext::known(next), Some(sys::SeriesNext::Page));
            let none = std::ptr::null_mut();
            sys::nd_agent_series_slot(cursor, 0, 0, none, &poll, slot.as_mut_ptr(), at);
            // Any other call in between gives the slot up.
            sys::nd_agent_series_trim(cursor, 0, 1);
            sys::nd_agent_series_take(cursor, &mut counter, &poll, &mut value, at);
        }
    });
    assert_eq!(
        found,
        ["nd_agent_series_take needs a slot that the cursor holds"]
    );
}

/// All that a request does with a metric. An error ends it.
fn whole_way(fake: &Fake) -> Result<Vec<(i64, Option<f64>)>, String> {
    let stop = Stop::never();
    let host = fake.agent().host(b"host").unwrap();
    let host = host.open().map_err(|error| format!("{error:?}"))?;
    let context = host.context(b"context").unwrap();
    let chart = context.instances().next().unwrap();
    chart.read(&stop).map_err(|error| format!("{error:?}"))?;

    let failed = |cursor: &Cursor| format!("{:?}", cursor.error().expect("why it failed"));
    let series = Series::open(&host, Uuid(UUID), &request(1, 20, true), &stop);
    let series = series
        .map_err(|error| format!("{error:?}"))?
        .ok_or("no data")?;
    let mut cursor = series.cursor(&ReadGroup::new(fake.agent()), options(1, 20));
    let mut samples = Vec::new();
    loop {
        match cursor.next(20_000, &stop) {
            Ok(Next::Sample(sample)) => samples.push((sample.time_ms / 1000, sample.value)),
            Ok(_) => break,
            Err(_) => return Err(failed(&cursor)),
        }
    }
    cursor.replay(1000, &stop).map_err(|_| failed(&cursor))?;
    loop {
        match cursor.replay_next(20_000, &stop) {
            Ok(Next::Sample(sample)) => samples.push((sample.time_ms / 1000, sample.value)),
            Ok(_) => return Ok(samples),
            Err(_) => return Err(failed(&cursor)),
        }
    }
}

#[test]
fn a_number_that_an_enum_does_not_list_is_a_failure() {
    let start = |bad| {
        let fake = Fake::start();
        let mut last = page(9, 1, None, &[4.0; 6]);
        last.slots[5].bad = bad;
        let pages = vec![page(1, 1, None, &[1.0, 2.0, 3.0]), last];
        metric(&fake, true).set_pages(0, pages);
        fake
    };
    let whole = whole_way(&start(false)).unwrap();
    assert!(whole.len() > 10);
    for bad in [false, true] {
        let mut failures = std::collections::BTreeSet::new();
        for count in 0.. {
            let fake = start(bad);
            fake.give_unknown_after(count);
            let result = whole_way(&fake);
            let given = fake.has_given_unknown();
            // What came with the number is not given back.
            fake.finish();
            if !given {
                assert_eq!(result.is_err(), bad);
                assert!(count > 10);
                break;
            }
            failures.insert(result.expect_err("the number is not known"));
        }
        let unknown = format!("{:?}", ReadError::UNKNOWN);
        assert!(failures.contains("LoadFailed") && failures.contains("Failed"));
        assert!(failures.contains(&unknown), "{failures:?}");
    }
}

// ---- random calls against a reference that is slow and plain

struct Random(u64);

impl Random {
    fn below(&mut self, limit: u64) -> u64 {
        self.0 ^= self.0 << 13;
        self.0 ^= self.0 >> 7;
        self.0 ^= self.0 << 17;
        (self.0 >> 11) % limit
    }

    fn within(&mut self, first: i64, last: i64) -> i64 {
        first + self.below((last - first + 1) as u64) as i64
    }

    fn one_in(&mut self, n: u64) -> bool {
        self.below(n) == 0
    }
}

/// Pages of one tier in a part of the seconds 1 to 900.
fn random_pages(random: &mut Random, tier: usize, counter: bool, bad: bool) -> Vec<StoredPage> {
    let cadence = [1, 10, 60][tier];
    let cadence = if tier == 0 && random.one_in(5) {
        5
    } else {
        cadence
    };
    let step = i64::from(cadence);
    // Finer tiers keep the newer part.
    let mut time = random.within(1, [600, 300, 60][tier]);
    let end = random.within(time, 900);
    let mut pages = Vec::new();
    // An old format, and from some time on perhaps the new one.
    let changes = random.within(1, 1200);
    while time <= end {
        time += (step - time % step) % step;
        let native = counter && time > changes;
        let slots = (0..random.within(1, 40)).map(|_| {
            let count = if random.one_in(9) { 1 } else { cadence };
            let sum = random.within(-40, 200) as f64 / 4.0 * f64::from(count);
            StoredSlot {
                sum: (!random.one_in(8)).then_some(sum),
                count,
                reset: random.one_in(20),
                bad: bad && random.one_in(150),
            }
        });
        let page = StoredPage {
            first: time,
            cadence,
            start: native.then_some(time as f64),
            slots: slots.collect(),
        };
        time += page.slots.len() as i64 * step;
        pages.push(page);
        if random.one_in(4) {
            time += random.within(1, 4 * step);
        }
    }
    pages
}

#[derive(Clone, Copy, Debug)]
enum What {
    Slot(Option<f64>),
    /// Nothing is stored from the time of the entry to this second.
    Hole(i64),
    Bad,
}

#[derive(Clone, Copy, Debug)]
struct Entry {
    time: i64,
    what: What,
}

/// All that a cursor can give, in its order.
fn entries(
    tiers: &[Vec<StoredPage>],
    spans: &[SeriesSpan],
    request: &SeriesRequest,
    options: &CursorOptions,
) -> Vec<Entry> {
    let first = first_second(options.start_ms);
    let last = floor_seconds(options.end_ms.min(request.end_ms));
    // The counter is folded from the start of the series.
    let mut from = if request.counter { 0 } else { first };
    let mut counter = None;
    let mut entries = Vec::new();
    for (at, span) in spans.iter().enumerate() {
        let mut slots: Vec<(i64, &StoredPage, usize)> = Vec::new();
        let slots_of = |span: &SeriesSpan| {
            let pages = tiers[span.tier as usize].iter();
            pages.flat_map(|page| {
                let time = move |at: usize| page.first + at as i64 * i64::from(page.cadence);
                (0..page.slots.len()).map(move |at| (time(at), page, at))
            })
        };
        if let Some(coarse) = at.checked_sub(1).map(|at| &spans[at])
            && coarse.boundary > 0
        {
            let time = coarse.last + i64::from(coarse.boundary);
            let has_value = |(slot, page, at): &(i64, &StoredPage, usize)| {
                *slot == time && page.slots[*at].sum.is_some() && page.cadence == coarse.cadence
            };
            if let Some(slot) = slots_of(coarse).find(has_value)
                && from <= time
            {
                slots.push(slot);
                from = time + 1;
            }
        }
        let own = |slot: &(i64, &StoredPage, usize)| {
            from.max(span.first) <= slot.0 && slot.0 <= span.last
        };
        slots.extend(slots_of(span).filter(own));
        for (time, page, at) in slots {
            let slot = &page.slots[at];
            // The start of the counter is on its first page, and a bad slot hides it up to the next reset.
            let hides_start = request.counter && counter.is_none() && page.start.is_some() && {
                let mut before = page.slots[..at].iter().rev();
                before
                    .find(|slot| slot.bad || slot.reset)
                    .is_some_and(|slot| slot.bad)
            };
            let what = if slot.bad || hides_start {
                What::Bad
            } else if !request.counter {
                What::Slot(slot.sum.map(|sum| sum / f64::from(slot.count)))
            } else {
                let counter = counter.get_or_insert_with(|| fold(page, at, page.start, true));
                *counter = fold_slot(page, at, *counter, options.absolute || page.start.is_some());
                What::Slot(slot.sum.map(|_| *counter))
            };
            entries.push(Entry { time, what });
        }
        let mut covered = span.first;
        for page in &tiers[span.tier as usize] {
            let end = page.first - 1;
            let cadence = i64::from(page.cadence);
            let length = page.first - covered;
            if page.first <= span.last + i64::from(span.boundary) && length >= cadence {
                let time = (covered + length % cadence).max(first).max(from);
                if time <= end.min(span.last) {
                    let what = What::Hole(end.min(span.last));
                    entries.push(Entry { time, what });
                }
            }
            covered = covered.max(page.first + (page.slots.len() as i64 - 1) * cadence + 1);
        }
    }
    entries.sort_by_key(|entry| entry.time);
    entries.retain(|entry| {
        let failed_before = request.counter && matches!(entry.what, What::Bad);
        (first <= entry.time || failed_before) && entry.time <= last
    });
    if first > last {
        entries.clear();
    }
    entries
}

fn fold(page: &StoredPage, slots: usize, start: Option<f64>, absolute: bool) -> f64 {
    let Some(start) = start else { return 0.0 };
    (0..slots).fold(start, |counter, at| fold_slot(page, at, counter, absolute))
}

fn fold_slot(page: &StoredPage, at: usize, counter: f64, absolute: bool) -> f64 {
    let slot = &page.slots[at];
    let counter = if slot.reset { 0.0 } else { counter };
    let Some(sum) = slot.sum else { return counter };
    let sum = if absolute { sum.abs() } else { sum };
    counter + sum / f64::from(slot.count) * f64::from(page.cadence)
}

/// What a cursor must do, said with a list of all samples.
struct Reference {
    entries: Vec<Entry>,
    /// The number of entries that `next` has passed.
    passed: usize,
    from_ms: i64,
    to_ms: i64,
    end_ms: i64,
    /// The start of the replay, and the number of samples that it has given.
    replay: Option<(i64, usize)>,
    failed: bool,
}

type Answer = Result<Option<(i64, Option<f64>)>, CursorError>;

impl Reference {
    fn next(&mut self, until_ms: i64) -> Result<Next, CursorError> {
        if self.failed {
            return Err(CursorError::Read);
        }
        let Some(entry) = self.entries.get(self.passed) else {
            self.to_ms = self.end_ms;
            return Ok(Next::End);
        };
        let time_ms = entry.time * 1000;
        let value = match entry.what {
            What::Bad if time_ms < self.from_ms || time_ms <= until_ms => {
                self.failed = true;
                return Err(CursorError::Read);
            }
            _ if time_ms > until_ms => {
                self.to_ms = until_ms;
                return Ok(Next::Later);
            }
            What::Slot(value) => value,
            _ => None,
        };
        self.passed += 1;
        self.to_ms = time_ms;
        Ok(Next::Sample(Sample { time_ms, value }))
    }

    fn release(&mut self, from_ms: i64) -> Result<(), CursorError> {
        if self.failed {
            return Err(CursorError::Read);
        }
        if from_ms <= self.from_ms {
            return Ok(());
        }
        if from_ms > self.to_ms {
            while let Some(entry) = self.entries.get(self.passed)
                && entry.time * 1000 < from_ms
            {
                if let What::Bad = entry.what {
                    self.failed = true;
                    return Err(CursorError::Read);
                }
                self.passed += 1;
            }
            // `next` is behind the hole, so the window that is empty now does not have the rest of it.
            for entry in &mut self.entries[..self.passed] {
                if let What::Hole(end) = &mut entry.what {
                    *end = entry.time;
                }
            }
            self.to_ms = from_ms - 1;
        }
        self.from_ms = from_ms;
        self.replay = None;
        Ok(())
    }

    fn replay(&mut self, first_ms: i64) -> Result<(), CursorError> {
        if self.failed {
            return Err(CursorError::Read);
        }
        if first_ms < self.from_ms || first_ms > self.from_ms.max(self.to_ms) {
            return Err(CursorError::OutsideWindow);
        }
        // Behind the last read there is nothing, and a replay that starts there stays empty.
        let is_empty = first_ms > self.to_ms;
        self.replay = Some((if is_empty { i64::MAX } else { first_ms }, 0));
        Ok(())
    }

    fn replay_next(&mut self, until_ms: i64) -> Answer {
        if self.failed {
            return Err(CursorError::Read);
        }
        let Some((first_ms, given)) = self.replay else {
            return Err(CursorError::NoReplay);
        };
        let from = ceil_seconds(self.from_ms);
        let mut window = self.entries[..self.passed].iter().filter_map(|entry| {
            let (time, value) = match entry.what {
                What::Slot(value) => (entry.time, value),
                // The kept part of a hole is a hole.
                What::Hole(end) => (
                    Some(entry.time.max(from)).filter(|time| *time <= end)?,
                    None,
                ),
                What::Bad => unreachable!("the cursor has failed"),
            };
            let inside = first_ms <= time * 1000 && time * 1000 <= until_ms.min(self.to_ms);
            inside.then_some((time * 1000, value))
        });
        let found = window.nth(given);
        self.replay = Some((first_ms, given + usize::from(found.is_some())));
        Ok(found)
    }
}

fn answer(next: Result<Next, CursorError>) -> Answer {
    match next? {
        Next::Sample(sample) => Ok(Some((sample.time_ms, sample.value))),
        Next::End => Ok(None),
        Next::Later => panic!("a replay has no `Later`"),
    }
}

/// One case: random data, and random calls to some cursors of one series in one group.
fn random_case(seed: u64) {
    let fake = Fake::start();
    let mut random = Random(seed.wrapping_mul(0x9E37_79B9_7F4A_7C15) | 1);
    let (counter, bad) = (random.one_in(2), random.one_in(6));
    let metric = metric(&fake, counter);
    let mut tiers = vec![Vec::new(); 3];
    let only = random.below(6) as usize;
    for (tier, pages) in tiers.iter_mut().enumerate() {
        if only == tier || only > 2 {
            *pages = random_pages(&mut random, tier, counter, bad && only == tier);
        }
        metric.set_pages(tier, pages.clone());
    }
    let start = random.within(1, 700);
    let mut request = request(start, random.within(start, 900), counter);
    if random.one_in(3) {
        request.resolution = Some(Resolution {
            max_cadence_s: random.within(1, 100) as u32,
            last_ms: request.end_ms,
            fine_tail: random.one_in(2),
        });
    }
    let Some(series) = try_open(&fake, &request).unwrap() else {
        return;
    };
    let group = ReadGroup::new(fake.agent());
    let mut cursors: Vec<_> = (0..random.within(1, 3))
        .map(|_| {
            let start_ms = random.within(request.start_ms, request.end_ms);
            let options = CursorOptions {
                start_ms,
                end_ms: random.within(start_ms, request.end_ms),
                pin_window: random.one_in(2),
                absolute: random.one_in(3),
            };
            let reference = Reference {
                entries: entries(&tiers, series.spans(), &request, &options),
                passed: 0,
                from_ms: start_ms,
                to_ms: start_ms - 1,
                end_ms: options.end_ms,
                replay: None,
                failed: false,
            };
            (series.cursor(&group, options), reference, 0)
        })
        .collect();
    let stop = Stop::never();
    for call in 0..60 {
        let at = random.below(cursors.len() as u64) as usize;
        let (cursor, reference, replay_until) = &mut cursors[at];
        let case = format!("seed {seed}, call {call} for cursor {at}");
        let near = random.within(reference.from_ms - 2000, reference.to_ms + 30_000);
        let near = if random.one_in(2) {
            near / 1000 * 1000
        } else {
            near
        };
        let near = match random.below(12) {
            0 => reference.from_ms,
            1 => reference.from_ms + 1,
            2 => reference.to_ms,
            3 => reference.to_ms + 1,
            _ => near,
        };
        let until_ms = near.min(reference.end_ms);
        match random.below(8) {
            kind @ 0..4 => {
                // The engine asks up to the end for the first sample, and then goes on with nearer times.
                let until_ms = if random.one_in(3) {
                    reference.end_ms
                } else {
                    until_ms.max(reference.to_ms)
                };
                for _ in 0..random.within(1, 30) {
                    let next = if kind == 0 {
                        cursor.next_releasing(until_ms, &stop)
                    } else {
                        cursor.next(until_ms, &stop)
                    };
                    let expected = reference.next(until_ms);
                    let Ok(Next::Sample(sample)) = next else {
                        assert_eq!(next, expected, "{case}: next({until_ms})");
                        break;
                    };
                    assert_eq!(next, expected, "{case}: next({until_ms})");
                    if cursor.is_window_empty() {
                        assert_eq!(kind, 0, "{case}: `next` gives nothing up");
                        reference.release(sample.time_ms + 1).unwrap();
                    }
                }
            }
            4 => {
                let released = cursor.release(until_ms, &stop);
                assert_eq!(
                    released,
                    reference.release(until_ms),
                    "{case}: release({until_ms})"
                );
            }
            5 => {
                let replay = cursor.replay(near, &stop);
                assert_eq!(replay, reference.replay(near), "{case}: replay({near})");
                if replay.is_ok() {
                    *replay_until = near;
                }
            }
            _ => {
                *replay_until = until_ms.max(*replay_until);
                for _ in 0..random.within(1, 40) {
                    let next = answer(cursor.replay_next(*replay_until, &stop));
                    let expected = reference.replay_next(*replay_until);
                    assert_eq!(next, expected, "{case}: replay_next({replay_until})");
                    if !matches!(next, Ok(Some(_))) {
                        break;
                    }
                }
            }
        }
    }
}

#[test]
fn random_calls_are_as_in_the_reference() {
    for seed in 1..=5_000 {
        random_case(seed);
    }
}
