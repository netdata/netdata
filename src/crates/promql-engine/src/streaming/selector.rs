// SPDX-License-Identifier: GPL-3.0-or-later
//! Instant selection on a prepared clock over one chronological series.
use super::{SeriesReader, SeriesSource, open_cursor};
use crate::{
    accounting::{MemoryKind, QueryAccounting},
    execution::ExecutionError,
    result::OwnedValue,
    statistics::{self, ValueParts},
    storage::{Control, Series, StorageError, TimeBounds},
    value::SampleRef,
};

#[derive(Clone, Copy)]
pub(crate) struct SelectorSchedule {
    pub(crate) start_ms: i64,
    pub(crate) end_ms: i64,
    pub(crate) step_ms: i64,
    pub(crate) lookback_ms: i64,
}

#[derive(Clone, Copy)]
pub(crate) enum SelectorProjection {
    Value,
    Timestamps,
}

/// Emit each present tick with its source timestamps and logical sample weight.
pub(crate) fn scan_series<S: Series>(
    series: &S,
    bounds: TimeBounds,
    schedule: SelectorSchedule,
    projection: SelectorProjection,
    control: &Control,
    account: &QueryAccounting,
    emit: impl FnMut(i64, SampleRef<'_>, u64) -> Result<(), ExecutionError>,
) -> Result<(), ExecutionError> {
    scan_reader(
        bounds,
        schedule,
        projection,
        control,
        account,
        || open_cursor(series, bounds, control, account),
        emit,
    )
}

/// Consume stored or computed samples with the same clock and selection state.
pub(super) fn scan_reader<'a, S: SeriesSource>(
    bounds: TimeBounds,
    schedule: SelectorSchedule,
    projection: SelectorProjection,
    control: &Control,
    account: &'a QueryAccounting,
    open: impl FnOnce() -> Result<SeriesReader<'a, S>, StorageError>,
    mut emit: impl FnMut(i64, SampleRef<'_>, u64) -> Result<(), ExecutionError>,
) -> Result<(), ExecutionError> {
    let mut state = State::new(schedule, projection)?;
    let last = schedule.end_ms.min(bounds.end_ms);
    if last < bounds.start_ms {
        return Ok(());
    }
    let _observation = control.observe(account);
    let mut reader = open()?;
    reader.consume_to_endpoint(last, control, |sample, interval_ms| {
        state.receive(sample, interval_ms, control, account, &mut emit)
    })?;
    drop(reader);
    // The pending ticks depend on successful examination of the endpoint.
    state.finish(None, control, account, &mut emit)?;
    control.check()?;
    Ok(())
}

/// Direct clock functions visit each stored series at a tick before advancing the query clock.
pub(crate) struct ClockMember<'a, S: SeriesSource> {
    reader: SeriesReader<'a, S>,
    state: State,
    next_sample_ms: Option<i64>,
    exhausted: bool,
}

pub(crate) fn open_clock_member<'a, S: Series>(
    series: &'a S,
    bounds: TimeBounds,
    schedule: SelectorSchedule,
    control: &Control,
    account: &'a QueryAccounting,
) -> Result<ClockMember<'a, impl SeriesSource + 'a>, ExecutionError> {
    let state = State::new(schedule, SelectorProjection::Timestamps)?;
    Ok(ClockMember {
        reader: open_cursor(series, bounds, control, account)?,
        state,
        next_sample_ms: None,
        exhausted: false,
    })
}

impl<S: SeriesSource> ClockMember<'_, S> {
    pub(crate) fn visit(
        &mut self,
        tick: i64,
        control: &Control,
        mut emit: impl FnMut(i64, SampleRef<'_>, u64) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        let account = self.reader.account;
        let _observation = control.observe(account);
        control.check()?;
        self.state.next_tick = Some(tick);
        let bounds = self.reader.bounds;
        if tick >= bounds.start_ms
            && !self.exhausted
            && self.next_sample_ms.is_none_or(|next| tick >= next)
        {
            let through = tick.min(bounds.end_ms);
            let endpoint =
                self.reader
                    .advance_to_endpoint(through, control, |sample, interval_ms| {
                        self.state.replace(sample, interval_ms, control, account)
                    })?;
            self.next_sample_ms = endpoint.next_sample_ms;
            self.exhausted = endpoint.exhausted;
            self.reader.release_through(through, control)?;
        }
        self.state.emit_tick(tick, control, account, &mut emit)
    }
}

struct Candidate {
    time_ms: i64,
    start_time_ms: i64,
    lookback_ms: i64,
    value: ValueParts,
    units: u64,
    used: bool,
}

struct State {
    schedule: SelectorSchedule,
    projection: SelectorProjection,
    next_tick: Option<i64>,
    latest: Option<Candidate>,
}

fn within_lookback(time_ms: i64, tick: i64, lookback_ms: i64) -> bool {
    tick == time_ms
        || tick
            .checked_sub(time_ms)
            .is_some_and(|age| age > 0 && age < lookback_ms)
}

impl State {
    fn new(
        schedule: SelectorSchedule,
        projection: SelectorProjection,
    ) -> Result<Self, ExecutionError> {
        if schedule.start_ms > schedule.end_ms || schedule.step_ms <= 0 || schedule.lookback_ms < 0
        {
            return Err(StorageError::Invalid("invalid selector schedule").into());
        }
        Ok(Self {
            schedule,
            projection,
            next_tick: Some(schedule.start_ms),
            latest: None,
        })
    }

    fn receive(
        &mut self,
        sample: SampleRef<'_>,
        interval_ms: i64,
        control: &Control,
        account: &QueryAccounting,
        emit: &mut impl FnMut(i64, SampleRef<'_>, u64) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        self.finish(Some(sample.time_ms), control, account, emit)?;
        self.replace(sample, interval_ms, control, account)
    }

    fn replace(
        &mut self,
        sample: SampleRef<'_>,
        interval_ms: i64,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        // Every newer sample supersedes the older one, even if stale or too old for the next tick.
        self.latest = None;
        let lookback_ms = self.schedule.lookback_ms.max(interval_ms);
        if sample.value.is_stale()
            || !self
                .next_tick
                .is_some_and(|tick| within_lookback(sample.time_ms, tick, lookback_ms))
        {
            return Ok(());
        }
        let (value, units) = match self.projection {
            SelectorProjection::Value => (
                OwnedValue::from_sample_checked(
                    sample.value,
                    control,
                    account,
                    MemoryKind::Workspace,
                )?,
                statistics::weight(sample.value),
            ),
            // A direct timestamp selector consumes one sample and never inspects its buckets.
            SelectorProjection::Timestamps => (OwnedValue::Float(0.0), 1),
        };
        self.latest = Some(Candidate {
            time_ms: sample.time_ms,
            start_time_ms: sample.start_time_ms,
            lookback_ms,
            value: ValueParts::new(value, account),
            units,
            used: false,
        });
        Ok(())
    }

    fn finish(
        &mut self,
        before: Option<i64>,
        control: &Control,
        account: &QueryAccounting,
        emit: &mut impl FnMut(i64, SampleRef<'_>, u64) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        while let Some(tick) = self
            .next_tick
            .filter(|&tick| before.is_none_or(|t| tick < t))
        {
            self.emit_tick(tick, control, account, emit)?;
            self.next_tick = tick
                .checked_add(self.schedule.step_ms)
                .filter(|&t| t <= self.schedule.end_ms);
        }
        Ok(())
    }

    fn emit_tick(
        &mut self,
        tick: i64,
        control: &Control,
        account: &QueryAccounting,
        emit: &mut impl FnMut(i64, SampleRef<'_>, u64) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        control.check()?;
        account.work(1);
        if let Some(point) = &mut self.latest {
            if within_lookback(point.time_ms, tick, point.lookback_ms) {
                if !point.used {
                    account.samples_read(point.units);
                    point.used = true;
                }
                emit(
                    tick,
                    SampleRef {
                        time_ms: point.time_ms,
                        start_time_ms: point.start_time_ms,
                        value: point.value.as_ref(),
                    },
                    point.units,
                )?;
            } else {
                self.latest = None;
            }
        }
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{
        accounting::{EngineAccounting, MemoryLease},
        evaluator::EvaluationError,
        histogram::{IntegerHistogram, Span},
        storage::{
            AdaptedPage, Interrupted, PageSamples, ProviderResources, SampleAccess, SamplePage,
        },
        streaming::{Batch, Read, computed_floats},
        test_storage::{GeneratedSeries, counter},
        value::{STALE_NAN_BITS, Sample, SampleValue, SampleValueRef},
    };
    use std::{
        cell::{Cell, RefCell},
        ops::ControlFlow,
        sync::atomic::Ordering,
    };

    fn bounds(start_ms: i64, end_ms: i64) -> TimeBounds {
        TimeBounds { start_ms, end_ms }
    }

    fn schedule(start_ms: i64, end_ms: i64, step_ms: i64, lookback_ms: i64) -> SelectorSchedule {
        SelectorSchedule {
            start_ms,
            end_ms,
            step_ms,
            lookback_ms,
        }
    }

    fn float_bits(sample: SampleRef<'_>) -> (i64, i64, u64) {
        let SampleValueRef::Float(value) = sample.value else {
            panic!("expected a float");
        };
        (sample.time_ms, sample.start_time_ms, value.to_bits())
    }

    #[test]
    fn lookback_excludes_its_left_edge_and_includes_exact_matches() {
        for page_size in [1, 17, 1024] {
            let mut series = GeneratedSeries::new(3, page_size, counter);
            series.seek_index = Some(|_| panic!("a forward selector seeked its input"));
            for (tick, age, expected) in [
                (1500, 500, None),
                (1500, 501, Some(1000)),
                (2000, 0, Some(2000)),
            ] {
                let account = EngineAccounting::default().query();
                let mut selected = Vec::new();
                scan_series(
                    &series,
                    bounds(999, 3000),
                    schedule(tick, tick, 1, age),
                    SelectorProjection::Value,
                    &Control::default(),
                    &account,
                    |at, point, units| {
                        assert_eq!((at, units), (tick, 1));
                        selected.push(point.time_ms);
                        Ok(())
                    },
                )
                .unwrap();
                assert_eq!(selected, Vec::from_iter(expected));
                assert_eq!(
                    account.snapshot().statistics.samples.samples_read,
                    u64::from(expected.is_some())
                );
                account.snapshot().assert_memory_released();
            }
            assert_eq!(series.counters.opened.load(Ordering::Relaxed), 3);
            assert_eq!(series.counters.closed.load(Ordering::Relaxed), 3);
        }
    }

    #[derive(Debug)]
    struct TierPage {
        sample: Sample,
        interval_s: u32,
    }

    impl SampleAccess for TierPage {
        fn len(&self) -> usize {
            1
        }

        fn sample(&self, index: usize) -> SampleRef<'_> {
            assert_eq!(index, 0);
            self.sample.as_ref()
        }
    }

    struct TierSource<'a> {
        pages: &'a [TierPage],
        page_credit: MemoryLease,
        releases: &'a RefCell<Vec<i64>>,
    }

    impl SeriesSource for TierSource<'_> {
        fn resources(&self) -> ProviderResources {
            ProviderResources::default()
        }

        fn visit(
            &mut self,
            read: Read,
            bounds: TimeBounds,
            _: &Control,
            mut emit: impl FnMut(Batch<'_>) -> ControlFlow<()>,
        ) -> Result<(), ExecutionError> {
            assert_eq!(read, Read::Forward);
            for page in self.pages {
                if (bounds.start_ms..=bounds.end_ms).contains(&page.sample.time_ms)
                    && emit(Batch::Page(SamplePage {
                        samples: PageSamples::Adapted(AdaptedPage {
                            samples: page,
                            observation: &self.page_credit,
                            rollup_interval_s: page.interval_s,
                        }),
                        resources: self.resources(),
                    }))
                    .is_break()
                {
                    break;
                }
            }
            Ok(())
        }

        fn release_through(&mut self, through: i64, _: &Control) -> Result<(), ExecutionError> {
            self.releases.borrow_mut().push(through);
            Ok(())
        }
    }

    #[test]
    fn the_newest_sample_owns_its_rollup_lookback() {
        let account = EngineAccounting::default().query();
        let pages = [
            TierPage {
                sample: counter(0),
                interval_s: 3600,
            },
            TierPage {
                sample: counter(1),
                interval_s: 1,
            },
        ];
        let releases = RefCell::new(Vec::new());
        let reader = SeriesReader::new(
            TierSource {
                pages: &pages,
                page_credit: account.hold(MemoryKind::BorrowedView, 0),
                releases: &releases,
            },
            bounds(999, 3500),
            &account,
        )
        .unwrap();
        let mut selected = Vec::new();
        scan_reader(
            bounds(999, 3500),
            schedule(1500, 3500, 500, 300),
            SelectorProjection::Value,
            &Control::default(),
            &account,
            || Ok(reader),
            |tick, point, units| {
                selected.push((tick, point.time_ms, units));
                Ok(())
            },
        )
        .unwrap();
        assert_eq!(
            selected,
            [(1500, 1000, 1), (2000, 2000, 1), (2500, 2000, 1)]
        );
        assert_eq!(account.snapshot().statistics.samples.samples_read, 2);
        assert_eq!(*releases.borrow(), [1000, 2000, 3500]);
        account.snapshot().assert_memory_released();
    }

    #[test]
    fn stale_values_clear_predecessors_and_late_samples_do_not_fill_gaps() {
        const NAN_BITS: u64 = 0xfff8_0000_0000_1234;
        fn sample(index: usize) -> Sample {
            let (time_ms, value) = match index {
                0 => (1000, SampleValue::Float(-0.0)),
                1 => (2000, SampleValue::Float(f64::from_bits(STALE_NAN_BITS))),
                2 => (3000, SampleValue::Float(f64::from_bits(NAN_BITS))),
                3 => (
                    5000,
                    SampleValue::IntegerHistogram(IntegerHistogram {
                        sum: f64::from_bits(STALE_NAN_BITS),
                        ..Default::default()
                    }),
                ),
                4 => (7000, SampleValue::Float(9.0)),
                _ => (11_000, SampleValue::Float(42.0)),
            };
            Sample {
                time_ms,
                start_time_ms: 71,
                value,
            }
        }
        for page_size in [1, 17, 1024] {
            let series = GeneratedSeries::new(6, page_size, sample);
            let account = EngineAccounting::default().query();
            let mut selected = Vec::new();
            scan_series(
                &series,
                bounds(0, 8000),
                schedule(0, 8000, 1000, 2100),
                SelectorProjection::Value,
                &Control::default(),
                &account,
                |tick, point, units| {
                    assert_eq!(units, 1);
                    selected.push((tick, float_bits(point)));
                    Ok(())
                },
            )
            .unwrap();
            assert_eq!(
                selected,
                [
                    (1000, (1000, 71, (-0.0f64).to_bits())),
                    (3000, (3000, 71, NAN_BITS)),
                    (4000, (3000, 71, NAN_BITS)),
                    (7000, (7000, 71, 9.0f64.to_bits())),
                    (8000, (7000, 71, 9.0f64.to_bits())),
                ]
            );
            let observed = account.snapshot();
            assert_eq!(observed.statistics.samples.samples_read, 3);
            assert_eq!(observed.samples_fetched, 5);
            observed.assert_memory_released();
        }
    }

    struct ComputedSamples<'a>(&'a [Sample]);

    impl SeriesSource for ComputedSamples<'_> {
        fn resources(&self) -> ProviderResources {
            ProviderResources::default()
        }

        fn visit(
            &mut self,
            read: Read,
            bounds: TimeBounds,
            _: &Control,
            mut emit: impl FnMut(Batch<'_>) -> ControlFlow<()>,
        ) -> Result<(), ExecutionError> {
            assert_eq!(read, Read::Forward);
            for sample in self.0 {
                assert!((bounds.start_ms..=bounds.end_ms).contains(&sample.time_ms));
                if emit(Batch::Computed(sample.as_ref())).is_break() {
                    break;
                }
            }
            Ok(())
        }

        fn release_through(&mut self, _: i64, _: &Control) -> Result<(), ExecutionError> {
            Ok(())
        }
    }

    #[test]
    fn computed_histograms_preserve_provenance_and_lease_one_candidate() {
        let histograms: Vec<_> = (1..=4)
            .map(|index| Sample {
                time_ms: index * 2,
                start_time_ms: 81,
                value: SampleValue::IntegerHistogram(IntegerHistogram {
                    count: index as u64 + 2,
                    sum: index as f64,
                    positive_spans: Some(vec![Span {
                        offset: 0,
                        length: 2,
                    }]),
                    positive_buckets: Some(vec![1, index]),
                    ..Default::default()
                }),
            })
            .collect();
        let account = EngineAccounting::default().query();
        let reader =
            SeriesReader::new(ComputedSamples(&histograms), bounds(1, 10), &account).unwrap();
        let weight = statistics::weight(histograms[0].as_ref().value);
        let mut selected = Vec::new();
        scan_reader(
            bounds(1, 10),
            schedule(2, 10, 1, 2),
            SelectorProjection::Value,
            &Control::default(),
            &account,
            || Ok(reader),
            |tick, sample, units| {
                let SampleValueRef::FloatHistogram(histogram) = sample.value else {
                    panic!("expected an owned float histogram view");
                };
                assert_eq!(units, weight);
                assert_eq!(sample.start_time_ms, 81);
                assert_eq!(histogram.sum, (tick / 2) as f64);
                assert_eq!(
                    histogram.positive_buckets,
                    Some(&[1.0, (1 + tick / 2) as f64][..])
                );
                selected.push((tick, sample.time_ms, histogram.count as i64));
                Ok(())
            },
        )
        .unwrap();
        assert_eq!(
            selected,
            [
                (2, 2, 3),
                (3, 2, 3),
                (4, 4, 4),
                (5, 4, 4),
                (6, 6, 5),
                (7, 6, 5),
                (8, 8, 6),
                (9, 8, 6)
            ]
        );
        let observed = account.snapshot();
        assert_eq!(observed.statistics.samples.samples_read, 4 * weight);
        assert_eq!(observed.statistics.samples.peak_samples, weight);
        assert_eq!(observed.samples_fetched, 0);
        observed.assert_memory_released();
    }

    #[test]
    fn terminal_errors_and_callback_cancellation_release_the_reader_and_candidate() {
        fn histogram(_: usize) -> Sample {
            Sample {
                time_ms: 1000,
                start_time_ms: 81,
                value: SampleValue::IntegerHistogram(IntegerHistogram {
                    count: 3,
                    ..Default::default()
                }),
            }
        }
        for cancel in [false, true] {
            let account = EngineAccounting::default().query();
            let control = Control::default();
            let mut series = GeneratedSeries::new(1, 1, histogram);
            series.fail_page = (!cancel).then_some(1);
            let mut ticks = Vec::new();
            let result = scan_series(
                &series,
                bounds(0, 1500),
                schedule(1000, 1500, 500, 1000),
                SelectorProjection::Value,
                &control,
                &account,
                |tick, _, _| {
                    ticks.push(tick);
                    control.cancellation.cancel();
                    Ok(())
                },
            );
            if cancel {
                assert!(matches!(
                    result,
                    Err(ExecutionError::Evaluation(EvaluationError::Interrupted(
                        Interrupted::Cancelled
                    )))
                ));
                assert_eq!(ticks, [1000]);
            } else {
                assert!(matches!(
                    result,
                    Err(ExecutionError::Evaluation(EvaluationError::Storage(
                        StorageError::Provider(_)
                    )))
                ));
                assert!(ticks.is_empty());
            }
            drop(result);
            assert_eq!(series.counters.closed.load(Ordering::Relaxed), 1);
            account.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn stored_exact_endpoint_never_seeks_or_polls_the_successor() {
        const COUNT: usize = 33;
        let last = (COUNT as i64) * 1000;
        for page_size in [1, 17, 1024] {
            let mut series = GeneratedSeries::new(COUNT, page_size, counter);
            series.seek_index = Some(|_| panic!("a consuming selector requested a seek"));
            series.fail_page = Some(COUNT.div_ceil(page_size));
            let account = EngineAccounting::default().query();
            let mut seen = 0;
            scan_series(
                &series,
                bounds(0, last + 500),
                schedule(1000, last, 1000, 0),
                SelectorProjection::Value,
                &Control::default(),
                &account,
                |tick, point, units| {
                    let expected = counter(seen);
                    assert_eq!((tick, units), (expected.time_ms, 1));
                    assert_eq!(float_bits(point), float_bits(expected.as_ref()));
                    seen += 1;
                    Ok(())
                },
            )
            .unwrap();
            assert_eq!(seen, COUNT);
            assert_eq!(account.snapshot().samples_fetched, COUNT as u64);
            assert_eq!(series.counters.closed.load(Ordering::Relaxed), 1);
            account.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn computed_selector_keeps_the_same_peak_for_short_and_long_inputs() {
        const STEP: i64 = 60_000;
        let peaks = [4, 32_768].map(|count| {
            let account = EngineAccounting::default().query();
            let last = count * STEP;
            let input = bounds(0, last + STEP);
            let mut seen = 0;
            scan_reader(
                input,
                schedule(STEP, last, STEP, 0),
                SelectorProjection::Value,
                &Control::default(),
                &account,
                || {
                    computed_floats(input, &account, move |span, _, emit| {
                        for index in 1..=count + 1 {
                            let time = index * STEP;
                            if (span.start_ms..=span.end_ms).contains(&time) {
                                emit(time, time - 71, index as f64)?;
                            }
                        }
                        Ok(())
                    })
                },
                |tick, point, units| {
                    seen += 1;
                    assert_eq!((tick, units), (seen * STEP, 1));
                    assert_eq!(
                        float_bits(point),
                        (tick, tick - 71, (seen as f64).to_bits())
                    );
                    Ok(())
                },
            )
            .unwrap();
            assert_eq!(seen, count);
            let observed = account.snapshot();
            assert_eq!(observed.statistics.samples.samples_read, count as u64);
            observed.assert_memory_released();
            (
                observed.statistics.samples.peak_samples,
                observed.memory[MemoryKind::Workspace as usize].peak,
            )
        });
        assert_eq!(peaks, [(1, 0); 2]);
    }

    #[test]
    fn computed_selector_requires_successful_production_at_the_endpoint() {
        for (tick, failed, expected) in [
            (1000, false, Some(1000)),
            (1500, false, Some(1000)),
            (1000, true, None),
            (1500, true, None),
        ] {
            let account = EngineAccounting::default().query();
            let input = bounds(0, 2000);
            let mut seen = Vec::new();
            let result = scan_reader(
                input,
                schedule(tick, tick, 1, 501),
                SelectorProjection::Value,
                &Control::default(),
                &account,
                || {
                    computed_floats(input, &account, move |_, _, emit| {
                        emit(1000, 71, -0.0)?;
                        if failed {
                            return Err(StorageError::Invalid("computed terminal failure").into());
                        }
                        Ok(())
                    })
                },
                |at, point, units| {
                    assert_eq!((at, units), (tick, 1));
                    assert_eq!(float_bits(point), (1000, 71, (-0.0f64).to_bits()));
                    seen.push(point.time_ms);
                    Ok(())
                },
            );
            if failed {
                assert!(matches!(
                    result,
                    Err(ExecutionError::Evaluation(EvaluationError::Storage(
                        StorageError::Invalid("computed terminal failure")
                    )))
                ));
            } else {
                result.unwrap();
            }
            assert_eq!(seen, Vec::from_iter(expected));
            account.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn computed_selector_stops_its_producer_on_callback_cancellation() {
        let account = EngineAccounting::default().query();
        let control = Control::default();
        let input = bounds(1000, 3000);
        let produced = Cell::new(0);
        let produced_count = &produced;
        let mut seen = Vec::new();
        let result = scan_reader(
            input,
            schedule(1000, 3000, 1000, 1000),
            SelectorProjection::Value,
            &control,
            &account,
            || {
                computed_floats(input, &account, move |span, _, emit| {
                    for time in (span.start_ms..=span.end_ms).step_by(1000) {
                        produced_count.set(produced_count.get() + 1);
                        emit(time, 71, time as f64)?;
                    }
                    Ok(())
                })
            },
            |tick, _, _| {
                seen.push(tick);
                control.cancellation.cancel();
                Ok(())
            },
        );
        assert!(matches!(
            result,
            Err(ExecutionError::Evaluation(EvaluationError::Interrupted(
                Interrupted::Cancelled
            )))
        ));
        assert_eq!(seen, [1000]);
        assert_eq!(produced.get(), 2);
        account.snapshot().assert_memory_released();
    }
}
