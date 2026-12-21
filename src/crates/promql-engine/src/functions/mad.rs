// SPDX-License-Identifier: GPL-3.0-or-later
// Pinned promql/functions.go:1438-1471 and quantile.go:717-738; see NOTICE.
use crate::support::numerical::{quiet_nan, source_sub};
use crate::{
    base::accounting::QueryAccounting,
    functions::range::numeric::NumericRangeOutput,
    functions::range::quantile_rank::{
        FirstPass, NAN_KEY, Plan, Selector, ZERO_KEY, ordered_key, ordered_value,
    },
    model::annotations::AnnotationKind,
    model::value::{SampleRef, SampleValueRef},
    storage::{Control, StorageError},
};

const SOURCE_NAN: f64 = f64::from_bits(0x7ff8_0000_0000_0001);

pub(crate) fn deviation(value: f64, median: f64) -> f64 {
    source_sub(value, median).abs()
}

struct Median {
    center: Option<f64>,
    _center_samples: Option<crate::base::statistics::OwnedSamples>,
    plan: Plan,
    selector: Selector,
}
impl Median {
    fn deviations(count: u64, center: f64, account: &QueryAccounting) -> Self {
        let plan = Plan::new(0.5, count);
        Self {
            center: Some(center),
            _center_samples: Some(crate::base::statistics::OwnedSamples::new(account, 1)),
            plan,
            selector: Selector::new(plan),
        }
    }
    fn receive_with(&mut self, value: f64, work: crate::histogram::work::HistogramWork<'_>) -> f64 {
        let value = self.center.map_or(value, |median| deviation(value, median));
        self.selector.receive_with(value, work);
        value
    }
    fn finish_pass(
        &mut self,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Option<[u64; 2]>, StorageError> {
        self.selector.finish_pass(control, account)
    }
}

enum Phase {
    Membership(FirstPass),
    Rank(Median),
}

impl Default for Phase {
    fn default() -> Self {
        Self::Membership(FirstPass::default())
    }
}

#[derive(Default)]
pub(crate) struct Step {
    count: u64,
    raw_nan: bool,
    histograms: bool,
    phase: Phase,
    exact_bits: bool,
    zero_signs: u8,
    first_nan: Option<u64>,
    mixed_nan: bool,
}
impl Step {
    pub(crate) fn new_current() -> Self {
        Self {
            exact_bits: true,
            ..Self::default()
        }
    }

    #[cfg(test)]
    pub(crate) fn receive(
        &mut self,
        sample: SampleRef<'_>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), StorageError> {
        self.receive_with(
            sample,
            crate::histogram::work::HistogramWork::new(control, account),
        )
    }

    pub(crate) fn receive_with(
        &mut self,
        sample: SampleRef<'_>,
        work: crate::histogram::work::HistogramWork<'_>,
    ) -> Result<(), StorageError> {
        work.check_cancelled()?;
        if sample.value.is_stale() {
            return Ok(());
        }
        match &mut self.phase {
            Phase::Membership(first) => {
                work.charge(1);
                if let SampleValueRef::Float(value) = sample.value {
                    self.count += 1;
                    self.raw_nan |= value.is_nan();
                    work.charge(2);
                    first.receive(ordered_key(value));
                    self.observe(value);
                } else {
                    self.histograms = true;
                }
            }
            Phase::Rank(median) => {
                if let SampleValueRef::Float(value) = sample.value {
                    let value = median.receive_with(value, work);
                    self.observe(value);
                }
            }
        }
        Ok(())
    }

    fn observe(&mut self, value: f64) {
        if !self.exact_bits {
            return;
        }
        if value == 0.0 {
            self.zero_signs |= if value.is_sign_negative() { 2 } else { 1 };
        } else if value.is_nan() {
            let bits = quiet_nan(value).to_bits();
            if let Some(first) = self.first_nan {
                self.mixed_nan |= first != bits;
            } else {
                self.first_nan = Some(bits);
            }
        }
    }

    fn reset_classes(&mut self) {
        self.zero_signs = 0;
        self.first_nan = None;
        self.mixed_nan = false;
    }

    fn output(&self, value: Option<f64>, account: &QueryAccounting) -> NumericRangeOutput {
        NumericRangeOutput {
            float_samples: value.map(|_| crate::base::statistics::OwnedSamples::new(account, 1)),
            value,
            invalid_quantile: false,
            nonempty: self.count != 0 || self.histograms,
            annotation: (self.histograms && self.count > 0)
                .then_some(AnnotationKind::HistogramIgnoredInMixedRange),
        }
    }

    pub(crate) fn finish_pass(
        &mut self,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<crate::functions::temporal_quantile::Pass, StorageError> {
        if let Phase::Membership(first) = &self.phase {
            if self.count == 0 || self.raw_nan {
                return Ok(crate::functions::temporal_quantile::Pass::Complete(
                    self.output(self.raw_nan.then_some(SOURCE_NAN), account),
                ));
            }
            let plan = Plan::new(0.5, self.count);
            self.phase = Phase::Rank(Median {
                center: None,
                _center_samples: None,
                plan,
                selector: first.selector(plan),
            });
        }
        let Phase::Rank(median) = &mut self.phase else {
            unreachable!("completed membership")
        };
        let Some(keys) = median.finish_pass(control, account)? else {
            return Ok(crate::functions::temporal_quantile::Pass::Replay);
        };
        let ambiguous_nan = self.mixed_nan && keys.contains(&NAN_KEY);
        let ambiguous_zero = self.zero_signs == 3 && keys.contains(&ZERO_KEY);
        if self.exact_bits && self.count > 12 && (ambiguous_nan || ambiguous_zero) {
            return Ok(crate::functions::temporal_quantile::Pass::Backing(
                crate::functions::temporal_quantile::Backing {
                    count: self.count,
                    plan: median.plan,
                },
            ));
        }
        let value = median.plan.interpolate(keys.map(ordered_value));
        Ok(self.backed_output(value, account))
    }

    pub(crate) fn backed_output(
        &mut self,
        value: f64,
        account: &QueryAccounting,
    ) -> crate::functions::temporal_quantile::Pass {
        if self.backing_center().is_none() {
            self.phase = Phase::Rank(Median::deviations(self.count, value, account));
            self.reset_classes();
            crate::functions::temporal_quantile::Pass::Replay
        } else {
            crate::functions::temporal_quantile::Pass::Complete(self.output(Some(value), account))
        }
    }

    pub(crate) fn backing_center(&self) -> Option<f64> {
        match &self.phase {
            Phase::Membership(_) => None,
            Phase::Rank(median) => median.center,
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{
        base::accounting::{EngineAccounting, MemoryKind},
        histogram::FloatHistogram,
        model::value::{STALE_NAN_BITS, Sample, SampleValue},
        storage::{
            Interrupted, LabelRef, ProviderResources, SampleCursor, SamplePage, Series, TimeBounds,
        },
        testing::{
            live_window,
            test_storage::{GeneratedCursor, GeneratedSeries, counter},
        },
    };
    use std::{cell::Cell, sync::atomic::Ordering};

    impl live_window::WindowKernel for Step {
        type Output = NumericRangeOutput;
        fn receive(
            &mut self,
            sample: SampleRef<'_>,
            control: &Control,
            account: &QueryAccounting,
        ) -> Result<(), StorageError> {
            Step::receive(self, sample, control, account)
        }
        fn finish_pass(
            &mut self,
            control: &Control,
            account: &QueryAccounting,
        ) -> Result<Option<NumericRangeOutput>, StorageError> {
            match Step::finish_pass(self, control, account)? {
                crate::functions::temporal_quantile::Pass::Complete(output) => Ok(Some(output)),
                crate::functions::temporal_quantile::Pass::Replay => Ok(None),
                crate::functions::temporal_quantile::Pass::Backing(_) => {
                    unreachable!("rank-only test does not request backing")
                }
            }
        }
    }

    fn evaluate<S: Series>(
        series: &S,
        bounds: TimeBounds,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<NumericRangeOutput, StorageError> {
        live_window::evaluate(series, bounds, &mut Step::default(), control, account)
    }

    fn window(count: usize) -> TimeBounds {
        TimeBounds {
            start_ms: 0,
            end_ms: count as i64 * 1000,
        }
    }

    #[test]
    fn ieee_medians_keep_both_weighted_terms_and_raw_nan_provenance() {
        fn bits(case: usize) -> &'static [u64] {
            match case {
                0 => &[0x8000_0000_0000_0001, 1],
                1 => &[0, 0, 0x7ff0_0000_0000_0000],
                2 => &[0xfff0_0000_0000_0000, 0, 0],
                3 => &[0x7ff8_0000_0000_0042, 0x3ff0_0000_0000_0000],
                4 => &[0xfff8_0000_0000_0043, 0x3ff0_0000_0000_0000],
                5 => &[0x7ff0_0000_0000_0043, 0x3ff0_0000_0000_0000],
                6 => &[0x8000_0000_0000_0000, 0, 0x8000_0000_0000_0000],
                7 => &[0x8000_0000_0000_0000],
                _ => unreachable!("declared source IEEE cases"),
            }
        }
        fn sample<const CASE: usize>(index: usize) -> Sample {
            Sample {
                value: SampleValue::Float(f64::from_bits(bits(CASE)[index])),
                ..counter(index)
            }
        }
        // Original registered Go outcomes include positive and negative generated NaNs.
        type SourceCase = (fn(usize) -> Sample, u64);
        let cases: [SourceCase; 8] = [
            (sample::<0>, 0),
            (sample::<1>, 0x7ff8_0000_0000_0000),
            (sample::<2>, 0xfff8_0000_0000_0000),
            (sample::<3>, 0x7ff8_0000_0000_0001),
            (sample::<4>, 0x7ff8_0000_0000_0001),
            (sample::<5>, 0x7ff8_0000_0000_0001),
            (sample::<6>, 0),
            (sample::<7>, 0),
        ];
        for page in [1, 17, 1024] {
            for (case, (sample, expected)) in cases.iter().enumerate() {
                let engine = EngineAccounting::default();
                let account = engine.query();
                let count = bits(case).len();
                let source = GeneratedSeries::new(count, page, *sample);
                let result =
                    evaluate(&source, window(count), &Control::default(), &account).unwrap();
                assert_eq!(
                    result.value.unwrap().to_bits(),
                    *expected,
                    "case{case}/page{page}"
                );
                assert_eq!(result.annotation, None);
                // Membership supplies the first center digit, saving one scan.
                // Raw NaNs still finish in the membership pass alone. Every pass
                // fetches the whole window once through the one cursor.
                let passes = [3, 3, 4, 1, 1, 1, 2, 2][case];
                assert_eq!(account.snapshot().samples_fetched, passes * count as u64);
                assert_eq!(source.counters.opened.load(Ordering::Relaxed), 1);
                assert_eq!(source.counters.peak.load(Ordering::Relaxed), 1);
                assert_eq!(source.counters.active.load(Ordering::Relaxed), 0);
                account.snapshot().assert_memory_released();
                drop(result);
                assert_eq!(account.current_samples(), 0);
                drop(account);
                engine.snapshot().assert_memory_released();
            }
        }
    }

    #[test]
    fn stale_empty_and_native_windows_keep_float_membership() {
        fn histogram(index: usize) -> Sample {
            Sample {
                value: SampleValue::FloatHistogram(FloatHistogram::default()),
                ..counter(index)
            }
        }
        fn stale(index: usize) -> Sample {
            Sample {
                value: SampleValue::Float(f64::from_bits(STALE_NAN_BITS)),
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
        for page in [1, 17, 1024] {
            for (count, sample, expected, note) in [
                (0, counter as fn(usize) -> Sample, None, None),
                (3, stale, None, None),
                (3, histogram, None, None),
                (
                    3,
                    mixed,
                    Some(0.0),
                    Some(AnnotationKind::HistogramIgnoredInMixedRange),
                ),
            ] {
                let engine = EngineAccounting::default();
                let account = engine.query();
                let source = GeneratedSeries::new(count, page, sample);
                let result =
                    evaluate(&source, window(count), &Control::default(), &account).unwrap();
                assert_eq!(result.value, expected);
                assert_eq!(result.annotation, note);
                assert_eq!(source.counters.active.load(Ordering::Relaxed), 0);
                assert_eq!(
                    source.counters.opened.load(Ordering::Relaxed),
                    source.counters.closed.load(Ordering::Relaxed)
                );
                account.snapshot().assert_memory_released();
                drop(result);
                assert_eq!(account.current_samples(), 0);
                drop(account);
                engine.snapshot().assert_memory_released();
            }
        }
    }

    #[test]
    fn long_histories_keep_one_page_and_constant_owned_workspace() {
        for page in [1, 17, 1024] {
            // Exactly the center and deviation digits. Membership now shares
            // the first center pass, removing one scan from each prior count.
            for (sample, scans, expected) in [
                (
                    counter as fn(usize) -> Sample,
                    [14, 16],
                    [512.0f64.to_bits(), 25_000.0f64.to_bits()],
                ),
                (
                    crate::testing::test_storage::subnormal_counter,
                    [8, 11],
                    [512, 25_000],
                ),
                (
                    crate::testing::test_storage::mad_prefix_ladder,
                    [32, 32],
                    [0; 2],
                ),
                (
                    crate::testing::test_storage::two_classes,
                    [3, 3],
                    [0.5f64.to_bits(); 2],
                ),
            ] {
                let mut previous = None;
                for ((count, scans), expected) in
                    [2048, 100_000].into_iter().zip(scans).zip(expected)
                {
                    let engine = EngineAccounting::default();
                    let account = engine.query();
                    let source = GeneratedSeries::new(count, page, sample);
                    let result =
                        evaluate(&source, window(count), &Control::default(), &account).unwrap();
                    assert_eq!(result.value.unwrap().to_bits(), expected);
                    let snapshot = account.snapshot();
                    let peaks = [
                        MemoryKind::Workspace,
                        MemoryKind::ProviderHeld,
                        MemoryKind::BorrowedView,
                    ]
                    .map(|kind| snapshot.memory[kind as usize].peak);
                    if let Some(previous) = previous {
                        assert_eq!(peaks, previous);
                    }
                    previous = Some(peaks);
                    assert_eq!(snapshot.samples_fetched, scans * count as u64);
                    assert!(snapshot.work > snapshot.samples_fetched);
                    // Each further pass replays the retained window of the one cursor.
                    assert_eq!(source.counters.opened.load(Ordering::Relaxed), 1);
                    assert_eq!(source.counters.closed.load(Ordering::Relaxed), 1);
                    assert_eq!(source.counters.peak.load(Ordering::Relaxed), 1);
                    assert_eq!(source.counters.active.load(Ordering::Relaxed), 0);
                    snapshot.assert_memory_released();
                    drop(result);
                    assert_eq!(account.current_samples(), 0);
                    drop(account);
                    engine.snapshot().assert_memory_released();
                }
            }
        }
    }

    // Every pass of the one cursor starts with a seek to the window start: the forward
    // read and each replay. The fault is injected at the start of the chosen pass.
    struct ReplayFault {
        source: GeneratedSeries,
        pass: usize,
        cancel: bool,
        passes: Cell<usize>,
    }
    struct ReplayCursor<'a> {
        inner: GeneratedCursor<'a>,
        owner: &'a ReplayFault,
        start_ms: i64,
    }
    impl SampleCursor for ReplayCursor<'_> {
        type Owner = crate::storage::TrackResources;
        fn resources(&self) -> ProviderResources {
            self.inner.resources()
        }
        fn max_page_samples(&self) -> usize {
            self.inner.max_page_samples()
        }
        fn current_page(&self) -> Option<crate::storage::PageSamples<'_>> {
            self.inner.current_page()
        }
        fn seek(&mut self, time_ms: i64, control: &Control) -> Result<(), StorageError> {
            if time_ms == self.start_ms {
                let pass = self.owner.passes.get() + 1;
                self.owner.passes.set(pass);
                if pass == self.owner.pass {
                    if self.owner.cancel {
                        control.cancellation.cancel();
                        control.check()?;
                    }
                    return Err(StorageError::Provider(
                        b"injected median replay failure".to_vec().into(),
                    ));
                }
            }
            self.inner.seek(time_ms, control)
        }
        fn next(
            &mut self,
            control: &Control,
            resources: &mut ProviderResources,
        ) -> Result<Option<SamplePage<'_>>, StorageError> {
            self.inner.next(control, resources)
        }
    }
    impl Series for ReplayFault {
        type Owner = crate::storage::TrackResources;
        type Cursor<'a> = ReplayCursor<'a>;
        type Vector<'a> = crate::storage::PageVector<Self::Cursor<'a>>;
        fn label_count(&self) -> usize {
            0
        }
        fn label(&self, _: usize) -> LabelRef<'_> {
            unreachable!("unlabelled MAD source")
        }
        fn resources(&self) -> ProviderResources {
            ProviderResources::default()
        }
        fn cursor(
            &self,
            bounds: TimeBounds,
            control: &Control,
        ) -> Result<Self::Cursor<'_>, StorageError> {
            Ok(ReplayCursor {
                inner: self.source.cursor(bounds, control)?,
                owner: self,
                start_ms: bounds.start_ms,
            })
        }
        fn vector_cursor(
            &self,
            bounds: TimeBounds,
            control: &Control,
        ) -> Result<Self::Vector<'_>, StorageError> {
            crate::storage::legacy_vector_cursor(self, bounds, control)
        }
    }

    #[test]
    fn errors_and_cancellation_release_every_median_replay_phase() {
        for page in [1, 17, 1024] {
            // The ladder has one nonzero key at every nibble. A zero majority
            // forces all 16 center digits and all 16 deviation digits.
            for pass in [1, 2, 16, 17, 32] {
                for cancel in [false, true] {
                    let engine = EngineAccounting::default();
                    let account = engine.query();
                    let source = ReplayFault {
                        source: GeneratedSeries::new(
                            35,
                            page,
                            crate::testing::test_storage::mad_prefix_ladder,
                        ),
                        pass,
                        cancel,
                        passes: Cell::new(0),
                    };
                    let error =
                        evaluate(&source, window(35), &Control::default(), &account).unwrap_err();
                    if cancel {
                        assert_eq!(error, StorageError::Interrupted(Interrupted::Cancelled));
                    } else {
                        assert!(matches!(error, StorageError::Provider(_)));
                    }
                    assert_eq!(source.passes.get(), pass);
                    assert_eq!(source.source.counters.active.load(Ordering::Relaxed), 0);
                    assert_eq!(source.source.counters.opened.load(Ordering::Relaxed), 1);
                    assert_eq!(source.source.counters.closed.load(Ordering::Relaxed), 1);
                    drop(error);
                    account.snapshot().assert_memory_released();
                    drop(account);
                    engine.snapshot().assert_memory_released();
                }
            }
        }
    }

    #[test]
    fn original_seek_target_survives_clipped_cursor_bounds() {
        for page in [1, 17, 1024] {
            // Clipping preserves the digit choices. Each previous scan count
            // loses the separate membership scan, including 16+16 for the ladder.
            for (sample, count, expected, scans) in [
                (counter as fn(usize) -> Sample, 5, 1.0f64, 7),
                (crate::testing::test_storage::subnormal_counter, 5, 0.0, 4),
                (crate::testing::test_storage::mad_prefix_ladder, 35, 0.0, 32),
            ] {
                let engine = EngineAccounting::default();
                let account = engine.query();
                let source = GeneratedSeries::new(count, page, sample);
                let bounds = TimeBounds {
                    start_ms: 2000,
                    end_ms: count as i64 * 1000,
                };
                let result = evaluate(&source, bounds, &Control::default(), &account).unwrap();
                assert_eq!(result.value.unwrap().to_bits(), expected.to_bits());
                // Each pass fetches the count - 1 members once through the one cursor.
                assert_eq!(
                    account.snapshot().samples_fetched,
                    scans * (count as u64 - 1)
                );
                assert_eq!(source.counters.opened.load(Ordering::Relaxed), 1);
                assert_eq!(source.counters.closed.load(Ordering::Relaxed), 1);
                assert_eq!(source.counters.active.load(Ordering::Relaxed), 0);
                account.snapshot().assert_memory_released();
                drop(result);
                assert_eq!(account.current_samples(), 0);
                drop(account);
                engine.snapshot().assert_memory_released();
            }
        }
    }

    #[test]
    fn a_raw_nan_does_not_hide_a_later_page_failure() {
        fn sample(index: usize) -> Sample {
            if index == 0 {
                Sample {
                    value: SampleValue::Float(f64::from_bits(0x7ff8_0000_0000_0042)),
                    ..counter(index)
                }
            } else {
                counter(index)
            }
        }
        for page in [1, 17, 1024] {
            let engine = EngineAccounting::default();
            let account = engine.query();
            let mut source = GeneratedSeries::new(page + 1, page, sample);
            source.fail_page = Some(1);
            let error =
                evaluate(&source, window(page + 1), &Control::default(), &account).unwrap_err();
            assert!(matches!(error, StorageError::Provider(_)));
            assert_eq!(source.counters.opened.load(Ordering::Relaxed), 1);
            assert_eq!(source.counters.closed.load(Ordering::Relaxed), 1);
            assert_eq!(source.counters.active.load(Ordering::Relaxed), 0);
            drop(error);
            account.snapshot().assert_memory_released();
            drop(account);
            engine.snapshot().assert_memory_released();
        }
    }
}
