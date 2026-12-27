// SPDX-License-Identifier: GPL-3.0-or-later
//! The cases of the stored samples. `Step::AddSamples` describes the data. Below, a second is one of that data: second 1
//! is that of the first sample.
use super::{Step, can_evict, open as open_host, step};
use crate::{
    Agent, Cursor, CursorError, CursorOptions, CursorUsage, Next, ReadCause, ReadGroup, Resolution,
    Sample, Series, SeriesRequest, Stop,
};
use std::sync::atomic::{AtomicBool, Ordering};

/// The second 0 of the data.
pub(crate) const BASE: i64 = 1_700_002_800;
/// The number of samples in the metrics that are not made for one case.
pub(crate) const POINTS: i64 = 1028;
/// The number of slots on their pages.
pub(crate) const PAGE: i64 = 4;

fn ms(second: i64) -> i64 {
    (BASE + second) * 1000
}

/// The values of a metric.
#[derive(Clone, Copy, Eq, PartialEq)]
enum Shape {
    /// 2 more in each second.
    Rising,
    Falling,
    /// Starts again at the seconds 69 and 73, and has no value at 73.
    Restarts,
    Constant,
}

impl Shape {
    fn at(self, second: i64) -> Option<f64> {
        let value = match self {
            Self::Rising => 2 * second,
            Self::Falling => -2 * second,
            Self::Restarts if second == 73 => return None,
            Self::Restarts if second > 73 => 2 * (second - 73),
            Self::Restarts if second > 68 => 2 * (second - 68),
            Self::Restarts => 2 * second,
            Self::Constant => 2,
        };
        Some(value as f64)
    }
}

/// A series over the seconds `first` to `last` of a metric.
#[track_caller]
fn open(agent: Agent, name: &str, first: i64, last: i64) -> Series {
    open_tiers(agent, name, first, last, None, None).expect("there is data")
}

#[track_caller]
fn open_tiers(
    agent: Agent,
    name: &str,
    first: i64,
    last: i64,
    tier: Option<u32>,
    resolution: Option<Resolution>,
) -> Option<Series> {
    let host = open_host(agent);
    let context = host.context(b"cases.samples").expect("a context");
    let instance = context.instances().next().expect("an instance");
    let mut infos = instance.metrics().filter_map(|metric| metric.info());
    let info = infos.find(|info| info.name.as_bytes() == name.as_bytes());
    let info = info.expect("a metric");
    let request = SeriesRequest {
        start_ms: ms(first),
        end_ms: ms(last),
        counter: info.counter,
        tier,
        resolution,
    };
    let series = Series::open(&host, info.uuid, &request, &Stop::never());
    series.expect("the series opens")
}

/// A metric with what a case wants from its cursors.
struct Samples {
    series: Series,
    group: ReadGroup,
    shape: Shape,
    pin_window: bool,
    absolute: bool,
}

impl Samples {
    #[track_caller]
    fn new(agent: Agent, name: &str, shape: Shape) -> Self {
        step(Step::AddSamples);
        Self {
            series: open(agent, name, 1, POINTS),
            group: ReadGroup::new(agent),
            shape,
            pin_window: true,
            absolute: false,
        }
    }

    /// A cursor that begins at a second, or some milliseconds before it.
    fn cursor_before(&self, first: i64, early_ms: i64, last: i64) -> Reading {
        let options = CursorOptions {
            start_ms: ms(first) - early_ms,
            end_ms: ms(last),
            pin_window: self.pin_window,
            absolute: self.absolute,
        };
        Reading {
            cursor: self.series.cursor(&self.group, options),
            shape: self.shape,
        }
    }

    fn cursor(&self, first: i64) -> Reading {
        self.cursor_before(first, 0, POINTS)
    }
}

/// A cursor, and the values that it must give.
struct Reading {
    cursor: Cursor,
    shape: Shape,
}

impl Reading {
    #[track_caller]
    fn is(&self, next: Result<Next, CursorError>, second: i64) -> Sample {
        let Ok(Next::Sample(sample)) = next else {
            panic!("{next:?} at second {second}: {:?}", self.cursor.error());
        };
        let expected = (ms(second), self.shape.at(second));
        assert_eq!((sample.time_ms, sample.value), expected, "second {second}");
        sample
    }

    /// Reads the samples of these seconds.
    #[track_caller]
    fn read(&mut self, first: i64, last: i64) {
        for second in first..=last {
            let next = self.cursor.next(ms(last), &Stop::never());
            self.is(next, second);
        }
    }

    /// The same from the replay.
    #[track_caller]
    fn read_again(&mut self, first: i64, last: i64) {
        for second in first..=last {
            let next = self.cursor.replay_next(ms(last), &Stop::never());
            self.is(next, second);
        }
    }

    #[track_caller]
    fn replay_ends(&mut self, until_ms: i64) {
        let next = self.cursor.replay_next(until_ms, &Stop::never());
        assert_eq!(next, Ok(Next::End));
    }

    #[track_caller]
    fn replay(&mut self, first_ms: i64) {
        assert_eq!(self.cursor.replay(first_ms, &Stop::never()), Ok(()));
    }

    #[track_caller]
    fn release(&mut self, from_ms: i64) {
        assert_eq!(self.cursor.release(from_ms, &Stop::never()), Ok(()));
    }

    fn usage(&self) -> CursorUsage {
        self.cursor.usage()
    }
}

// ---- where a cursor starts

fn starts_anywhere(agent: Agent, name: &str) {
    let samples = Samples::new(agent, name, Shape::Rising);
    let mut all = samples.cursor(1);
    all.read(1, POINTS);
    assert_eq!(all.cursor.next(ms(POINTS), &Stop::never()), Ok(Next::End));
    for second in [1, POINTS / 2 + 1, 33, POINTS - 3, 17] {
        samples.cursor(second).read(second, second);
    }
}

pub(super) fn a_new_counter_is_read_from_anywhere(agent: Agent) {
    starts_anywhere(agent, "native");
}

pub(super) fn an_old_counter_is_read_from_anywhere(agent: Agent) {
    starts_anywhere(agent, "legacy");
}

pub(super) fn a_series_has_two_cursors(agent: Agent) {
    let samples = Samples::new(agent, "native", Shape::Rising);
    let mut first = samples.cursor(1);
    first.read(1, POINTS);
    let mut second = samples.cursor(1);
    second.read(1, POINTS);
}

pub(super) fn a_group_has_two_series(agent: Agent) {
    let mut samples = Samples::new(agent, "native", Shape::Rising);
    let mut first = samples.cursor(1);
    first.read(1, POINTS / 2);
    samples.series = open(agent, "legacy", 1, POINTS);
    let mut second = samples.cursor(1);
    second.read(1, POINTS);
    first.read(POINTS / 2 + 1, POINTS);
}

/// Each cursor is asked for more than it returns, so the others come before it has returned all that it could read.
fn takes_turns(agent: Agent, name: &str) {
    let samples = Samples::new(agent, name, Shape::Rising);
    let stop = Stop::never();
    let mut cursors = [(); 3].map(|()| samples.cursor(1));
    for cursor in &mut cursors {
        cursor.read(1, 3);
        cursor.replay(ms(1));
    }
    for second in 4..=POINTS {
        for cursor in &mut cursors {
            let next = cursor.cursor.replay_next(ms(POINTS), &stop);
            cursor.is(next, second - 3);
            let next = cursor.cursor.next(ms(POINTS), &stop);
            cursor.is(next, second);
        }
    }
    for cursor in &cursors {
        let (usage, points) = (cursor.usage(), POINTS as u64);
        assert_eq!((usage.points[0], usage.replayed), (points, points - 3));
        assert_eq!(usage.folds, 2 * points - 3);
    }
}

pub(super) fn cursors_of_a_new_counter_take_turns(agent: Agent) {
    takes_turns(agent, "native");
}

pub(super) fn cursors_of_an_old_counter_take_turns(agent: Agent) {
    takes_turns(agent, "legacy");
}

/// The engine asks for the first samples up to the end of the query, and then only up to each step.
fn asks_far_then_near(agent: Agent, name: &str) {
    let samples = Samples::new(agent, name, Shape::Rising);
    let stop = Stop::never();
    // The far time is asked for in the first call only, and up to the middle of what is read at once.
    for far in [1, 6] {
        let mut cursor = samples.cursor(1);
        for second in 1..=far {
            let next = cursor.cursor.next(ms(POINTS), &stop);
            cursor.is(next, second);
        }
        assert_eq!(cursor.cursor.next(ms(far), &stop), Ok(Next::Later));
        cursor.replay(ms(1));
        for second in 1..=far {
            let next = cursor.cursor.replay_next(ms(POINTS), &stop);
            cursor.is(next, second);
        }
        cursor.release(ms(far));
        cursor.read(far + 1, far + 3);
        cursor.read(far + 4, POINTS);
        assert_eq!(cursor.usage().points[0], POINTS as u64);
    }
}

pub(super) fn a_cursor_of_a_new_counter_is_asked_far_then_near(agent: Agent) {
    asks_far_then_near(agent, "native");
}

pub(super) fn a_cursor_of_an_old_counter_is_asked_far_then_near(agent: Agent) {
    asks_far_then_near(agent, "legacy");
}

/// The skipped part, with all that is in it, counts for the values after it.
fn skips(agent: Agent, name: &str, shape: Shape) {
    let samples = Samples::new(agent, name, shape);
    let target = POINTS / 2 + 1;
    let mut cursor = samples.cursor(1);
    cursor.read(1, POINTS / 8);
    cursor.release(ms(target));
    cursor.read(target, target + 1);
    let usage = cursor.usage();
    assert!(usage.folds >= target as u64 && usage.points[0] >= usage.folds);
}

pub(super) fn a_new_counter_goes_on_after_a_skip(agent: Agent) {
    skips(agent, "native", Shape::Rising);
}

pub(super) fn an_old_counter_goes_on_after_a_skip(agent: Agent) {
    skips(agent, "legacy", Shape::Rising);
}

pub(super) fn a_counter_that_restarts_goes_on_after_a_skip(agent: Agent) {
    skips(agent, "reset_gap", Shape::Restarts);
}

/// A later cursor counts from the start of its series.
fn starts_late(agent: Agent, name: &str, shape: Shape) {
    let samples = Samples::new(agent, name, shape);
    let second = POINTS / 2 + 1;
    let mut first = samples.cursor_before(second, 999, POINTS);
    first.read(second, second);
    let mut other = samples.cursor_before(second, 999, POINTS);
    other.read(second, second);
}

pub(super) fn a_late_cursor_of_a_new_counter(agent: Agent) {
    starts_late(agent, "native", Shape::Rising);
}

pub(super) fn a_late_cursor_of_an_old_counter(agent: Agent) {
    starts_late(agent, "legacy", Shape::Rising);
}

pub(super) fn a_late_cursor_of_a_counter_that_restarts(agent: Agent) {
    starts_late(agent, "reset_gap", Shape::Restarts);
}

pub(super) fn a_late_cursor_of_a_counter_in_both_formats(agent: Agent) {
    starts_late(agent, "mixed", Shape::Rising);
}

// ---- release

/// Releases to a second, and reads from there to the end of its page.
fn releases_to_each_place(samples: &Samples) {
    let restarts = samples.shape == Shape::Restarts;
    let (seconds, first_of_page): (&[i64], _) = if restarts {
        (&[2, 3, 4, 70, 71, 72, 74, 75, 76, 73, 69, 70], 73)
    } else {
        (&[2, 3, 4, 1, 2, 4, 17, 18, 19, 16], 17)
    };
    for &second in seconds {
        let mut cursor = samples.cursor(1);
        cursor.release(ms(second));
        if second == first_of_page {
            // The release does not read the sample at its time.
            cursor.replay(ms(second));
            cursor.replay_ends(ms(second) - 1);
            cursor.replay_ends(ms(second));
        }
        let page_end = (second + PAGE - 1) / PAGE * PAGE;
        cursor.read(second, page_end);
        if second == first_of_page {
            cursor.replay(ms(second));
            cursor.read_again(second, second);
        } else if second <= PAGE {
            assert_eq!(cursor.usage().folds, PAGE as u64, "second {second}");
        }
    }
}

pub(super) fn a_new_counter_is_released_to_each_place(agent: Agent) {
    releases_to_each_place(&Samples::new(agent, "native", Shape::Rising));
}

pub(super) fn an_old_counter_is_released_to_each_place(agent: Agent) {
    releases_to_each_place(&Samples::new(agent, "legacy", Shape::Rising));
}

pub(super) fn a_counter_that_goes_down_is_released_to_each_place(agent: Agent) {
    releases_to_each_place(&Samples::new(agent, "legacy_negative", Shape::Falling));
}

pub(super) fn a_counter_that_is_turned_up_is_released_to_each_place(agent: Agent) {
    let mut samples = Samples::new(agent, "legacy_negative", Shape::Rising);
    samples.absolute = true;
    releases_to_each_place(&samples);
}

pub(super) fn a_counter_in_both_formats_is_released_to_each_place(agent: Agent) {
    releases_to_each_place(&Samples::new(agent, "mixed", Shape::Rising));
}

pub(super) fn a_counter_that_restarts_is_released_to_each_place(agent: Agent) {
    releases_to_each_place(&Samples::new(agent, "reset_gap", Shape::Restarts));
}

pub(super) fn cursors_side_by_side_do_not_disturb_each_other(agent: Agent) {
    let samples = Samples::new(agent, "native", Shape::Rising);
    let mut before = samples.cursor(2);
    before.release(ms(2));
    before.read(2, 2);
    let mut first = samples.cursor(3);
    first.release(ms(3));
    let mut second = samples.cursor(3);
    second.release(ms(3));
    second.read(3, 4);
    first.read(3, 4);
    let folds = [&before, &first, &second].map(|cursor| cursor.usage().folds);
    assert_eq!(folds, [2, 4, 4]);
}

fn releases_after_a_replay(agent: Agent, from: i64, last: i64) {
    let samples = Samples::new(agent, "native", Shape::Rising);
    let mut cursor = samples.cursor(1);
    cursor.read(1, 6);
    cursor.replay(ms(1));
    cursor.read_again(1, 1);
    // What is given up already ends no replay.
    cursor.release(ms(1));
    cursor.release(ms(0));
    cursor.read_again(2, 6);
    cursor.replay_ends(ms(6));
    cursor.release(ms(from));
    cursor.read(from.max(7), last);
    cursor.replay(ms(from));
    cursor.read_again(from, last);
    cursor.replay_ends(ms(last));
    cursor.read(last + 1, last + 1);
}

pub(super) fn a_release_after_a_replay_goes_into_the_window(agent: Agent) {
    releases_after_a_replay(agent, 3, 6);
}

pub(super) fn a_release_after_a_replay_goes_to_the_next_page(agent: Agent) {
    releases_after_a_replay(agent, 7, 12);
}

/// The samples from the next one up to a second.
fn rest(reading: &mut Reading, last: i64) -> Vec<(i64, Option<f64>)> {
    let mut samples = Vec::new();
    while let Ok(Next::Sample(sample)) = reading.cursor.next(ms(last), &Stop::never()) {
        samples.push((sample.time_ms / 1000 - BASE, sample.value));
    }
    assert_eq!(reading.cursor.error(), None);
    samples
}

pub(super) fn a_finer_tier_without_the_end_of_a_coarse_slot_keeps_its_interval(agent: Agent) {
    let samples = Samples::new(agent, "seam", Shape::Rising);
    // The slot at 60 covers the seconds 51 to 60, but no page of the finer tier has the second 60.
    let expected = [
        (50, Some(50.0)),
        (52, Some(51.0)),
        (53, Some(52.0)),
        (54, Some(53.0)),
        (55, Some(54.0)),
        (56, None),
        (62, Some(55.0)),
        (63, Some(56.0)),
    ];
    assert_eq!(rest(&mut samples.cursor(45), 63), expected);
}

pub(super) fn two_releases_before_a_hole_lose_nothing(agent: Agent) {
    let samples = Samples::new(agent, "seam", Shape::Rising);
    let mut cursor = samples.cursor(45);
    rest(&mut cursor, 63);
    // The next sample is the start of the hole, at 64.
    for early in [100, 200] {
        cursor.release(ms(63) + early + 1);
    }
    let expected = [(64, None), (70, Some(57.0)), (71, Some(58.0))];
    assert_eq!(rest(&mut cursor, 71), expected);
}

fn gives_up_one_by_one(agent: Agent, pin_window: bool) {
    let mut samples = Samples::new(agent, "native", Shape::Rising);
    samples.pin_window = pin_window;
    let mut cursor = samples.cursor(1);
    for second in 1..=PAGE {
        cursor.read(second, second);
        if second == 3 {
            let refused = cursor.cursor.replay(ms(2), &Stop::never());
            assert_eq!(refused, Err(CursorError::OutsideWindow));
            cursor.replay(ms(2) + 1);
            cursor.read_again(3, 3);
        }
        cursor.release(ms(second) + 1);
        // The last release lets the page go, and does not open the next one.
        assert_eq!(can_evict(0), second == PAGE, "second {second}");
        assert_eq!(cursor.usage().pages[0], 1);
    }
    cursor.read(PAGE + 1, PAGE + 1);
}

pub(super) fn a_page_goes_with_its_last_sample(agent: Agent) {
    gives_up_one_by_one(agent, true);
}

pub(super) fn a_page_goes_with_its_last_sample_when_only_the_ends_are_kept(agent: Agent) {
    gives_up_one_by_one(agent, false);
}

fn gives_up_while_it_reads(agent: Agent, pin_window: bool) {
    let mut samples = Samples::new(agent, "reset_gap", Shape::Restarts);
    samples.pin_window = pin_window;
    let mut cursor = samples.cursor(1);
    let stop = Stop::never();
    for second in 1..=74 {
        // The empty slot is read on the way to the next sample.
        let until = if second == 73 { 74 } else { second };
        let next = cursor.cursor.next_releasing(ms(until), &stop);
        cursor.is(next, second);
        if second == 3 {
            assert!(cursor.cursor.is_window_empty());
            let refused = cursor.cursor.replay(ms(3), &stop);
            assert_eq!(refused, Err(CursorError::OutsideWindow));
            cursor.replay(ms(3) + 1);
            cursor.replay_ends(ms(4));
        }
        if second == 8 {
            // The last sample of a page stays, and its value comes from the counter at the sample before.
            assert!(!cursor.cursor.is_window_empty());
            cursor.replay(ms(7) + 1);
            cursor.read_again(8, 8);
        }
        if !cursor.cursor.is_window_empty() {
            cursor.release(ms(second) + 1);
        }
    }
}

pub(super) fn samples_are_given_up_while_they_are_read(agent: Agent) {
    gives_up_while_it_reads(agent, true);
}

pub(super) fn samples_are_given_up_while_only_the_ends_are_kept(agent: Agent) {
    gives_up_while_it_reads(agent, false);
}

// ---- failures

pub(super) fn a_stop_leaves_the_page_that_is_there(agent: Agent) {
    let samples = Samples::new(agent, "native", Shape::Rising);
    let mut cursor = samples.cursor(2);
    cursor.read(2, 2);
    let flag = AtomicBool::new(true);
    let stop = Stop::new(&flag, None);
    for second in 3..=PAGE {
        let released = cursor.cursor.release(ms(second - 1) + 1, &stop);
        assert_eq!(released, Ok(()));
        let next = cursor.cursor.next(ms(second), &stop);
        cursor.is(next, second);
    }
    assert_eq!(cursor.cursor.release(ms(PAGE) + 1, &stop), Ok(()));
    for _ in 0..2 {
        let next = cursor.cursor.next(ms(POINTS), &stop);
        assert_eq!(next, Err(CursorError::Read));
        let error = cursor.cursor.error().expect("the cursor failed");
        assert_eq!(error.cause, ReadCause::Cancelled);
        // Nobody asks the flag any more.
        flag.store(false, Ordering::Release);
    }
}

/// The metric has only the coarse slots at 10, 20 and 30, and a damaged one at 40.
fn reads_up_to_a_damaged_slot(agent: Agent, name: &str, folds: u64) {
    let samples = Samples::new(agent, name, Shape::Rising);
    let stop = Stop::never();
    let mut first = samples.cursor_before(20, 0, 20);
    first.release(ms(19));
    first.read(20, 20);
    assert_eq!(first.cursor.next(ms(20), &stop), Ok(Next::End));
    let mut second = samples.cursor(1);
    second.release(ms(30));
    let before = second.usage().folds;
    second.read(30, 30);
    for _ in 0..2 {
        let next = second.cursor.next(ms(POINTS), &stop);
        assert_eq!(next, Err(CursorError::Read));
        let error = second.cursor.error().expect("the cursor failed");
        assert_eq!(error.cause, ReadCause::Payload);
        assert_eq!(second.usage().folds - before, folds);
    }
}

pub(super) fn a_new_counter_ends_at_a_damaged_slot(agent: Agent) {
    reads_up_to_a_damaged_slot(agent, "partial_native", 1);
}

pub(super) fn an_old_counter_ends_at_a_damaged_slot(agent: Agent) {
    // The slot can be read, and then not be added.
    reads_up_to_a_damaged_slot(agent, "partial_legacy", 2);
}

// ---- cost

/// The number of samples in the metrics for the cost. They are on one page.
pub(crate) const COST_POINTS: i64 = 256;

/// Reads two samples at each place, and returns the points and the folds of all these cursors.
fn reads_pairs(samples: &Samples) -> (u64, u64) {
    let (mut points, mut folds) = (0, 0);
    for second in 1..COST_POINTS {
        let mut cursor = samples.cursor_before(second, 0, second + 1);
        cursor.read(second, second + 1);
        let next = cursor.cursor.next(ms(second + 1), &Stop::never());
        assert_eq!(next, Ok(Next::End));
        points += cursor.usage().points[0];
        folds += cursor.usage().folds;
    }
    (points, folds)
}

fn a_counter_costs(agent: Agent, name: &str) -> Samples {
    let samples = Samples::new(agent, name, Shape::Rising);
    // Each cursor counts from second 1, so together they read 2 + 3 + ... + 256 slots.
    let all = (COST_POINTS * (COST_POINTS + 1) / 2 - 1) as u64;
    assert_eq!(reads_pairs(&samples), (all, all));
    let mut cursor = samples.cursor_before(1, 0, COST_POINTS);
    cursor.read(1, 127);
    let next = cursor.cursor.next(ms(127) + 500, &Stop::never());
    assert_eq!(next, Ok(Next::Later));
    assert_eq!((cursor.usage().points[0], cursor.usage().folds), (127, 127));
    cursor.read(128, COST_POINTS);
    assert_eq!((cursor.usage().points[0], cursor.usage().folds), (256, 256));
    samples
}

pub(super) fn the_cost_of_a_new_counter(agent: Agent) {
    let mut samples = a_counter_costs(agent, "cost_native");
    // A series that starts later adds up what is before it on its first page, once.
    samples.series = open(agent, "cost_native", 127, 128);
    let mut cursor = samples.cursor_before(127, 0, 128);
    cursor.read(127, 128);
    let usage = cursor.usage();
    assert_eq!((usage.counter_prefix, usage.points[0]), (126, 2));
}

pub(super) fn the_cost_of_an_old_counter(agent: Agent) {
    a_counter_costs(agent, "cost_legacy");
}

pub(super) fn the_cost_of_a_gauge(agent: Agent) {
    let samples = Samples::new(agent, "cost_gauge", Shape::Constant);
    assert_eq!(reads_pairs(&samples), (510, 0));
    let mut cursor = samples.cursor_before(1, 0, COST_POINTS);
    cursor.read(1, 8);
    // The sample before the release was read, so nothing is read again.
    let replayed = cursor.usage().replayed;
    cursor.release(ms(7));
    assert_eq!(cursor.usage().replayed, replayed);
    cursor.replay(ms(7));
    cursor.read_again(7, 8);
}

// ---- the choice of the tier

/// The last second of tier 0 in the metrics with two tiers.
pub(crate) const TIERS_END: i64 = 85;

/// The seconds from `.0` to `.1`, with one sample in each `.2` seconds.
type Part = (i64, i64, i64);

/// All of tier 0.
const FINE: Part = (1, TIERS_END, 1);

/// Opens a gauge and a counter from a second on, and compares all samples. A sample of the coarse tier has the mean 3,
/// and one of the fine tier 1, so each sample shows its tier.
#[track_caller]
fn reads_tiers(
    agent: Agent,
    names: [&str; 2],
    first: i64,
    tier: Option<u32>,
    resolution: Option<Resolution>,
    parts: &[Part],
) {
    for (name, is_counter) in names.into_iter().zip([false, true]) {
        let series = open_tiers(agent, name, first, TIERS_END, tier, resolution);
        let series = series.expect("there is data");
        let options = CursorOptions {
            start_ms: ms(first),
            end_ms: ms(TIERS_END),
            pin_window: true,
            absolute: false,
        };
        let mut reading = Reading {
            cursor: series.cursor(&ReadGroup::new(agent), options),
            shape: Shape::Constant,
        };
        let (mut expected, mut points, mut sum) = (Vec::new(), [0; 2], 0);
        for &(first, last, step) in parts {
            let mean = if step == 1 { 1 } else { 3 };
            for second in (first..=last).step_by(step as usize) {
                sum += mean * step;
                let value = if is_counter { sum } else { mean };
                expected.push((second, Some(value as f64)));
                points[usize::from(step > 1)] += 1;
            }
        }
        assert_eq!(rest(&mut reading, TIERS_END), expected, "{name}");
        assert_eq!(reading.usage().points[..2], points, "{name}");
    }
}

fn at_most(max_cadence_s: u32, last: i64, fine_tail: bool) -> Option<Resolution> {
    Some(Resolution {
        max_cadence_s,
        last_ms: ms(last),
        fine_tail,
    })
}

const TWO_TIERS: [&str; 2] = ["tiers_gauge", "tiers_counter"];

pub(super) fn one_tier_can_be_asked_for(agent: Agent) {
    step(Step::AddSamples);
    reads_tiers(agent, TWO_TIERS, 1, Some(1), None, &[(30, 60, 10)]);
    reads_tiers(agent, TWO_TIERS, 1, Some(0), None, &[FINE]);
    for name in TWO_TIERS {
        assert!(open_tiers(agent, name, 1, TIERS_END, Some(2), None).is_none());
        // The coarse tier ends before.
        assert!(open_tiers(agent, name, 61, TIERS_END, Some(1), None).is_none());
    }
}

pub(super) fn a_coarse_tier_is_chosen_when_it_is_fine_enough(agent: Agent) {
    step(Step::AddSamples);
    let coarse = (30, 60, 10);
    // The first coarse slot begins after second 20, and the fine tier has what is before.
    let chosen = [(1, 20, 1), coarse];
    reads_tiers(agent, TWO_TIERS, 1, None, at_most(10, 80, false), &chosen);
    reads_tiers(agent, TWO_TIERS, 1, None, at_most(9, 80, false), &[FINE]);
    let chosen = [(19, 20, 1), coarse];
    reads_tiers(agent, TWO_TIERS, 19, None, at_most(10, 80, false), &chosen);
    reads_tiers(
        agent,
        TWO_TIERS,
        20,
        None,
        at_most(10, 80, false),
        &[coarse],
    );
}

pub(super) fn a_coarse_tier_is_chosen_until_it_is_too_old(agent: Agent) {
    step(Step::AddSamples);
    let chosen = [(1, 20, 1), (30, 60, 10)];
    // The slot at 70 can be late until second 80, and not any more after it.
    reads_tiers(agent, TWO_TIERS, 1, None, at_most(10, 80, false), &chosen);
    reads_tiers(agent, TWO_TIERS, 1, None, at_most(10, 81, false), &[FINE]);
}

pub(super) fn a_fine_tier_serves_the_end_of_a_coarse_one(agent: Agent) {
    step(Step::AddSamples);
    let chosen = [(1, 20, 1), (30, 60, 10), (61, 75, 1)];
    reads_tiers(agent, TWO_TIERS, 1, None, at_most(10, 75, true), &chosen);
    // Nothing comes after the coarse slots when their tier goes on beyond the last sample that is needed.
    let chosen = [(1, 20, 1), (30, 50, 10)];
    reads_tiers(agent, TWO_TIERS, 1, None, at_most(10, 55, true), &chosen);
}

pub(super) fn a_coarse_tier_with_another_cadence_before_is_not_chosen(agent: Agent) {
    step(Step::AddSamples);
    let names = ["changed_gauge", "changed_counter"];
    for fine_tail in [false, true] {
        let resolution = at_most(10, 60, fine_tail);
        reads_tiers(agent, names, 1, None, resolution, &[FINE]);
        // The older page does not matter for a later start.
        reads_tiers(agent, names, 45, None, resolution, &[(50, 60, 10)]);
    }
}

// ---- the pages of a window

fn holds(agent: Agent, pin_window: bool, evicted: &[u32]) {
    let mut samples = Samples::new(agent, "native", Shape::Rising);
    samples.pin_window = pin_window;
    let mut cursor = samples.cursor(1);
    cursor.read(1, 5 * PAGE);
    let found: Vec<_> = (0..5).filter(|page| can_evict(*page)).collect();
    assert_eq!(found, evicted);
    // A page that is gone is read again.
    cursor.replay(ms(1));
    cursor.read_again(1, 5 * PAGE);
}

pub(super) fn a_window_holds_its_pages(agent: Agent) {
    holds(agent, true, &[]);
}

pub(super) fn a_window_holds_the_pages_of_its_ends(agent: Agent) {
    holds(agent, false, &[1, 2, 3]);
}

// ---- replays and runs over the parts of a series

/// The seconds in the metrics `empty_...` that have no value.
pub(crate) fn is_empty(second: i64) -> bool {
    second % 37 == 0 || second == 41 || second == 120
}

/// The seconds where their counters start again, in the new and in the old format.
pub(crate) fn starts_again(second: i64, is_new: bool) -> bool {
    second == 90 || is_new && matches!(second, 41 | 120)
}

type Values = Vec<(i64, Option<f64>)>;

/// A cursor over the seconds 1 to `last`.
fn whole(series: &Series, group: &ReadGroup, last: i64, pin_window: bool) -> Cursor {
    let options = CursorOptions {
        start_ms: ms(1),
        end_ms: ms(last),
        pin_window,
        absolute: false,
    };
    series.cursor(group, options)
}

/// The next sample of a cursor. Two that are not a number are equal.
#[track_caller]
fn one(next: Result<Next, CursorError>) -> Option<(i64, Option<u64>)> {
    match next.expect("the cursor goes on") {
        Next::Sample(Sample { time_ms, value }) => Some((time_ms, value.map(bits))),
        Next::Later | Next::End => None,
    }
}

fn bits(value: f64) -> u64 {
    if value.is_nan() { f64::NAN } else { value }.to_bits()
}

/// Reads all samples, and then again from some places, before and after a release.
#[track_caller]
fn reads_again(agent: Agent, name: &str, expected: &Values, firsts: &[i64]) {
    let last = expected[expected.len() - 1].0;
    let (series, stop) = (open(agent, name, 1, last), Stop::never());
    for pin_window in [true, false] {
        let mut cursor = whole(&series, &ReadGroup::new(agent), last, pin_window);
        for &(second, value) in expected {
            let sample = Some((ms(second), value.map(bits)));
            assert_eq!(one(cursor.next(ms(last), &stop)), sample, "{name}");
        }
        for release in [false, true] {
            for &first in firsts {
                if release {
                    cursor.release(ms(first), &stop).expect("a release");
                }
                cursor.replay(ms(first), &stop).expect("a replay");
                for &(second, value) in expected.iter().filter(|(second, _)| *second >= first) {
                    let found = one(cursor.replay_next(ms(last), &stop));
                    let sample = Some((ms(second), value.map(bits)));
                    assert_eq!(
                        found, sample,
                        "{name} from {first}, pin_window {pin_window}"
                    );
                }
                assert_eq!(cursor.replay_next(ms(last), &stop), Ok(Next::End));
            }
        }
    }
}

pub(super) fn a_replay_goes_on_after_a_hole(agent: Agent) {
    let samples = Samples::new(agent, "seam", Shape::Rising);
    let stop = Stop::never();
    for pin_window in [true, false] {
        let options = CursorOptions {
            start_ms: ms(52),
            end_ms: ms(71),
            pin_window,
            absolute: false,
        };
        let mut cursor = samples.series.cursor(&samples.group, options);
        // The second 56 stands for a hole. One more call of `next` would read the page after it, and then the replay
        // would not come to the end of what was read.
        for second in 52..=56 {
            let sample = one(cursor.next(ms(56), &stop));
            assert_eq!(sample.map(|(time, _)| time), Some(ms(second)));
        }
        cursor.replay(ms(55), &stop).expect("a replay");
        for second in [55, 56] {
            let sample = one(cursor.replay_next(ms(56), &stop));
            assert_eq!(sample.map(|(time, _)| time), Some(ms(second)));
        }
        for seconds in [[62, 63], [64, 70]] {
            let until = ms(seconds[1]);
            let read = seconds.map(|_| one(cursor.next(until, &stop)));
            assert_eq!(
                read.map(|sample| sample.map(|(time, _)| time)),
                seconds.map(|second| Some(ms(second)))
            );
            let again = seconds.map(|_| one(cursor.replay_next(until, &stop)));
            assert_eq!(again, read, "pin_window {pin_window}");
        }
    }
}

/// The sums of `empty_native` or `empty_legacy`, by the second.
fn sums_with_empty_slots(is_new: bool) -> Vec<Option<u64>> {
    let mut sum = 0;
    let sums = (1..=COST_POINTS).map(|second| {
        if starts_again(second, is_new) {
            sum = 0;
        }
        if is_empty(second) {
            return None;
        }
        sum += 1 + second % 5;
        Some(bits(sum as f64))
    });
    [None].into_iter().chain(sums).collect()
}

/// Rust takes the sum after a run for a slot without a value, so such a slot has to be the last one of its run.
pub(super) fn an_empty_slot_ends_what_is_read_at_once(agent: Agent) {
    step(Step::AddSamples);
    let stop = Stop::never();
    for (name, is_new) in [("empty_native", true), ("empty_legacy", false)] {
        let (series, group) = (open(agent, name, 1, COST_POINTS), ReadGroup::new(agent));
        let sums = sums_with_empty_slots(is_new);
        // The slot at 37 comes inside of what is read at once, and as the first one.
        for (first, replays) in [(30, false), (37, false), (30, true), (37, true)] {
            let mut cursor = whole(&series, &group, COST_POINTS, true);
            let mut other = whole(&series, &group, COST_POINTS, true);
            let before = if replays { 60 } else { first - 1 };
            while one(cursor.next(ms(before), &stop)).is_some() {}
            if replays {
                cursor.replay(ms(first), &stop).expect("a replay");
            }
            for second in first..=60 {
                let next = if replays {
                    cursor.replay_next(ms(60), &stop)
                } else {
                    cursor.next(ms(COST_POINTS), &stop)
                };
                let expected = Some((ms(second), sums[second as usize]));
                assert_eq!(one(next), expected, "{name} from {first}, {replays}");
                if second == 37 {
                    // What the first cursor has read ahead is lost, and it goes on from its own counter. The first
                    // sample of a cursor is read alone, so only the second one does this.
                    for _ in 0..2 {
                        one(other.next(ms(COST_POINTS), &stop));
                    }
                }
            }
        }
    }
}

pub(super) fn a_replay_goes_over_the_end_of_a_coarse_slot(agent: Agent) {
    step(Step::AddSamples);
    // The slot at 60 has its complete interval, and the fine tier goes on after it.
    let coarse = (10..=60).step_by(10).map(|second| (second, 2 * second));
    let fine = (61..=90).map(|second| (second, 120 + 3 * (second - 60)));
    let expected = coarse.chain(fine);
    let expected = expected.map(|(second, sum)| (second, Some(sum as f64)));
    let expected = expected.collect();
    for name in ["boundary_native", "boundary_legacy"] {
        reads_again(agent, name, &expected, &[1, 45, 55, 60, 61, 70]);
    }
}

pub(super) fn a_counter_goes_over_three_tiers(agent: Agent) {
    step(Step::AddSamples);
    // The slot at 110 is the last one of tier 1, and tier 0 has its end. The counter falls after tier 2.
    let seconds = [30, 60].into_iter().chain((70..=110).step_by(10));
    let expected = seconds.chain(111..=130).map(|second| {
        let sum = if second > 60 { 120 - second } else { second };
        (second, Some(sum as f64))
    });
    let expected = expected.collect();
    reads_again(agent, "three_tiers", &expected, &[1, 65, 95, 105, 111]);
}

pub(super) fn a_sum_of_no_samples_is_not_an_empty_slot(agent: Agent) {
    step(Step::AddSamples);
    let expected = (10..=400).step_by(10).map(|second| match second {
        _ if second % 110 == 0 => (second, None),
        _ if second % 70 == 0 => (second, Some(f64::NAN)),
        _ => (second, Some((second / 10) as f64)),
    });
    let expected = expected.collect();
    reads_again(agent, "mean_gauge", &expected, &[1, 65, 70, 105, 110]);
}

/// A generator that gives the same numbers in each run.
struct Random(u64);

impl Random {
    fn below(&mut self, limit: usize) -> usize {
        self.0 ^= self.0 << 13;
        self.0 ^= self.0 >> 7;
        self.0 ^= self.0 << 17;
        (self.0 >> 16) as usize % limit
    }
}

/// All samples of a series, read second by second, so that nothing is read ahead.
struct Plain {
    name: &'static str,
    series: Series,
    absolute: bool,
    last: i64,
    samples: Vec<(i64, Option<u64>)>,
}

/// A cursor over a part of them, and what it has to do.
struct Walk<'a> {
    name: &'static str,
    samples: &'a [(i64, Option<u64>)],
    cursor: Cursor,
    /// The number of samples that were returned.
    read: usize,
    /// The window goes from here ...
    from_ms: i64,
    /// ... to here, and `next` must not be asked for less.
    to_ms: i64,
    end_ms: i64,
    /// The next sample of the replay, and the time up to which it was asked.
    replay: Option<(usize, i64)>,
}

impl<'a> Walk<'a> {
    fn new(random: &mut Random, plain: &'a Plain, group: &ReadGroup) -> Self {
        let all = &plain.samples;
        let first = random.below(2) * random.below(all.len());
        let end = all.len() - random.below(2) * random.below(all.len() - first);
        let samples = &all[first..end];
        let options = CursorOptions {
            start_ms: if first == 0 { ms(1) } else { samples[0].0 },
            end_ms: if end == all.len() {
                ms(plain.last)
            } else {
                all[end - 1].0
            },
            pin_window: random.below(2) == 0,
            absolute: plain.absolute,
        };
        Self {
            name: plain.name,
            samples,
            cursor: plain.series.cursor(group, options),
            read: 0,
            from_ms: options.start_ms,
            to_ms: options.start_ms - 1,
            end_ms: options.end_ms,
            replay: None,
        }
    }

    /// The time of one of the next samples from `at` on, or half a second after it.
    fn until(&self, random: &mut Random, at: usize, count: usize) -> i64 {
        let at = (at + random.below(40)).min(count - 1);
        self.samples[at].0 + [0, 500][random.below(2)]
    }

    fn call(&mut self, random: &mut Random, case: &str) {
        let stop = Stop::never();
        match random.below(10) {
            kind @ 0..4 => {
                let until = self.until(random, self.read, self.samples.len());
                let until = until.max(self.to_ms);
                for _ in 0..=random.below(30) {
                    let next = if kind == 0 {
                        self.cursor.next_releasing(until, &stop)
                    } else {
                        self.cursor.next(until, &stop)
                    };
                    let expected = self.samples.get(self.read).copied();
                    let expected = expected.filter(|sample| sample.0 <= until);
                    assert_eq!(one(next), expected, "{case}: next({until})");
                    let Some((time_ms, _)) = expected else {
                        let ended = next == Ok(Next::End);
                        self.to_ms = if ended { self.end_ms } else { until };
                        break;
                    };
                    self.to_ms = time_ms;
                    self.read += 1;
                    if self.cursor.is_window_empty() {
                        self.from_ms = time_ms + 1;
                        self.replay = None;
                    }
                }
            }
            4 | 5 if self.read > 0 => {
                let at = self.read - 1 - random.below(self.read.min(40));
                let from_ms = self.samples[at].0 + random.below(2) as i64;
                assert_eq!(self.cursor.release(from_ms, &stop), Ok(()), "{case}");
                if from_ms > self.from_ms {
                    self.from_ms = from_ms;
                    self.replay = None;
                }
            }
            6 | 7 if self.read > 0 => {
                let at = self.read - 1 - random.below(self.read.min(60));
                let first_ms = self.samples[at].0;
                if first_ms >= self.from_ms {
                    assert_eq!(self.cursor.replay(first_ms, &stop), Ok(()), "{case}");
                    self.replay = Some((at, i64::MIN));
                }
            }
            _ => {
                let Some((mut at, asked)) = self.replay else {
                    return;
                };
                let until = self.until(random, at, self.read).max(asked);
                for _ in 0..=random.below(40) {
                    let expected = self.samples[..self.read].get(at).copied();
                    let expected = expected.filter(|sample| sample.0 <= until);
                    let next = self.cursor.replay_next(until, &stop);
                    assert_eq!(one(next), expected, "{case}: replay_next({until})");
                    if expected.is_none() {
                        break;
                    }
                    at += 1;
                }
                self.replay = Some((at, until));
            }
        }
    }
}

pub(super) fn random_calls_agree_with_one_plain_read(agent: Agent) {
    step(Step::AddSamples);
    let stop = Stop::never();
    let mut plains = Vec::new();
    for (name, last) in [
        ("native", 200),
        ("legacy", 200),
        ("legacy_negative", 100),
        ("mixed", 100),
        ("reset_gap", 200),
        ("seam", 71),
        ("cost_native", COST_POINTS),
        ("cost_legacy", COST_POINTS),
        ("cost_gauge", COST_POINTS),
        ("tiers_gauge", TIERS_END),
        ("tiers_counter", TIERS_END),
        ("empty_gauge", COST_POINTS),
        ("empty_native", COST_POINTS),
        ("empty_legacy", COST_POINTS),
        ("boundary_native", 90),
        ("boundary_legacy", 90),
        ("three_tiers", 130),
        ("mean_gauge", 400),
        ("holes_gauge", 200),
    ] {
        let resolution = TWO_TIERS.contains(&name).then(|| at_most(10, 75, true));
        let series = open_tiers(agent, name, 1, last, None, resolution.flatten());
        let series = series.expect("there is data");
        for absolute in [false, true] {
            let options = CursorOptions {
                start_ms: ms(1),
                end_ms: ms(last),
                pin_window: true,
                absolute,
            };
            let mut cursor = series.cursor(&ReadGroup::new(agent), options);
            let (mut samples, mut second) = (Vec::new(), 1);
            loop {
                match cursor.next(ms(second), &stop) {
                    Ok(Next::Later) => second += 1,
                    Ok(Next::End) => break,
                    next => samples.extend(one(next)),
                }
            }
            let series = series.clone();
            plains.push(Plain {
                name,
                series,
                absolute,
                last,
                samples,
            });
        }
    }
    for seed in 1..=3000 {
        let mut random = Random(u64::wrapping_mul(seed, 0x9E37_79B9_7F4A_7C15));
        let group = ReadGroup::new(agent);
        let count = 1 + random.below(3);
        let mut walks: Vec<_> = (0..count)
            .map(|_| {
                let plain = &plains[random.below(plains.len())];
                Walk::new(&mut random, plain, &group)
            })
            .collect();
        for call in 0..80 {
            let walk = &mut walks[random.below(count)];
            let case = format!("seed {seed}, call {call}, {}", walk.name);
            walk.call(&mut random, &case);
        }
    }
}
