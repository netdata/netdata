// SPDX-License-Identifier: GPL-3.0-or-later
//! Which error of a range function comes first, and what the query has read by then.
use super::*;

#[test]
fn terminal_window_profiles_keep_catalog_and_sample_error_order() {
    let control = Control::default();
    let query = Engine::default()
        .compile(
            b"max_over_time(counter_total[3s])",
            EngineOptions {
                start_timestamps: true,
                delayed_name_removal: true,
                ..EngineOptions::default()
            },
            &control,
        )
        .unwrap();
    for request in [
        QueryRequest::Instant { time_ms: 4000 },
        range(3000, 5000, 1000),
    ] {
        for malformed_labels in [false, true] {
            let mut provider = FixtureProvider::new(5, 1, 2);
            if malformed_labels {
                provider.series[0].labels[0].0.clear();
            }
            provider.series[1].source.fail_page = Some(0);
            let account = EngineAccounting::default().query();
            let report =
                query.collect_request_reported_in(&provider, request.into(), &control, &account);
            let err = report.result.as_ref().unwrap_err();
            let opened = provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed);
            if malformed_labels {
                assert!(
                    matches!(
                        err,
                        ExecutionError::Evaluation(EvaluationError::Storage(
                            StorageError::Invalid("empty label name")
                        ))
                    ),
                    "{err:?}"
                );
                assert_eq!(opened, 0);
            } else {
                assert!(
                    matches!(err, ExecutionError::Evaluation(
                    EvaluationError::Storage(StorageError::Provider(message))
                ) if &message[..] == b"injected page failure"),
                    "{err:?}"
                );
                assert_eq!(opened, 2);
            }
            provider.assert_closed();
            drop(report);
            account.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn rejected_range_modifier_precedes_storage_expansion() {
    let control = Control::default();
    let mut options = EngineOptions::default();
    options.parser.extended_range_selectors = true;
    let query = Engine::default()
        .compile(
            b"predict_linear(counter_total[3s] smoothed, 4)",
            options,
            &control,
        )
        .unwrap();
    let mut provider = FixtureProvider::new(4, 1, 1);
    provider.series[0].source.fail_page = Some(0);
    let account = EngineAccounting::default().query();
    let report = query.collect_request_reported_in(
        &provider,
        range(3000, 5000, 1000).into(),
        &control,
        &account,
    );
    assert!(
        matches!(&report.result,
            Err(ExecutionError::Evaluation(EvaluationError::Runtime(message)))
            if &message[..] == b"smoothed modifier can only be used with: delta, increase, rate - not with predict_linear"),
        "{:?}",
        report.result.as_ref().err()
    );
    let samples = report.observations.statistics.samples;
    assert_eq!(
        (samples.samples_read, samples.total_queryable_samples),
        (0, 0)
    );
    assert_eq!(report.observations.output_samples, 0);
    assert_eq!(provider.counts.selections_opened.load(Ordering::Relaxed), 1);
    assert_eq!(provider.counts.series_opened.load(Ordering::Relaxed), 0);
    provider.assert_closed();
    drop(report);
    account.snapshot().assert_memory_released();
}

#[test]
fn fractional_offsets_keep_physical_membership_and_rate_extrapolation_distinct() {
    fn dense(index: usize) -> Sample {
        Sample {
            time_ms: 998 + index as i64,
            start_time_ms: 0,
            value: SampleValue::Float([5., 20., 23., 7., 11., 30.][index]),
        }
    }
    let engine = Engine::default();
    let mut provider = FixtureProvider::new(6, 1, 1);
    provider.series[0].source.sample = dense;
    // At 1000ms the two physical members are 20 and 23. Go truncates a rate's
    // combined duration and offset for extrapolation, separately from membership.
    for (expression, values) in [
        ("sum(counter_total offset -0.0015)", [7., 11., 30.]),
        (
            "min_over_time(counter_total[0.0025] offset 0.0005)",
            [20., 7., 7.],
        ),
        (
            "delta(counter_total[0.0025] offset 0.0005)",
            [4.5, -24., 6.],
        ),
        (
            "delta(counter_total[0.00225] offset -0.00075)",
            [3., -16., 4.],
        ),
        ("absent_over_time(counter_total[0.0005])", [1., 1., 1.]),
    ] {
        let query = engine
            .compile(
                expression.as_bytes(),
                EngineOptions::default(),
                &Control::default(),
            )
            .unwrap();
        for (request, count) in [
            (QueryRequest::Instant { time_ms: 1000 }, 1),
            (range(1000, 1002, 1), 3),
        ] {
            let (answer, _) = collect(&query, &provider, request);
            assert_eq!(answer.series.len(), 1, "{expression}");
            let expected: Vec<_> = values
                .into_iter()
                .take(count)
                .enumerate()
                .map(|(i, v): (usize, f64)| (1000 + i as i64, v.to_bits()))
                .collect();
            assert_eq!(floats(&answer.series[0]), expected, "{expression}");
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn moving_matrix_counts_its_first_live_point_once_across_overlapping_windows() {
    fn sparse(index: usize) -> Sample {
        Sample {
            time_ms: [999, 1001, 1002][index],
            start_time_ms: 0,
            value: SampleValue::Float(index as f64),
        }
    }

    let engine = Engine::default();
    let mut provider = FixtureProvider::new(3, 1, 1);
    provider.series[0].source.sample = sparse;
    let mut options = EngineOptions::default();
    options.parser.extended_range_selectors = true;
    options.lookback_ms = 2;
    let query = engine
        .compile(
            b"delta(counter_total[0.0025] anchored offset 0.0005)",
            options,
            &Control::default(),
        )
        .unwrap();
    let (_, observations) = collect(&query, &provider, range(1000, 1002, 1));
    // The widened windows contain {999}, {999, 1001}, then all three points.
    let samples = observations.statistics.samples;
    assert_eq!(
        (samples.total_queryable_samples, samples.samples_read),
        (6, 3)
    );
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn smoothing_factor_errors_follow_member_order_across_ticks() {
    fn late(i: usize) -> Sample {
        let mut sample = doubled_counter(i);
        if i != 5 {
            sample.value = SampleValue::Float(f64::from_bits(STALE_NAN_BITS));
        }
        sample
    }
    fn early(i: usize) -> Sample {
        let mut sample = doubled_counter(i);
        if i != 3 {
            sample.value = SampleValue::Float(f64::from_bits(STALE_NAN_BITS));
        }
        sample
    }
    let control = Control::default();
    let mut options = EngineOptions::default();
    options.parser.experimental_functions = true;
    let query = Engine::default()
        .compile(
            b"double_exponential_smoothing(counter_total[1s], time(), .5)",
            options,
            &control,
        )
        .unwrap();
    // Go reaches the first series' nonempty window before testing any factor for series two.
    for (first, second, suffix) in [
        (
            late as fn(usize) -> Sample,
            early as fn(usize) -> Sample,
            &b"6.000000"[..],
        ),
        (early, late, &b"4.000000"[..]),
    ] {
        let mut provider = FixtureProvider::new(6, 1, 2);
        provider.series[0].source.sample = first;
        provider.series[1].source.sample = second;
        let account = EngineAccounting::default().query();
        let report = query.collect_request_reported_in(
            &provider,
            range(4000, 6000, 1000).into(),
            &control,
            &account,
        );
        assert!(
            matches!(&report.result,
            Err(ExecutionError::Evaluation(EvaluationError::Runtime(message)))
            if message.starts_with(b"invalid smoothing factor") && message.ends_with(suffix)),
            "{:?}",
            report.result.as_ref().err()
        );
        assert_eq!(
            report
                .observations
                .statistics
                .samples
                .total_queryable_samples,
            0
        );
        provider.assert_closed();
        drop(report);
        account.snapshot().assert_memory_released();
    }
}

#[test]
fn smoothing_fault_priority_follows_matrix_and_scalar_argument_phases() {
    fn half(index: usize) -> Sample {
        Sample {
            time_ms: (index as i64 + 2) * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(0.5),
        }
    }
    let control = Control::default();
    let mut options = EngineOptions::default();
    options.parser.experimental_functions = true;
    for (matrix, computed, body_reads) in [
        ("m[2s]", false, 3),
        ("m[2s] @ 2", false, 2),
        ("m[2s:1s]", true, 4),
    ] {
        let query = Engine::default()
            .compile(
                format!("double_exponential_smoothing({matrix}, scalar(sf), .5)").as_bytes(),
                options,
                &control,
            )
            .unwrap();
        for page in [1, 17] {
            for (setup, factor_fails) in [
                ("ok", true),
                ("open", true),
                ("expand", true),
                ("open", false),
                ("expand", false),
            ] {
                let mut provider = FixtureProvider::new(4, page, 2);
                provider.filter_selectors = true;
                provider.series[0].labels[0].1 = b"m".to_vec();
                provider.series[0].source.fail_open = setup == "open";
                provider.series[0].source.failure_message = Some(b"matrix open");
                if setup == "expand" {
                    provider.series[0].labels.insert(0, (vec![], vec![]));
                }
                provider.series[1].labels[0].1 = b"sf".to_vec();
                let sf = &mut provider.series[1].source;
                sf.sample = half;
                sf.count = if factor_fails { 2 } else { 3 };
                sf.fail_position = factor_fails.then(|| sf.count.div_ceil(page));
                sf.failure_message = Some(b"factor EOF");
                let mut sink = Transaction::default();
                let account = EngineAccounting::default().query();
                let report = query.execute_request_reported_in(
                    &provider,
                    range(2000, 4000, 1000).into(),
                    &control,
                    &mut sink,
                    &account,
                );
                let matrix_wins = setup != "ok" && (computed || !factor_fails);
                let error = report.result.as_ref().unwrap_err();
                if matrix_wins && setup == "expand" {
                    assert!(
                        matches!(
                            error,
                            ExecutionError::Evaluation(EvaluationError::Storage(
                                StorageError::Invalid("empty label name")
                            ))
                        ),
                        "{matrix} {error:?}"
                    );
                } else {
                    let text = if matrix_wins {
                        &b"matrix open"[..]
                    } else {
                        &b"factor EOF"[..]
                    };
                    assert!(
                        matches!(error, ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(message))) if &message[..] == text),
                        "{matrix} {setup} {factor_fails} {page} {error:?}"
                    );
                }
                // sf contributes one point per completed tick. A failed raw function charges
                // those factors first. A failed subquery producer precedes both factors.
                let credits = if computed && matrix_wins {
                    0
                } else if factor_fails {
                    2
                } else {
                    3
                };
                let reads = credits + if setup == "ok" { body_reads } else { 0 };
                let samples = report.observations.statistics.samples;
                assert_eq!(
                    (samples.total_queryable_samples, samples.samples_read),
                    (credits, reads),
                    "{matrix} {setup} {factor_fails} {page}"
                );
                assert_eq!((sink.commits, sink.aborts), (0, 1));
                provider.assert_closed();
                drop(report);
                account.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn parenthesized_matrix_arguments_fail_in_source_order() {
    // In a parameter, Go keeps `(m[2s])` and `((m+1)[2s:1s])` parenthesized: the call has no
    // matrix argument and evaluates its arguments left to right (engine.go 2184-2235). The
    // oracle gives these errors with faults on both selectors.
    fn half(index: usize) -> Sample {
        Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(0.5),
        }
    }
    const RANGE_MATRIX: &str = "cannot do range evaluation of matrix selector";
    const EXPANSION: &str = "empty label name";
    let control = Control::default();
    let mut options = EngineOptions::default();
    options.parser.experimental_functions = true;
    let pl = "predict_linear((m[2s]), scalar(q))";
    let des = "double_exponential_smoothing((m[2s]), scalar(q), .5)";
    let qot_sub = "quantile_over_time(scalar(q), ((m+1)[2s:1s]))";
    // (call, range request, matrix failure: cursor open or expansion, scalar fails, error).
    let rows = [
        (pl, false, "open", true, "matrix fault"),
        (pl, false, "expand", true, EXPANSION),
        (pl, true, "open", true, RANGE_MATRIX),
        (pl, true, "", true, RANGE_MATRIX),
        (des, false, "open", true, "matrix fault"),
        // Smoothing defers a failed expansion for its parameters; the matrix still runs first.
        (des, false, "expand", true, EXPANSION),
        (des, true, "", true, RANGE_MATRIX),
        (qot_sub, false, "open", true, "scalar fault"),
        (qot_sub, true, "open", true, "scalar fault"),
        // Unchanged: quantile_over_time's matrix is its last argument; a subquery
        // argument of predict_linear is evaluated first either way.
        (
            "quantile_over_time(scalar(q), (m[2s]))",
            false,
            "open",
            true,
            "scalar fault",
        ),
        (
            "predict_linear(((m+1)[2s:1s]), scalar(q))",
            false,
            "open",
            true,
            "matrix fault",
        ),
        // Outside a parameter Go unwraps the parentheses: a real matrix waits for the scalar.
        (pl, false, "open", true, "scalar fault"),
    ];
    for (row, &(call, ranged, matrix, scalar_fails, expected)) in rows.iter().enumerate() {
        let text = if row + 1 == rows.len() {
            format!("sum({call})")
        } else {
            format!("quantile(scalar({call}), n)")
        };
        let query = Engine::default()
            .compile(text.as_bytes(), options, &control)
            .unwrap();
        for page in [1, 17, 1024] {
            let mut provider = FixtureProvider::new(4, page, 3);
            provider.filter_selectors = true;
            provider.series[0].labels[0].1 = b"m".to_vec();
            provider.series[0].source.fail_open = matrix == "open";
            provider.series[0].source.failure_message = Some(b"matrix fault");
            if matrix == "expand" {
                provider.series[0].labels.insert(0, (vec![], vec![]));
            }
            provider.series[1].labels[0].1 = b"q".to_vec();
            provider.series[1].source.sample = half;
            provider.series[1].source.fail_open = scalar_fails;
            provider.series[1].source.failure_message = Some(b"scalar fault");
            provider.series[2].labels[0].1 = b"n".to_vec();
            let mut sink = Transaction::default();
            let account = EngineAccounting::default().query();
            let request = if ranged {
                range(2000, 4000, 1000).into()
            } else {
                QueryRequest::Instant { time_ms: 4000 }.into()
            };
            let report = query
                .execute_request_reported_in(&provider, request, &control, &mut sink, &account);
            let error = report.result.as_ref().unwrap_err();
            let found = match error {
                ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(
                    message,
                ))) => &message[..],
                ExecutionError::Evaluation(EvaluationError::Runtime(message)) => &message[..],
                ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Invalid(
                    message,
                ))) => message.as_bytes(),
                other => panic!("{text} page {page}: {other:?}"),
            };
            assert_eq!(found, expected.as_bytes(), "{text} {ranged} page {page}");
            assert_eq!((sink.commits, sink.aborts), (0, 1));
            provider.assert_closed();
            drop(report);
            account.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn smoothing_computed_matrix_order_and_late_producer_error() {
    fn sparse_a(index: usize) -> Sample {
        Sample {
            time_ms: [3000, 5000][index],
            start_time_ms: 0,
            value: SampleValue::Float(1.),
        }
    }
    fn sparse_b(_: usize) -> Sample {
        Sample {
            time_ms: 2000,
            start_time_ms: 0,
            value: SampleValue::Float(1.),
        }
    }
    let control = Control::default();
    let mut options = EngineOptions::default();
    options.parser.experimental_functions = true;
    options.lookback_ms = 1000;
    for (matrix, expected_ordinals) in [("m[1s:1s]", [5, 2]), ("(abs(m))[1s:1s]", [2, 2])] {
        let query = Engine::default().compile(format!(
            "double_exponential_smoothing({matrix}, time() * (time() != bool 3) + .5 * (time() == bool 3), .5)"
        ).as_bytes(), options, &control).unwrap();
        for (reverse, first_invalid) in expected_ordinals.into_iter().enumerate() {
            let mut provider = FixtureProvider::new(1, 1, 2);
            for member in &mut provider.series {
                member.labels[0].1 = b"m".to_vec();
            }
            provider.series[reverse].source.sample = sparse_a;
            provider.series[reverse].source.count = 2;
            provider.series[1 - reverse].source.sample = sparse_b;
            let account = EngineAccounting::default().query();
            let report = query.collect_request_reported_in(
                &provider,
                range(2000, 5000, 1000).into(),
                &control,
                &account,
            );
            let ending = format!("{first_invalid}.000000");
            assert!(
                matches!(&report.result,
                Err(ExecutionError::Evaluation(EvaluationError::Runtime(message))) if message.ends_with(ending.as_bytes())),
                "{matrix} {reverse} {:?}",
                report.result.as_ref().err()
            );
            // Only m0's valid singleton at 3s precedes its 5s error; b fails on its first point.
            assert_eq!(
                report
                    .observations
                    .statistics
                    .samples
                    .total_queryable_samples,
                u64::from(first_invalid == 5)
            );
            provider.assert_closed();
        }
    }

    options.lookback_ms = 300000;
    let query = Engine::default()
        .compile(
            b"double_exponential_smoothing(m[2s:1s],scalar(sf),.5)",
            options,
            &control,
        )
        .unwrap();
    let mut provider = FixtureProvider::new(3, 1, 2);
    provider.filter_selectors = true;
    provider.series[0].labels[0].1 = b"m".to_vec();
    provider.series[0].source.fail_position = Some(3);
    provider.series[0].source.failure_message = Some(b"matrix EOF");
    provider.series[1].labels[0].1 = b"sf".to_vec();
    provider.series[1].source.count = 1;
    provider.series[1].source.sample = |_| Sample {
        time_ms: 2000,
        start_time_ms: 0,
        value: SampleValue::Float(0.5),
    };
    provider.series[1].source.fail_position = Some(1);
    let account = EngineAccounting::default().query();
    let mut sink = Transaction::default();
    let report = query.execute_request_reported_in(
        &provider,
        range(2000, 4000, 1000).into(),
        &control,
        &mut sink,
        &account,
    );
    assert!(
        matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(message))))
        if &message[..] == b"matrix EOF"),
        "{:?}",
        report.result.as_ref().err()
    );
    // Go does not credit the failed subquery producer or its lower-priority arguments.
    let samples = report.observations.statistics.samples;
    assert_eq!(
        (samples.total_queryable_samples, samples.samples_read),
        (0, 4)
    );
    assert_eq!((sink.commits, sink.aborts), (0, 1));
    provider.assert_closed();
    drop(report);
    account.snapshot().assert_memory_released();
}

#[test]
fn smoothing_fixed_matrix_and_terminal_argument_precedence() {
    let control = Control::default();
    let mut options = EngineOptions::default();
    options.parser.experimental_functions = true;
    for (expression, error, credits) in [
        (
            "sum(double_exponential_smoothing(m[3s] @ 3, time()/4, .5))",
            "invalid smoothing factor. Expected: 0 < sf < 1, got: 1.000000",
            6,
        ),
        (
            "double_exponential_smoothing((topk(time()/0, m))[2s:1s], 1 >/ 1, .5)",
            "Scalar value +Inf overflows int64",
            0,
        ),
        (
            "double_exponential_smoothing((topk(1, m))[2s:1s], 1 >/ 1, .5)",
            "operator \">/\" not allowed for Scalar operations",
            0,
        ),
    ] {
        let q = Engine::default()
            .compile(expression.as_bytes(), options, &control)
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, 1);
        provider.series[0].labels[0].1 = b"m".to_vec();
        let account = EngineAccounting::default().query();
        let mut sink = Transaction::default();
        let report = q.execute_request_reported_in(
            &provider,
            range(2000, 4000, 1000).into(),
            &control,
            &mut sink,
            &account,
        );
        assert!(
            matches!(&report.result,
            Err(ExecutionError::Evaluation(EvaluationError::Runtime(message))) if &message[..] == error.as_bytes()),
            "{expression} {:?}",
            report.result.as_ref().err()
        );
        assert_eq!(
            report
                .observations
                .statistics
                .samples
                .total_queryable_samples,
            credits,
            "{expression}"
        );
        assert_eq!((sink.commits, sink.aborts), (0, 1));
        provider.assert_closed();
        drop(report);
        account.snapshot().assert_memory_released();
    }
}

#[test]
fn failed_single_window_arithmetic_keeps_reads_and_stops_before_the_next_member() {
    let control = Control::default();
    let mut options = EngineOptions::default();
    options.parser.experimental_functions = true;
    let query = Engine::default()
        .compile(
            b"double_exponential_smoothing(counter_total[3s], 0, 0.5)",
            options,
            &control,
        )
        .unwrap();
    let mut provider = FixtureProvider::new(4, 1, 2);
    provider.series[1].source.fail_page = Some(0);
    let request = QueryRequest::Instant { time_ms: 4000 };
    let account = EngineAccounting::default().query();
    let report = query.collect_request_reported_in(&provider, request.into(), &control, &account);
    assert!(matches!(&report.result,
        Err(ExecutionError::Evaluation(EvaluationError::Runtime(message)))
        if message.starts_with(b"invalid smoothing factor")));
    let stats = report.observations.statistics.samples;
    assert_eq!((stats.samples_read, stats.total_queryable_samples), (3, 0));
    assert_eq!(report.observations.output_samples, 0);
    assert_eq!(
        provider.series[0]
            .source
            .counters
            .opened
            .load(Ordering::Relaxed),
        1
    );
    provider.assert_closed();
    drop(report);
    account.snapshot().assert_memory_released();
}
