// SPDX-License-Identifier: GPL-3.0-or-later
use super::*;

#[cfg(feature = "qualification")]
#[test]
fn retained_median_replays_exceptional_floats_and_propagates_late_failures() {
    use crate::{
        storage::{Provider, RetainedGauge},
        test_storage::{FixtureProvider, GeneratedSeries, counter},
        value::{STALE_NAN_BITS, Sample, SampleValue},
    };
    fn input(i: usize) -> Sample {
        let bits = match i % 8 {
            0 => STALE_NAN_BITS,
            1 => 0x7ff8_0000_0000_0100 + i as u64,
            2 => (-1.0_f64).to_bits(),
            3 => 1.0_f64.to_bits(),
            4 | 5 => (-0.0_f64).to_bits(),
            _ => 0,
        };
        Sample {
            value: SampleValue::Float(f64::from_bits(bits)),
            ..counter(i)
        }
    }
    #[derive(Default)]
    struct Window {
        passes: usize,
        interrupt: bool,
        expire: bool,
    }
    impl RetainedGauge for Window {
        fn max_page_samples(&self) -> usize {
            1
        }
        fn resources(&self) -> crate::storage::ProviderResources {
            Default::default()
        }
        fn release_through(&mut self, _: i64, control: &Control) -> Result<(), StorageError> {
            Ok(control.check()?)
        }
        fn visit_pages(
            &mut self,
            _: crate::streaming::Read,
            _: i64,
            bounds: TimeBounds,
            control: &Control,
            receive: &mut dyn FnMut(crate::storage::SamplePage<'_>) -> std::ops::ControlFlow<()>,
        ) -> Result<(), StorageError> {
            self.passes += 1;
            for i in 0..32 {
                let sample = input(i);
                if self.passes == 2 && i == 8 && self.expire {
                    return Err(StorageError::Invalid("expired test window"));
                }
                if self.passes == 2 && i == 8 && self.interrupt {
                    control.cancellation.cancel();
                }
                if (bounds.start_ms..=bounds.end_ms).contains(&sample.time_ms) {
                    if receive(crate::storage::SamplePage {
                        samples: crate::storage::PageSamples::Samples(std::slice::from_ref(
                            &sample,
                        )),
                        resources: Default::default(),
                    })
                    .is_break()
                    {
                        break;
                    }
                }
            }
            Ok(())
        }
    }
    let bounds = TimeBounds {
        start_ms: 1,
        end_ms: 32_000,
    };
    let control = Control::default();
    let account = EngineAccounting::default().query();
    let provider = FixtureProvider::new(0, 1, 0);
    let query = provider.open(bounds, &control).unwrap();
    let reference = crate::temporal_quantile::evaluate(
        &query,
        &GeneratedSeries::new(32, 3, input),
        bounds.into(),
        0.5,
        &control,
        &account,
    )
    .unwrap();
    let mut window = Window::default();
    let (value, units) = retained_median(
        &mut window,
        &query,
        bounds,
        bounds.start_ms,
        &control,
        &account,
    )
    .unwrap();
    assert_eq!(value.map(f64::to_bits), reference.value.map(f64::to_bits));
    assert_eq!(units, 28);
    assert!(window.passes > 2);
    drop(reference);
    let mut expired = Window {
        expire: true,
        ..Window::default()
    };
    assert!(matches!(
        retained_median(
            &mut expired,
            &query,
            bounds,
            bounds.start_ms,
            &control,
            &account
        ),
        Err(StorageError::Invalid("expired test window"))
    ));
    let mut interrupted = Window {
        interrupt: true,
        ..Window::default()
    };
    assert!(matches!(
        retained_median(
            &mut interrupted,
            &query,
            bounds,
            bounds.start_ms,
            &control,
            &account
        ),
        Err(StorageError::Interrupted(Interrupted::Cancelled))
    ));
    drop(query);
    account.snapshot().assert_memory_released();
}

fn collect(operator: Operator, samples: &[(i64, f64)]) -> (Vec<(i64, f64, u64)>, WindowWork, u64) {
    collect_with_start(operator, samples, |_| 0)
}

fn collect_with_start(
    operator: Operator,
    samples: &[(i64, f64)],
    start_at: impl Fn(i64) -> i64,
) -> (Vec<(i64, f64, u64)>, WindowWork, u64) {
    let control = Control::default();
    let account = EngineAccounting::default().query();
    let plan = Plan {
        operator,
        selector: NodeId(0),
        argument: NodeId(0),
        grid: Grid {
            start_ms: 2,
            end_ms: 10,
            interval_ms: 2,
        },
        width: 3,
        max_windows: 2,
        span: Default::default(),
        range_ns: 3_000_000,
    };
    let mut state = SeriesState::new(plan, &account);
    let mut work = WindowWork::default();
    let mut captured = crate::statistics::OwnedSamples::new(&account, 0);
    let mut rows = Vec::new();
    let mut emit = |end, value: Option<f64>, n| {
        if let Some(value) = value {
            rows.push((end, value, n));
        } else {
            assert!(matches!(operator, Operator::Instant { .. }));
        }
        Ok(())
    };
    for &(time_ms, value) in samples {
        let sample = SampleRef {
            time_ms,
            start_time_ms: start_at(time_ms),
            value: SampleValueRef::Float(value),
        };
        state
            .accept(
                sample,
                0,
                plan,
                10,
                &control,
                &account,
                &mut captured,
                &mut work,
                &mut emit,
            )
            .unwrap();
        match operator {
            Operator::Last => assert!(captured.units() <= 1),
            Operator::Instant { .. } => assert!(captured.units() <= 2),
            _ => {}
        }
    }
    state
        .finish_before(11, plan, 10, &control, &account, &mut captured, &mut emit)
        .unwrap();
    if matches!(
        operator,
        Operator::Extremum(_) | Operator::Last | Operator::Instant { .. }
    ) {
        assert_eq!(captured.units(), 0);
    }
    state.report_reads(&account);
    (
        rows,
        work,
        account.snapshot().statistics.samples.samples_read,
    )
}

#[test]
fn instant_rate_uses_the_two_latest_present_levels_inside_each_window() {
    let stale = f64::from_bits(crate::value::STALE_NAN_BITS);
    let inputs = [
        (0, 10.0),
        (1, stale),
        (2, 14.0),
        (3, 1.0),
        (4, stale),
        (5, 9.0),
        (6, stale),
        (7, 20.0),
        (8, 24.0),
        (9, f64::NAN),
        (10, 25.0),
    ];
    let (rows, work, read) = collect(
        Operator::Instant {
            counter: true,
            start_timestamps: false,
        },
        &inputs,
    );
    assert_eq!(
        &rows[..3],
        &[(2, 2000.0, 2), (4, 1000.0, 2), (8, 4000.0, 2)]
    );
    assert_eq!(rows.len(), 4);
    assert!(rows[3].1.is_nan());
    assert_eq!((rows[3].0, rows[3].2, read, work.folds), (10, 3, 8, 0));
}

#[test]
fn instant_rate_honours_the_query_start_timestamp_option() {
    for (enabled, expected) in [(false, 2000.0), (true, 7000.0)] {
        let (rows, _, _) = collect_with_start(
            Operator::Instant {
                counter: true,
                start_timestamps: enabled,
            },
            &[(0, 10.0), (2, 14.0)],
            |time| i64::from(time == 2),
        );
        assert_eq!(rows, [(2, expected, 2)]);
    }
}

#[test]
fn instant_delta_keeps_signed_changes_across_stale_points_and_start_times() {
    let stale = f64::from_bits(crate::value::STALE_NAN_BITS);
    let inputs = [
        (0, 10.0),
        (1, stale),
        (2, 4.0),
        (3, 0.0),
        (4, -0.0),
        (5, stale),
        (6, stale),
        (7, 2.0),
        (8, 8.0),
        (9, f64::NAN),
    ];
    let (rows, work, read) = collect_with_start(
        Operator::Instant {
            counter: false,
            start_timestamps: true,
        },
        &inputs,
        |t| t,
    );
    assert_eq!(&rows[..3], &[(2, -6.0, 2), (4, -0.0, 3), (8, 6.0, 2)]);
    assert_eq!(rows[1].1.to_bits(), (-0.0f64).to_bits());
    assert_eq!(rows.len(), 4);
    assert_eq!((rows[3].0, rows[3].2, read, work.folds), (10, 2, 7, 0));
    assert!(rows[3].1.is_nan());
}

#[test]
fn last_keeps_the_latest_present_float_and_counts_every_window_member() {
    let nan = f64::from_bits(0xfff8_0000_0000_00a1);
    let stale = f64::from_bits(crate::value::STALE_NAN_BITS);
    let samples = [
        (0, 0.0),
        (2, -0.0),
        (3, stale),
        (5, nan),
        (7, stale),
        (10, 5.0),
    ];
    let (rows, work, read) = collect(Operator::Last, &samples);
    assert_eq!(
        rows.iter()
            .map(|(t, v, n)| (*t, v.to_bits(), *n))
            .collect::<Vec<_>>(),
        [
            (2, (-0.0f64).to_bits(), 2),
            (4, (-0.0f64).to_bits(), 1),
            (6, nan.to_bits(), 1),
            (10, 5.0f64.to_bits(), 1)
        ]
    );
    assert_eq!((read, work.folds, work.max_windows), (4, 0, 2));
    let (plain, _, _) = collect(Operator::Selector, &samples);
    assert_eq!(plain.iter().map(|r| r.0).collect::<Vec<_>>(), [2, 6, 10]);
}

#[test]
fn forward_sums_and_occupancy_distinguish_ordinary_nan_staleness_and_empty_windows() {
    let samples = [
        (0, 1e16),
        (1, 1.0),
        (2, -1e16),
        (3, f64::from_bits(crate::value::STALE_NAN_BITS)),
        (4, f64::NAN),
        (10, 2.0),
    ];
    for operator in [
        Operator::Count,
        Operator::Present,
        Operator::Numeric(FoldKind::Sum),
    ] {
        let (rows, work, read) = collect(operator, &samples);
        assert_eq!(read, 5);
        assert_eq!(
            rows.iter().map(|r| (r.0, r.2)).collect::<Vec<_>>(),
            [(2, 3), (4, 2), (6, 1), (10, 1)]
        );
        match operator {
            Operator::Count | Operator::Present => {
                for (_, value, count) in rows {
                    assert_eq!(
                        value,
                        if operator == Operator::Present {
                            1.0
                        } else {
                            count as f64
                        }
                    );
                }
                assert_eq!(work.folds, 0);
            }
            _ => {
                assert_eq!(rows[0].1, 1.0); // Chronological compensated sum of 1e16, 1, -1e16.
                assert!(rows[1].1.is_nan() && rows[2].1.is_nan());
                assert_eq!(rows[3].1, 2.0);
                assert_eq!(work.folds, 7);
            }
        }
    }
}

#[test]
fn forward_population_variance_keeps_small_spreads_and_propagates_nonfinite_inputs() {
    let samples = [
        (0, 1_000_000_000.125),
        (1, 1_000_000_000.25),
        (2, 1_000_000_000.375),
        (4, f64::NAN),
        (8, f64::INFINITY),
        (10, f64::NEG_INFINITY),
    ];
    // The deviations in the first window are -1/8, zero and 1/8.
    let variance = 1.0_f64 / 96.0;
    for (kind, first) in [
        (FoldKind::Stdvar, variance),
        (FoldKind::Stddev, variance.sqrt()),
    ] {
        let (rows, work, read) = collect(Operator::Numeric(kind), &samples);
        assert_eq!(read, 6);
        assert_eq!(work.folds, 9);
        assert_eq!(
            rows.iter().map(|r| (r.0, r.2)).collect::<Vec<_>>(),
            [(2, 3), (4, 2), (6, 1), (8, 1), (10, 2)]
        );
        assert_eq!(rows[0].1.to_bits(), first.to_bits());
        assert!(rows[1..].iter().all(|r| r.1.is_nan()));
    }
}

#[test]
fn forward_extrema_ignore_stale_markers_and_compare_signed_values_in_stream_order() {
    let first_nan = f64::from_bits(0xfff8_0000_0000_00a1);
    let second_nan = f64::from_bits(0x7ff8_0000_0000_00b2);
    let stale = f64::from_bits(crate::value::STALE_NAN_BITS);
    let samples = [
        (0, first_nan),
        (1, second_nan),
        (2, stale),
        (3, -7.0),
        (4, 2.0),
        (5, stale),
        (6, f64::INFINITY),
        (7, f64::NEG_INFINITY),
    ];
    for (kind, expected) in [
        (FoldKind::Min, [second_nan, -7.0, 2.0, f64::NEG_INFINITY]),
        (
            FoldKind::Max,
            [second_nan, 2.0, f64::INFINITY, f64::INFINITY],
        ),
    ] {
        let (rows, work, read) = collect(Operator::Extremum(kind), &samples);
        assert_eq!(read, 6);
        assert_eq!(work.folds, 8);
        assert_eq!(
            rows.iter().map(|r| (r.0, r.2)).collect::<Vec<_>>(),
            [(2, 2), (4, 2), (6, 2), (8, 2)]
        );
        assert_eq!(
            rows.iter().map(|r| r.1.to_bits()).collect::<Vec<_>>(),
            expected.map(f64::to_bits)
        );
    }
}

#[test]
fn forward_extrema_keep_the_first_zero_sign_in_each_window() {
    for first in [-0.0_f64, 0.0] {
        let other = -first;
        let samples = [
            (0, first),
            (1, other),
            (2, first),
            (3, other),
            (4, first),
            (10, other),
        ];
        for kind in [FoldKind::Min, FoldKind::Max] {
            let (rows, _, _) = collect(Operator::Extremum(kind), &samples);
            assert_eq!(
                rows.iter()
                    .map(|r| (r.0, r.1.to_bits()))
                    .collect::<Vec<_>>(),
                [
                    (2, first.to_bits()),
                    (4, first.to_bits()),
                    (6, first.to_bits()),
                    (10, other.to_bits())
                ]
            );
        }
    }
}
