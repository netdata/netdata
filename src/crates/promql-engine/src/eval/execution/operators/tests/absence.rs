// SPDX-License-Identifier: GPL-3.0-or-later
//! absent() and absent_over_time().
use super::*;

#[test]
fn computed_absence_uses_productive_values_and_keeps_child_memberships() {
    let control = Control::default();
    let engine = Engine::default();
    for (expression, missing, memberships) in [
        (
            "absent(counter_total{job=\"worker\"} > 2)",
            &[1000, 2000][..],
            4,
        ),
        ("absent(rate(counter_total[2s]))", &[1000][..], 7),
        (
            "absent(last_over_time(counter_total[1s]) > 2)",
            &[1000, 2000][..],
            4,
        ),
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let provider = FixtureProvider::new(4, 1, 1);
        let (answer, cost) = collect(&query, &provider, range(1000, 4000, 1000));
        assert_eq!(answer.series.len(), 1, "{expression}");
        let row = &answer.series[0];
        assert!(row.labels.0.is_empty(), "{expression}");
        let expected: Vec<_> = missing
            .iter()
            .map(|&time| (time, 1.0_f64.to_bits()))
            .collect();
        assert_eq!(floats(row), expected, "{expression}");
        assert_eq!(
            cost.statistics.samples.total_queryable_samples, memberships,
            "{expression}"
        );
        provider.assert_closed();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn instant_absence_publishes_without_a_tick_major_range() {
    let control = Control::default();
    let engine = Engine::default();
    for expression in [
        "absent(nonexistent)",
        "absent(rate(nonexistent[2s]))",
        "absent_over_time(nonexistent[1s])",
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let provider = FixtureProvider::new(1, 1, 1);
        let (answer, observations) =
            collect(&query, &provider, QueryRequest::Instant { time_ms: 5000 });
        assert_eq!(answer.series.len(), 1, "{expression}");
        assert!(answer.series[0].labels.0.is_empty(), "{expression}");
        assert_eq!(
            floats(&answer.series[0]),
            [(5000, 1.0_f64.to_bits())],
            "{expression}"
        );
        observations.assert_memory_released();
        provider.assert_closed();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn absence_finishes_every_series_before_publishing_a_gap() {
    let control = Control::default();
    let engine = Engine::default();
    for expression in [
        b"absent(counter_total)".as_slice(),
        b"absent_over_time(counter_total[1s])",
        b"absent(counter_total > 0)",
        b"absent(last_over_time(counter_total[1s]) > 0)",
    ] {
        let query = engine
            .compile(expression, EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, 2);
        let request = range(1000, 4000, 1000);
        let (answer, _) = collect(&query, &provider, request);
        assert!(answer.series.is_empty());
        drop(answer);
        provider.series[1].source.fail_page = Some(2);
        let output = EngineAccounting::default().query();
        let mut sink = Collector::new(&output);
        let report = query.execute_reported(&provider, request, &control, &mut sink);
        assert!(matches!(report.result, Err(ExecutionError::Evaluation(
            EvaluationError::Storage(StorageError::Provider(ref error))
        )) if &error[..] == b"injected page failure"));
        assert!(sink.take().is_none());
        assert_eq!(report.observations.output_samples, 0);
        provider.assert_closed();
        drop((report, query));
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn absent_over_time_of_a_subquery_accepts_rows_that_differ_only_in_their_name() {
    // Go answers before it checks the matrix for equal label sets (engine.go:2473, 2512).
    // Expected answers: Prometheus v0.315.0 through the conformance oracle.
    let control = Control::default();
    let engine = Engine::default();
    let both = r#"{__name__=~"m|n"}"#;
    let one = |time| Some(vec![(time, 1f64.to_bits())]);
    for page in [1, 17, 1024] {
        for (expression, expected) in [
            (format!("absent_over_time({both}[2s:1s])"), None),
            (format!("sum(absent_over_time({both}[2s:1s]))"), None),
            (
                format!("absent_over_time((last_over_time({both}[1s]))[2s:1s])"),
                None,
            ),
            (
                format!("absent_over_time({both}[1s:1s] offset 3s)"),
                one(3000),
            ),
            (
                format!("max_over_time(absent_over_time({both}[1s:1s])[4s:1s])"),
                one(3000),
            ),
        ] {
            let query = engine
                .compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let mut provider = FixtureProvider::new(3, page, 2);
            for (series, name) in provider.series.iter_mut().zip([b"m", b"n"]) {
                series.labels = vec![(b"__name__".to_vec(), name.to_vec())];
            }
            let (answer, cost) =
                collect(&query, &provider, QueryRequest::Instant { time_ms: 3000 });
            let rows: Vec<_> = answer.series.iter().map(floats).collect();
            assert_eq!(
                rows,
                expected.into_iter().collect::<Vec<_>>(),
                "{expression}/{page}"
            );
            drop(answer);
            cost.assert_memory_released();
        }
    }
}

#[test]
fn sum_consumes_absence_once_after_all_window_members() {
    let control = Control::default();
    let query = Engine::default()
        .compile(
            b"sum(absent_over_time(counter_total[4s]))",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    for members in [0, 2] {
        let provider = FixtureProvider::new(4, 1, members);
        let (answer, _) = collect(&query, &provider, range(2000, 4000, 1000));
        if members == 0 {
            assert_eq!(answer.series.len(), 1);
            assert_eq!(
                floats(&answer.series[0]),
                vec![
                    (2000, 1.0_f64.to_bits()),
                    (3000, 1.0_f64.to_bits()),
                    (4000, 1.0_f64.to_bits()),
                ]
            );
        } else {
            assert!(answer.series.is_empty());
        }
    }
}

#[test]
fn absence_consumes_the_binary_result_at_each_tick() {
    let control = Control::default();
    let engine = Engine::default();
    for expression in ["absent(a + on(job) b)", "absent(a and on(job) b)"] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = binary_provider(3, 1, &[b"a", b"b"]);
        provider.series[1].source.sample = |index| {
            let mut sample = crate::testing::test_storage::counter(index);
            if index == 1 {
                sample.value = SampleValue::Float(f64::from_bits(STALE_NAN_BITS));
            }
            sample
        };
        let (answer, cost, account) =
            collect_with_account(&query, &provider, range(1_000, 3_000, 1_000));
        // Only the middle tick lacks a b. Both operands still contribute every live lookup.
        assert_eq!(answer.series.len(), 1);
        assert!(answer.series[0].labels.0.is_empty());
        assert_eq!(floats(&answer.series[0]), [(2_000, 1.0_f64.to_bits())]);
        assert!(answer.annotations.is_empty());
        assert_eq!(cost.statistics.samples.total_queryable_samples, 5);
        drop((answer, query));
        account.snapshot().assert_memory_released();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn raw_absence_consumes_aggregate_membership_on_each_root_tick() {
    let control = Control::default();
    let engine = Engine::default();
    for aggregate in ["sum", "max"] {
        for fixed in [false, true] {
            let modifier = if fixed { " @ 1" } else { "" };
            let expression = format!(
                "absent({aggregate}(nonexistent{{job=\"testjob\",instance=\"testinstance\"}}{modifier}))"
            );
            let query = engine
                .compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let provider = FixtureProvider::new(1, 1, 0);
            let request = if fixed {
                range(2000, 4000, 1000)
            } else {
                range(1000, 3000, 1000)
            };
            let (answer, observations) = collect(&query, &provider, request);
            assert_eq!(answer.series.len(), 1, "{expression}");
            assert!(answer.series[0].labels.0.is_empty(), "{expression}");
            let expected = if fixed {
                [2000, 3000, 4000]
            } else {
                [1000, 2000, 3000]
            };
            assert_eq!(
                floats(&answer.series[0]),
                expected.map(|time| (time, 1f64.to_bits())),
                "{expression}"
            );
            assert_eq!(observations.statistics.samples.total_queryable_samples, 0);
            assert_eq!(observations.statistics.samples.samples_read, 0);
            observations.assert_memory_released();
            provider.assert_closed();
        }
    }

    for fixed in [false, true] {
        let modifier = if fixed { " @ 1" } else { "" };
        let expression = format!("absent(sum(counter_total{modifier}))");
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let provider = FixtureProvider::new(3, 17, 2);
        let request = if fixed {
            range(2000, 4000, 1000)
        } else {
            range(1000, 3000, 1000)
        };
        let (answer, observations) = collect(&query, &provider, request);
        assert!(answer.series.is_empty(), "{expression}");
        assert_eq!(observations.statistics.samples.total_queryable_samples, 6);
        observations.assert_memory_released();
        provider.assert_closed();
    }

    let query = engine
        .compile(
            b"absent(sum by(instance)(counter_total))",
            EngineOptions {
                lookback_ms: 1000,
                ..EngineOptions::default()
            },
            &control,
        )
        .unwrap();
    let mut provider = FixtureProvider::new(1, 1, 2);
    provider.series[0].source.sample = |_| Sample {
        time_ms: 1000,
        start_time_ms: 0,
        value: SampleValue::Float(1.0),
    };
    provider.series[1].source.sample = |_| Sample {
        time_ms: 4000,
        start_time_ms: 0,
        value: SampleValue::Float(1.0),
    };
    let (answer, observations) = collect(&query, &provider, range(1000, 4000, 1000));
    assert_eq!(answer.series.len(), 1);
    assert_eq!(
        floats(&answer.series[0]),
        [(2000, 1f64.to_bits()), (3000, 1f64.to_bits())]
    );
    assert_eq!(observations.statistics.samples.total_queryable_samples, 2);
    observations.assert_memory_released();
    provider.assert_closed();
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn direct_window_absence_scans_all_members_with_equal_projected_labels() {
    let control = Control::default();
    let engine = Engine::default();
    let mut provider = FixtureProvider::new(1, 1, 2);
    for (ordinal, series) in provider.series.iter_mut().enumerate() {
        series.labels[0].1 = vec![b'a' + ordinal as u8];
        series.labels[1].1 = b"same".to_vec();
    }
    for delayed in [false, true] {
        let options = EngineOptions {
            delayed_name_removal: delayed,
            ..Default::default()
        };
        for fixed in [false, true] {
            let selector = if fixed {
                r#"{job="worker"}[1s] @ 1"#
            } else {
                r#"{job="worker"}[1s]"#
            };
            let query = engine
                .compile(
                    format!("absent_over_time({selector})").as_bytes(),
                    options,
                    &control,
                )
                .unwrap();
            let (answer, work) = collect(&query, &provider, range(1000, 3000, 1000));
            if fixed {
                assert!(answer.series.is_empty());
            } else {
                assert_eq!(
                    floats(&answer.series[0]),
                    [(2000, 1.0_f64.to_bits()), (3000, 1.0_f64.to_bits())]
                );
                assert_eq!(answer.series[0].labels.0.len(), 1);
                assert_eq!(&answer.series[0].labels.0[0].name[..], b"job");
            }
            // Two stored members participate at one moving tick, or all three copies of the fixed lookup.
            assert_eq!(
                work.statistics.samples.total_queryable_samples,
                if fixed { 6 } else { 2 }
            );
            assert_eq!(work.statistics.samples.samples_read, 2);
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn computed_window_absence_uses_the_union_of_inner_points() {
    let control = Control::default();
    let engine = Engine::default();
    let query = engine
        .compile(
            b"absent_over_time(counter_total[2s:1s])",
            EngineOptions {
                lookback_ms: 500,
                ..Default::default()
            },
            &control,
        )
        .unwrap();
    let provider = FixtureProvider::new(1, 1, 2);
    for (tick, missing) in [(5000, true), (1000, false)] {
        let (answer, _) = collect(&query, &provider, QueryRequest::Instant { time_ms: tick });
        if missing {
            assert_eq!(answer.series.len(), 1);
            assert!(answer.series[0].labels.0.is_empty());
            assert_eq!(floats(&answer.series[0]), [(tick, 1.0_f64.to_bits())]);
        } else {
            assert!(answer.series.is_empty());
        }
    }
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}
