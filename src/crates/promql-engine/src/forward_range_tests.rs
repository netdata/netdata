// SPDX-License-Identifier: GPL-3.0-or-later
use super::*;

fn collect(operator: Operator, samples: &[(i64, f64)]) -> (Vec<(i64, f64, u64)>, WindowWork, u64) {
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
        rows.push((end, value.unwrap(), n));
        Ok(())
    };
    for &(time_ms, value) in samples {
        let sample = SampleRef {
            time_ms,
            start_time_ms: 0,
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
    }
    state
        .finish(plan, 10, &control, &account, &mut emit)
        .unwrap();
    state.report_reads(&account);
    (
        rows,
        work,
        account.snapshot().statistics.samples.samples_read,
    )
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
