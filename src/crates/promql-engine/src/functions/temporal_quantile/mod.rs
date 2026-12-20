// SPDX-License-Identifier: GPL-3.0-or-later
// Pinned promql/functions.go:1652-1673 and quantile.go:717-738; see NOTICE.
mod sort;

use crate::{
    base::accounting::QueryAccounting,
    functions::range::numeric::NumericRangeOutput,
    functions::range::quantile_rank::{
        FirstPass, NAN_KEY, Plan, Selector, ZERO_KEY, ordered_key, ordered_value,
    },
    functions::temporal_quantile::sort::all_nan_ordinal,
    histogram::work::HistogramWork,
    model::annotations::AnnotationKind,
    model::value::{SampleRef, SampleValueRef},
    storage::{Control, StorageError},
    support::numerical::quiet_nan,
};

const SOURCE_NAN: f64 = f64::from_bits(0x7ff8_0000_0000_0001);

#[derive(Default)]
struct Membership {
    count: u64,
    nan_count: u64,
    below_zero: u64,
    histograms: bool,
    first_nan: Option<u64>,
    one_nan: bool,
    zero_signs: u8,
    first_nan_samples: Option<crate::base::statistics::OwnedSamples>,
}
impl Membership {
    fn receive(&mut self, value: f64, account: &QueryAccounting) -> Result<u64, StorageError> {
        let count = self
            .count
            .checked_add(1)
            .ok_or(StorageError::Invalid("quantile sample count overflow"))?;
        let key = ordered_key(value);
        if value.is_nan() {
            self.nan_count += 1;
            let quiet = quiet_nan(value).to_bits();
            if let Some(first) = self.first_nan {
                self.one_nan &= first == quiet;
            } else {
                self.first_nan = Some(quiet);
                self.first_nan_samples =
                    Some(crate::base::statistics::OwnedSamples::new(account, 1));
                self.one_nan = true;
            }
        } else if value == 0.0 {
            self.zero_signs |= if value.is_sign_negative() { 2 } else { 1 };
        }
        if value.is_nan() || value < 0.0 {
            self.below_zero += 1;
        }
        self.count = count;
        Ok(key)
    }

    fn value(&self, key: u64) -> Option<f64> {
        match key {
            NAN_KEY => self
                .one_nan
                .then(|| f64::from_bits(self.first_nan.expect("NaN class"))),
            ZERO_KEY => match self.zero_signs {
                1 => Some(0.0),
                2 => Some(-0.0),
                _ => None,
            },
            _ => Some(ordered_value(key)),
        }
    }
}

#[derive(Clone, Copy)]
struct Selection {
    key: Option<u64>,
    ordinal: u64,
}

enum Phase {
    Membership(FirstPass),
    Rank(Selector),
    Fetch {
        selections: [Option<Selection>; 2],
        next: u64,
        seen: [u64; 2],
        values: [Option<f64>; 2],
        samples: [Option<crate::base::statistics::OwnedSamples>; 2],
    },
}

pub(crate) struct Step {
    quantile: f64,
    _quantile_samples: crate::base::statistics::OwnedSamples,
    membership: Membership,
    plan: Option<Plan>,
    phase: Phase,
}
#[derive(Clone, Copy)]
pub(crate) struct Backing {
    pub(crate) count: u64,
    pub(crate) plan: Plan,
}
pub(crate) enum Pass {
    Replay,
    Complete(NumericRangeOutput),
    Backing(Backing),
}
impl Step {
    pub(crate) fn new(quantile: f64, account: &QueryAccounting) -> Self {
        Self {
            quantile,
            _quantile_samples: crate::base::statistics::OwnedSamples::new(account, 1),
            membership: Membership::default(),
            plan: None,
            phase: Phase::Membership(FirstPass::default()),
        }
    }

    #[cfg(test)]
    pub(crate) fn is_ranking(&self) -> bool {
        matches!(self.phase, Phase::Rank(_))
    }

    #[cfg(test)]
    pub(crate) fn receive_rank(&mut self, sample: SampleRef<'_>, account: &QueryAccounting) {
        let Phase::Rank(selector) = &mut self.phase else {
            unreachable!("active quantile rank pass")
        };
        if sample.value.is_stale() {
            return;
        }
        account.work(1);
        if let SampleValueRef::Float(value) = sample.value {
            selector.receive(value, account);
        }
    }

    #[cfg(test)]
    pub(crate) fn receive(
        &mut self,
        sample: SampleRef<'_>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), StorageError> {
        self.receive_with(sample, HistogramWork::new(control, account))
    }

    pub(crate) fn receive_with(
        &mut self,
        sample: SampleRef<'_>,
        work: HistogramWork<'_>,
    ) -> Result<(), StorageError> {
        work.check_cancelled()?;
        if sample.value.is_stale() {
            return Ok(());
        }
        work.charge(1);
        if let SampleValueRef::Float(value) = sample.value {
            match &mut self.phase {
                Phase::Membership(first) => {
                    let key = self.membership.receive(value, work.account())?;
                    work.charge(1);
                    first.receive(key);
                }
                Phase::Rank(selector) => selector.receive_with(value, work),
                Phase::Fetch {
                    selections,
                    next,
                    seen,
                    values,
                    samples,
                } => {
                    for lane in 0..2 {
                        if let Some(selection) = selections[lane]
                            && selection.key.is_none_or(|key| key == ordered_key(value))
                        {
                            if seen[lane] == selection.ordinal {
                                values[lane] = Some(value);
                                samples[lane].get_or_insert_with(|| {
                                    crate::base::statistics::OwnedSamples::new(work.account(), 1)
                                });
                            }
                            seen[lane] += 1;
                        }
                    }
                    *next = next
                        .checked_add(1)
                        .ok_or(StorageError::Invalid("quantile replay count overflow"))?;
                }
            }
        } else if matches!(self.phase, Phase::Membership(_)) {
            self.membership.histograms = true;
        }
        Ok(())
    }

    fn output(&self, value: Option<f64>, account: &QueryAccounting) -> NumericRangeOutput {
        NumericRangeOutput {
            float_samples: value.map(|_| crate::base::statistics::OwnedSamples::new(account, 1)),
            progress: None,
            value,
            invalid_quantile: self.membership.count > 0 && !(0.0..=1.0).contains(&self.quantile),
            annotation: (self.membership.histograms && self.membership.count > 0)
                .then_some(AnnotationKind::HistogramIgnoredInMixedRange),
            nonempty: self.membership.count > 0 || self.membership.histograms,
        }
    }

    pub(crate) fn finish_pass(
        &mut self,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Pass, StorageError> {
        control.check().map_err(StorageError::from)?;
        if let Phase::Membership(first) = &mut self.phase {
            if self.membership.count == 0 {
                return Ok(Pass::Complete(self.output(None, account)));
            }
            if !(0.0..=1.0).contains(&self.quantile) {
                let value = if self.quantile < 0.0 {
                    f64::NEG_INFINITY
                } else if self.quantile > 1.0 {
                    f64::INFINITY
                } else {
                    SOURCE_NAN
                };
                return Ok(Pass::Complete(self.output(Some(value), account)));
            }
            let plan = Plan::new(self.quantile, self.membership.count);
            self.plan = Some(plan);
            if let Some(key) = first.only_key() {
                if let Some(value) = self.membership.value(key) {
                    return Ok(Pass::Complete(
                        self.output(Some(plan.interpolate([value; 2])), account),
                    ));
                }
                let mut ordinals = plan.ordinals;
                if key == NAN_KEY {
                    for ordinal in &mut ordinals {
                        *ordinal =
                            all_nan_ordinal(self.membership.count, *ordinal, control, account)?;
                    }
                }
                self.phase = Phase::Fetch {
                    selections: ordinals.map(|ordinal| Some(Selection { key: None, ordinal })),
                    next: 0,
                    seen: [0; 2],
                    values: [None; 2],
                    samples: [None, None],
                };
                return Ok(Pass::Replay);
            }
            self.phase = Phase::Rank(first.selector(plan));
        }
        match &mut self.phase {
            Phase::Membership(_) => unreachable!("completed membership"),
            Phase::Rank(selector) => {
                let Some(keys) = selector.finish_pass(control, account)? else {
                    return Ok(Pass::Replay);
                };
                let values = keys.map(|key| self.membership.value(key));
                let plan = self.plan.expect("quantile rank plan");
                let [Some(lower), Some(upper)] = values else {
                    if self.membership.count > 12 {
                        return Ok(Pass::Backing(Backing {
                            count: self.membership.count,
                            plan,
                        }));
                    }
                    let selections = std::array::from_fn(|lane| {
                        if values[lane].is_some() {
                            return None;
                        }
                        let ordinal = if keys[lane] == NAN_KEY {
                            self.membership.nan_count - 1 - plan.ordinals[lane]
                        } else {
                            plan.ordinals[lane] - self.membership.below_zero
                        };
                        Some(Selection {
                            key: Some(keys[lane]),
                            ordinal,
                        })
                    });
                    self.phase = Phase::Fetch {
                        selections,
                        next: 0,
                        seen: [0; 2],
                        values,
                        samples: values.map(|value| {
                            value.map(|_| crate::base::statistics::OwnedSamples::new(account, 1))
                        }),
                    };
                    return Ok(Pass::Replay);
                };
                Ok(Pass::Complete(
                    self.output(Some(plan.interpolate([lower, upper])), account),
                ))
            }
            Phase::Fetch { next, values, .. } => {
                if *next != self.membership.count {
                    return Err(StorageError::Invalid("quantile replay membership changed"));
                }
                let [Some(lower), Some(upper)] = *values else {
                    return Err(StorageError::Invalid("quantile selected ordinal missing"));
                };
                let plan = self.plan.expect("quantile ordinal plan");
                Ok(Pass::Complete(
                    self.output(Some(plan.interpolate([lower, upper])), account),
                ))
            }
        }
    }
    pub(crate) fn backed_output(
        &self,
        value: f64,
        account: &QueryAccounting,
    ) -> NumericRangeOutput {
        self.output(Some(value), account)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{
        base::accounting::{EngineAccounting, MemoryKind},
        eval::execution::{Engine, EngineOptions, ExecutionError, QueryRequest},
        histogram::FloatHistogram,
        model::value::{STALE_NAN_BITS, Sample, SampleValue},
        plan::evaluator::EvaluationError,
        storage::Interrupted,
        testing::test_storage::{FixtureProvider, counter},
    };
    use std::sync::atomic::Ordering;

    fn check_quantile(
        count: usize,
        page: usize,
        sample: fn(usize) -> Sample,
        q: f64,
        fail_position: Option<usize>,
        cancelled: bool,
        check: impl FnOnce(
            &crate::eval::execution::ExecutionReport<crate::model::result::CollectedResult>,
        ),
    ) {
        let engine = Engine::default();
        let control = Control::default();
        let expression = format!("quantile_over_time({q},counter_total[{count}s])");
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(count, page, 1);
        provider.series[0].source.sample = sample;
        provider.series[0].source.fail_position = fail_position;
        if cancelled {
            control.cancellation.cancel();
        }
        let report = query.collect_reported(
            &provider,
            QueryRequest::Instant {
                time_ms: count as i64 * 1000,
            },
            &control,
        );
        check(&report);
        drop((report, query));
        provider.assert_closed();
        engine.accounting.snapshot().assert_memory_released();
    }

    fn value_bits(result: &crate::model::result::CollectedResult) -> Option<u64> {
        if result.series.is_empty() {
            return None;
        }
        assert_eq!(result.series.len(), 1);
        assert_eq!(result.series[0].points.len(), 1);
        let crate::model::result::OwnedValue::Float(value) = result.series[0].points[0].value
        else {
            panic!("expected quantile")
        };
        Some(value.to_bits())
    }
    fn nan(index: usize) -> Sample {
        Sample {
            value: SampleValue::Float(f64::from_bits(0x7ff8_0000_0000_0001 + index as u64)),
            ..counter(index)
        }
    }
    fn histogram(index: usize) -> Sample {
        Sample {
            value: SampleValue::FloatHistogram(FloatHistogram::default()),
            ..counter(index)
        }
    }
    fn mixed(index: usize) -> Sample {
        if index == 0 {
            counter(index)
        } else {
            histogram(index)
        }
    }
    fn stale(index: usize) -> Sample {
        Sample {
            value: SampleValue::Float(f64::from_bits(STALE_NAN_BITS)),
            ..counter(index)
        }
    }
    fn zero(index: usize) -> Sample {
        Sample {
            value: SampleValue::Float(if index.is_multiple_of(2) { -0.0 } else { 0.0 }),
            ..counter(index)
        }
    }

    fn short_zero(index: usize) -> Sample {
        const BITS: [u64; 4] = [
            0x8000_0000_0000_0001,
            0x8000_0000_0000_0000,
            0x8000_0000_0000_0000,
            0,
        ];
        Sample {
            value: SampleValue::Float(f64::from_bits(BITS[index])),
            ..counter(index)
        }
    }

    fn short_mixed(index: usize) -> Sample {
        const BITS: [u64; 12] = [
            0xfff0_0000_0000_0045,
            0x7ff0_0000_0000_0044,
            0x3ff0_0000_0000_0000,
            0xfff0_0000_0000_0045,
            0xc008_0000_0000_0000,
            0xc008_0000_0000_0000,
            0x8000_0000_0000_0000,
            0x3ff0_0000_0000_0000,
            0x3ff0_0000_0000_0000,
            0xfff8_0000_0000_0043,
            0xc008_0000_0000_0000,
            0,
        ];
        Sample {
            value: SampleValue::Float(f64::from_bits(BITS[index])),
            ..counter(index)
        }
    }

    fn mixed_zeros(index: usize) -> Sample {
        let value = [-1.0, -0.0, 0.0, 1.0][index % 4];
        Sample {
            value: SampleValue::Float(value),
            ..counter(index)
        }
    }

    #[test]
    fn provisional_rank_accounts_samples_without_adding_a_control_boundary() {
        use crate::model::value::SampleValueRef;

        fn ranked(account: &QueryAccounting) -> Step {
            let mut step = Step::new(0.5, account);
            assert!(!step.is_ranking());
            for index in 0..2 {
                step.receive(counter(index).as_ref(), &Control::default(), account)
                    .unwrap();
            }
            assert!(matches!(
                step.finish_pass(&Control::default(), account).unwrap(),
                Pass::Replay
            ));
            assert!(step.is_ranking());
            step
        }

        let histogram = FloatHistogram::default();
        for (value, work) in [
            (SampleValueRef::Float(1.0), 4),
            (SampleValueRef::FloatHistogram(histogram.as_ref()), 1),
            (SampleValueRef::Float(f64::from_bits(STALE_NAN_BITS)), 0),
        ] {
            let engine = EngineAccounting::default();
            let account = engine.query();
            let mut step = ranked(&account);
            let before = account.snapshot();
            step.receive_rank(
                SampleRef {
                    time_ms: 1000,
                    start_time_ms: 0,
                    value,
                },
                &account,
            );
            let after = account.snapshot();
            assert_eq!(after.work - before.work, work);
            assert_eq!(after.memory, before.memory);
            assert_eq!(
                after.statistics.samples.total_queryable_samples,
                before.statistics.samples.total_queryable_samples
            );
            drop(step);
            account.snapshot().assert_memory_released();
            drop(account);
            engine.snapshot().assert_memory_released();
        }
        for budget in 1..=4 {
            let engine = EngineAccounting::default();
            let account = engine.query();
            let mut step = ranked(&account);
            let control = Control::default();
            let before = account.snapshot().work;
            crate::testing::test_storage::interrupt_after_work(&account, &control, budget, || {
                step.receive_rank(counter(0).as_ref(), &account);
            });
            assert_eq!(account.snapshot().work - before, 4);
            assert!(matches!(control.check(), Err(Interrupted::Cancelled)));
            assert!(matches!(
                step.finish_pass(&control, &account),
                Err(StorageError::Interrupted(Interrupted::Cancelled))
            ));
            drop(step);
            account.snapshot().assert_memory_released();
            drop(account);
            engine.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn generated_ambiguous_history_uses_accounted_window_ram() {
        use crate::{
            eval::execution::{Engine, QueryRequest},
            testing::test_storage::FixtureProvider,
        };
        fn seek_index(time_ms: i64) -> usize {
            usize::try_from(time_ms.saturating_sub(1).max(0) / 1000).unwrap()
        }
        for computed in [false, true] {
            for page in [1, 17, 1024] {
                for count in [2048, 100_000] {
                    let engine = Engine::default();
                    let expression = if computed {
                        format!("quantile_over_time(0.5,(counter_total*1)[{count}s:1s])")
                    } else {
                        "quantile_over_time(0.5,counter_total[100000s])".to_owned()
                    };
                    let query = engine
                        .compile(
                            expression.as_bytes(),
                            crate::eval::execution::EngineOptions {
                                lookback_ms: 1,
                                ..crate::eval::execution::EngineOptions::default()
                            },
                            &Control::default(),
                        )
                        .unwrap();
                    let mut provider = FixtureProvider::new(count, page, 1);
                    provider.series[0].source.sample = mixed_zeros;
                    provider.series[0].source.seek_index = Some(seek_index);
                    let report = query.collect_reported(
                        &provider,
                        QueryRequest::Instant {
                            time_ms: count as i64 * 1000,
                        },
                        &Control::default(),
                    );
                    let output = report.result.as_ref().unwrap();
                    assert_eq!(output.series.len(), 1);
                    assert_eq!(output.series[0].labels.0.len(), 2);
                    assert_eq!(&*output.series[0].labels.0[0].name, b"instance");
                    assert_eq!(&*output.series[0].labels.0[0].value, b"0");
                    assert_eq!(&*output.series[0].labels.0[1].name, b"job");
                    assert_eq!(&*output.series[0].labels.0[1].value, b"worker");
                    assert_eq!(output.series[0].points.len(), 1);
                    assert_eq!(output.series[0].points[0].time_ms, count as i64 * 1000);
                    let crate::model::result::OwnedValue::Float(value) =
                        output.series[0].points[0].value
                    else {
                        panic!("float quantile");
                    };
                    assert_eq!(value.to_bits(), 0);
                    assert!(report.annotations.is_empty());
                    let snapshot = &report.observations;
                    assert_eq!(snapshot.output_samples, 1);
                    assert_eq!(
                        snapshot.statistics.samples.total_queryable_samples,
                        count as u64
                    );
                    assert!(snapshot.statistics.samples.samples_read <= snapshot.samples_fetched);
                    // U2 budgets one word for every member of an ambiguous current window.
                    assert!(
                        snapshot.memory[MemoryKind::Workspace as usize].peak >= count as u64 * 8
                    );
                    assert_eq!(snapshot.temporary_storage.extent.peak, 0);
                    assert_eq!(snapshot.temporary_storage.stores.peak, 0);
                    assert_eq!(snapshot.temporary_storage.written_bytes, 0);
                    let counters = &provider.series[0].source.counters;
                    if computed {
                        assert_eq!(
                            snapshot.samples_fetched,
                            counters.samples_returned.load(Ordering::Relaxed) as u64
                        );
                        for kind in [
                            MemoryKind::Workspace,
                            MemoryKind::ProviderHeld,
                            MemoryKind::BorrowedView,
                        ] {
                            assert_eq!(snapshot.memory[kind as usize].current, 0);
                        }
                    }
                    assert_eq!(counters.active.load(Ordering::Relaxed), 0);
                    assert_eq!(counters.peak.load(Ordering::Relaxed), 1);
                    let measured = (
                        snapshot.samples_fetched,
                        counters.opened.load(Ordering::Relaxed),
                        snapshot.work,
                        snapshot.memory[MemoryKind::Workspace as usize].peak,
                    );
                    provider.assert_closed();
                    drop(report);
                    drop(query);
                    engine.accounting.snapshot().assert_memory_released();
                    println!(
                        "{{\"derived_quantile_points\":{count},\"computed\":{computed},\"page_size\":{page},\"fetched\":{},\"cursors\":{},\"work\":{},\"workspace_peak\":{}}}",
                        measured.0, measured.1, measured.2, measured.3
                    );
                    if computed {
                        assert!(
                            measured.0 <= 50 * count as u64,
                            "scheduled quantile ranks must avoid a second traversal: {measured:?} for {count} points/page{page}"
                        );
                        assert!(measured.1 <= 50);
                    }
                }
            }
        }
    }

    #[test]
    fn short_mixed_origin_controls_match_pinned_source() {
        type SourceCase = (fn(usize) -> Sample, usize, [u64; 3]);
        let cases: [SourceCase; 2] = [
            (
                short_zero,
                4,
                [0x8000_0000_0000_0001, 0x8000_0000_0000_0000, 0],
            ),
            (
                short_mixed,
                12,
                [
                    0xfff8_0000_0000_0045,
                    0xc008_0000_0000_0000,
                    0x3ff0_0000_0000_0000,
                ],
            ),
        ];
        for page in [1, 17, 1024] {
            for (sample, count, expected) in cases {
                for (q, bits) in [0.0, 0.5, 1.0].into_iter().zip(expected) {
                    check_quantile(count, page, sample, q, None, false, |report| {
                        let answer = report.result.as_ref().unwrap();
                        assert_eq!(value_bits(answer), Some(bits), "q{q}/page{page}");
                        assert!(answer.annotations.is_empty());
                    });
                }
            }
        }
    }

    #[test]
    fn long_rank_and_origin_replays_keep_one_page_and_constant_memory() {
        type SourceCase = (fn(usize) -> Sample, f64, [u64; 2]);
        let cases: [SourceCase; 6] = [
            (counter, 0.5, [1024.5f64.to_bits(), 50_000.5f64.to_bits()]),
            (
                crate::testing::test_storage::adjacent_counter,
                0.5,
                [1.0f64.to_bits(); 2],
            ),
            // A value at every nibble preserves genuine sixteen-pass rank coverage.
            (crate::testing::test_storage::prefix_ladder, 0.0, [0; 2]),
            (
                crate::testing::test_storage::two_classes,
                0.5,
                [1.5f64.to_bits(); 2],
            ),
            // The terminal source sort origins are separately pinned by the inverse-sort controls.
            (nan, 1.0, [0x7ff8_0000_0000_03fc, 0x7ff8_0000_0000_c34c]),
            (zero, 1.0, [0, 0]),
        ];
        for page in [1, 17, 1024] {
            for (sample, q, expected) in cases {
                let mut previous = None;
                for (count, bits) in [2048, 100_000].into_iter().zip(expected) {
                    check_quantile(count, page, sample, q, None, false, |report| {
                        let answer = report.result.as_ref().unwrap();
                        assert_eq!(value_bits(answer), Some(bits), "count{count}/page{page}");
                        assert!(answer.annotations.is_empty());
                        let metrics = &report.observations;
                        assert_eq!(
                            metrics.statistics.samples.total_queryable_samples,
                            count as u64
                        );
                        assert_eq!(metrics.temporary_storage.stores.peak, 0);
                        // Only the active rank counters and one source page are needed.
                        let peaks = [
                            MemoryKind::Workspace,
                            MemoryKind::ProviderHeld,
                            MemoryKind::BorrowedView,
                        ]
                        .map(|kind| metrics.memory[kind as usize].peak);
                        if let Some(previous) = previous {
                            assert_eq!(peaks, previous);
                        }
                        previous = Some(peaks);
                    });
                }
            }
        }
    }

    #[test]
    fn membership_and_both_notes_precede_quantile_shortcuts() {
        for page in [1, 17, 1024] {
            for (sample, has_floats, has_mixed) in [
                (counter as fn(usize) -> Sample, true, false),
                (histogram, false, false),
                (mixed, true, true),
                (stale, false, false),
            ] {
                for q in [-1.0, 2.0, SOURCE_NAN] {
                    check_quantile(3, page, sample, q, None, false, |report| {
                        let answer = report.result.as_ref().unwrap();
                        assert_eq!(value_bits(answer).is_some(), has_floats);
                        assert_eq!(
                            answer
                                .annotations
                                .iter()
                                .any(|n| n.kind == AnnotationKind::InvalidQuantile),
                            has_floats
                        );
                        assert_eq!(
                            answer
                                .annotations
                                .iter()
                                .any(|n| n.kind == AnnotationKind::HistogramIgnoredInMixedRange),
                            has_mixed
                        );
                    });
                }
            }
        }
    }

    #[test]
    fn invalid_quantile_does_not_hide_late_provider_failure_or_cancellation() {
        for page in [1, 17, 1024] {
            check_quantile(page + 1, page, nan, -1.0, Some(1), false, |report| {
                assert!(matches!(
                    report.result,
                    Err(ExecutionError::Evaluation(EvaluationError::Storage(
                        StorageError::Provider(_)
                    )))
                ));
            });
            check_quantile(page + 1, page, nan, SOURCE_NAN, None, true, |report| {
                assert!(matches!(
                    report.result,
                    Err(ExecutionError::Evaluation(EvaluationError::Interrupted(
                        Interrupted::Cancelled
                    )))
                ));
            });
        }
    }
}
