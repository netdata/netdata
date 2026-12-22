// SPDX-License-Identifier: GPL-3.0-or-later
//! Parameters and windows of aggregations that are fixed by @ or read once.
use super::*;

// Expected bits: the pinned Prometheus oracle (`oracle --cases`) on the same series.
#[test]
fn aggregate_parameter_windows_keep_their_first_matrix_and_move_their_range() {
    fn p_sample(index: usize) -> Sample {
        let value = [1.0, 3.0, 4.0, 8.0][index];
        Sample {
            value: SampleValue::Float(value),
            ..crate::testing::test_storage::counter(index)
        }
    }
    let control = Control::default();
    let engine = Engine::default();
    // Go never preprocesses a parameter: the matrix is read at the first tick, and the
    // extrapolated range ends at each tick minus the offset that @ fixed at the first tick.
    let body = r#"(counter_total{instance="0"} * 0 or counter_total{instance="1"} * 0 + 10)"#;
    for (parameter, request, expected, info, statistics) in [
        (
            "rate(p[2s] @ 3)",
            range(3000, 5000, 1000),
            &[
                (3000, 0x3ff0_0000_0000_0000),
                (4000, 0x3ff0_0000_0000_0000),
                (5000, 0x3fd0_0000_0000_0000),
            ][..],
            true,
            (12, 10),
        ),
        (
            "rate(p[2s] @ 3)",
            QueryRequest::Instant { time_ms: 4000 },
            &[(4000, 0x3ff0_0000_0000_0000)][..],
            true,
            (4, 10),
        ),
        (
            "delta(p[2s] @ 2)",
            range(3000, 5000, 1000),
            &[
                (3000, 0x4010_0000_0000_0000),
                (4000, 0x4010_0000_0000_0000),
                (5000, 0x3ff0_0000_0000_0000),
            ][..],
            false,
            (12, 10),
        ),
        (
            "sum_over_time(p[2s] @ 3)",
            range(3000, 5000, 1000),
            &[
                (3000, 0x401c_0000_0000_0000),
                (4000, 0x401c_0000_0000_0000),
                (5000, 0x401c_0000_0000_0000),
            ][..],
            false,
            (12, 10),
        ),
    ] {
        let source = format!("quantile(scalar({parameter}) / 10, {body})");
        let query = engine
            .compile(source.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, 3);
        provider.series[2].labels[0].1 = b"p".to_vec();
        provider.series[2].source.sample = p_sample;
        let (answer, work, account) = collect_with_account(&query, &provider, request);
        assert_eq!(answer.series.len(), 1, "{source}");
        assert_eq!(floats(&answer.series[0]), expected, "{source}");
        let notes: Vec<_> = answer.annotations.iter().map(|note| note.kind).collect();
        let expected_notes = if info {
            vec![AnnotationKind::PossibleNonCounter]
        } else {
            vec![]
        };
        assert_eq!(notes, expected_notes, "{source}");
        // Each tick counts the two window samples and one sample per body selector. Each read
        // counts once: the two window samples and the four samples of each body series.
        let samples = work.statistics.samples;
        assert_eq!(
            (samples.total_queryable_samples, samples.samples_read),
            statistics,
            "{source}"
        );
        // The series share their counters: one cursor per body series, and one window reader
        // that later ticks replay.
        assert_eq!(
            provider.series[2]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed),
            3,
            "{source}"
        );
        // The info note is result memory until the answer is dropped.
        drop(answer);
        account.snapshot().assert_memory_released();
    }
    engine.accounting.snapshot().assert_memory_released();
}

// Expected bits: the pinned Prometheus oracle (`oracle --cases`) on the same series.
#[test]
fn aggregate_parameter_subqueries_fixed_with_at_keep_their_matrix_on_every_tick() {
    fn p_sample(index: usize) -> Sample {
        let value = [1.0, 3.0, 4.0, 8.0][index];
        Sample {
            value: SampleValue::Float(value),
            ..crate::testing::test_storage::counter(index)
        }
    }
    let control = Control::default();
    let engine = Engine::default();
    // Go reads the subquery's matrix at the first tick and calls the function on every tick;
    // a rate measures its range from each tick over the same points.
    let body = r#"(counter_total{instance="0"} * 0 or counter_total{instance="1"} * 0 + 10)"#;
    for (parameter, expected, info, statistics) in [
        (
            "scalar(sum_over_time(p[2s:500ms] @ 3)) / 100",
            [0x3ff1_9999_9999_999a; 3],
            false,
            (18, 11),
        ),
        (
            "scalar(rate(p[2s:500ms] @ 3)) / 10",
            [
                0x4000_0000_0000_0000,
                0x3ff4_0000_0000_0000,
                0x3fd0_0000_0000_0000,
            ],
            true,
            (18, 11),
        ),
        (
            "scalar(delta(p[2s:1s] @ 3)) / 10",
            [
                0x4000_0000_0000_0000,
                0x4000_0000_0000_0000,
                0x3fe0_0000_0000_0000,
            ],
            false,
            (12, 11),
        ),
    ] {
        let source = format!("quantile({parameter}, {body})");
        let query = engine
            .compile(source.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        for page in [1, 17, 1024] {
            let mut provider = FixtureProvider::new(4, page, 3);
            provider.series[2].labels[0].1 = b"p".to_vec();
            provider.series[2].source.sample = p_sample;
            provider.series[2].source.counters = Default::default();
            let (answer, work, account) =
                collect_with_account(&query, &provider, range(3000, 5000, 1000));
            // The inner subquery runs once: one read of p.
            assert_eq!(
                provider.series[2]
                    .source
                    .counters
                    .opened
                    .load(Ordering::Relaxed),
                1,
                "{source}"
            );
            assert_eq!(answer.series.len(), 1, "{source}");
            assert_eq!(
                floats(&answer.series[0]),
                [3000, 4000, 5000]
                    .into_iter()
                    .zip(expected)
                    .collect::<Vec<_>>(),
                "{source}"
            );
            let notes: Vec<_> = answer.annotations.iter().map(|note| note.kind).collect();
            let expected_notes = if info {
                vec![AnnotationKind::PossibleNonCounter]
            } else {
                vec![]
            };
            assert_eq!(notes, expected_notes, "{source}");
            let samples = work.statistics.samples;
            assert_eq!(
                (samples.total_queryable_samples, samples.samples_read),
                statistics,
                "{source}"
            );
            drop(answer);
            account.snapshot().assert_memory_released();
        }
    }
    // The kept matrix does not delay a cancellation: it lands on a later tick.
    fn p_long(index: usize) -> Sample {
        Sample {
            value: SampleValue::Float((index * index) as f64),
            ..crate::testing::test_storage::counter(index)
        }
    }
    let request = range(3000, 202_000, 1000);
    for source in [
        format!("quantile(scalar(rate(p[2s:500ms] @ 3)) / 10, {body})"),
        format!("quantile(scalar(sum_over_time(p[2s:500ms] @ 3)) / 100, {body})"),
    ] {
        for page in [1, 17, 1024] {
            let engine = Engine::default();
            let query = engine
                .compile(
                    source.as_bytes(),
                    EngineOptions::default(),
                    &Control::default(),
                )
                .unwrap();
            let mut provider = FixtureProvider::new(400, page, 3);
            provider.series[2].labels[0].1 = b"p".to_vec();
            provider.series[2].source.sample = p_long;
            // The kept matrix is one subquery window: the accounted peak does not grow with
            // the number of request ticks.
            let peak = |request| {
                let (answer, work) = collect(&query, &provider, request);
                assert!(!answer.series.is_empty(), "{source}");
                work.memory[MemoryKind::Workspace as usize].peak
            };
            assert_eq!(
                peak(range(3000, 5000, 1000)),
                peak(request),
                "{source}, page {page}"
            );
            let complete = query.collect_reported(&provider, request, &Control::default());
            assert!(complete.result.is_ok(), "{source}");
            let work = complete.observations.work;
            let samples = complete
                .observations
                .statistics
                .samples
                .total_queryable_samples;
            drop(complete);
            for remaining in [work / 2, work * 3 / 4] {
                let control = Control::default();
                let account = engine.accounting.query();
                let report = crate::testing::test_storage::interrupt_after_work(
                    &account,
                    &control,
                    remaining,
                    || query.collect_reported_in(&provider, request, &control, &account),
                );
                assert!(
                    matches!(
                        &report.result,
                        Err(ExecutionError::Evaluation(
                            EvaluationError::Interrupted(crate::storage::Interrupted::Cancelled)
                                | EvaluationError::Storage(StorageError::Interrupted(
                                    crate::storage::Interrupted::Cancelled
                                ))
                        ))
                    ),
                    "{source}, page {page}"
                );
                // Some ticks completed, and the rest did not run.
                let reached = report
                    .observations
                    .statistics
                    .samples
                    .total_queryable_samples;
                assert!(0 < reached && reached < samples, "{source}, page {page}");
                provider.assert_closed();
                drop(report);
                account.snapshot().assert_memory_released();
            }
            // A provider failure on a later tick, while the matrix is kept, releases it too.
            if page < 400 {
                provider.series[0].source.fail_position = Some(400 / page / 2);
                let account = engine.accounting.query();
                let report = query.collect_reported_in(&provider, request, &control, &account);
                assert!(
                    matches!(&report.result, Err(ExecutionError::Evaluation(
                        EvaluationError::Storage(StorageError::Provider(message))
                    )) if message.as_ref() == b"injected page failure"),
                    "{source}, page {page}"
                );
                let reached = report
                    .observations
                    .statistics
                    .samples
                    .total_queryable_samples;
                assert!(0 < reached && reached < samples, "{source}, page {page}");
                provider.assert_closed();
                drop(report);
                account.snapshot().assert_memory_released();
            }
            drop(query);
            engine.accounting.snapshot().assert_memory_released();
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

// Expected bits: the pinned Prometheus oracle (`oracle --cases`) on the same series.
#[test]
fn aggregated_anchored_and_smoothed_rates_use_their_extended_windows() {
    fn uneven(index: usize) -> Sample {
        let (time_ms, value) = [(500, 1.0), (1500, 2.0), (2500, 4.0), (3500, 5.0)][index];
        Sample {
            time_ms,
            value: SampleValue::Float(value),
            ..crate::testing::test_storage::counter(index)
        }
    }
    let control = Control::default();
    let engine = Engine::default();
    let mut options = EngineOptions::default();
    options.parser.extended_range_selectors = true;
    for (source, request, expected, statistics) in [
        (
            "sum(rate(counter_total[2s] anchored))",
            range(3000, 5000, 1000),
            &[
                (3000, 0x4008_0000_0000_0000),
                (4000, 0x4008_0000_0000_0000),
                (5000, 0x3ff0_0000_0000_0000),
            ][..],
            (22, 8),
        ),
        // The plain extrapolated rate sums to 2 here.
        (
            "sum(rate(counter_total[2s] anchored))",
            QueryRequest::Instant { time_ms: 4000 },
            &[(4000, 0x4008_0000_0000_0000)][..],
            (8, 8),
        ),
        (
            "sum(increase(counter_total[2s] smoothed))",
            range(3000, 5000, 1000),
            &[
                (3000, 0x4018_0000_0000_0000),
                (4000, 0x4010_0000_0000_0000),
                (5000, 0x3ff0_0000_0000_0000),
            ][..],
            (24, 8),
        ),
        (
            "sum(increase(counter_total[2s] smoothed))",
            QueryRequest::Instant { time_ms: 4000 },
            &[(4000, 0x4010_0000_0000_0000)][..],
            (8, 8),
        ),
    ] {
        let query = engine
            .compile(source.as_bytes(), options, &control)
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, 2);
        for series in &mut provider.series {
            series.source.sample = uneven;
        }
        let (answer, work) = collect(&query, &provider, request);
        assert!(answer.annotations.is_empty(), "{source}");
        assert_eq!(answer.series.len(), 1, "{source}");
        assert_eq!(floats(&answer.series[0]), expected, "{source}");
        // The same figures as the rate without the aggregation: each sample is read once.
        let samples = work.statistics.samples;
        assert_eq!(
            (samples.total_queryable_samples, samples.samples_read),
            statistics,
            "{source}"
        );
        // One cursor for each of the two series, which share their counters.
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed),
            2,
            "{source}"
        );
        drop(answer);
        work.assert_memory_released();
    }
    engine.accounting.snapshot().assert_memory_released();
}

// Expected bits: the pinned Prometheus oracle (`oracle --cases`) on the same series.
#[test]
fn aggregated_extended_windows_fixed_with_at_keep_their_extension() {
    fn uneven(index: usize) -> Sample {
        let (time_ms, value) = [(500, 1.0), (1500, 2.0), (2500, 4.0), (3500, 5.0)][index];
        Sample {
            time_ms,
            value: SampleValue::Float(value),
            ..crate::testing::test_storage::counter(index)
        }
    }
    let control = Control::default();
    let engine = Engine::default();
    let mut options = EngineOptions::default();
    options.parser.extended_range_selectors = true;
    // Without the modifier the same windows give 4, 8 and 1.
    for (source, value, statistics) in [
        (
            "sum(rate(counter_total[2s] anchored @ 3))",
            0x4008_0000_0000_0000,
            [(18, 6), (6, 6)],
        ),
        (
            "sum(increase(counter_total[2s] smoothed @ 3))",
            0x4018_0000_0000_0000,
            [(24, 8), (8, 8)],
        ),
        (
            "max(changes(counter_total[2s] anchored @ 3))",
            0x4000_0000_0000_0000,
            [(18, 6), (6, 6)],
        ),
    ] {
        let query = engine
            .compile(source.as_bytes(), options, &control)
            .unwrap();
        for (request, expected, statistics) in [
            (
                range(3000, 5000, 1000),
                &[(3000, value), (4000, value), (5000, value)][..],
                statistics[0],
            ),
            (
                QueryRequest::Instant { time_ms: 4000 },
                &[(4000, value)][..],
                statistics[1],
            ),
        ] {
            for page in [1, 17, 1024] {
                let mut provider = FixtureProvider::new(4, page, 2);
                for series in &mut provider.series {
                    series.source.sample = uneven;
                }
                let (answer, work) = collect(&query, &provider, request);
                assert!(answer.annotations.is_empty(), "{source}");
                assert_eq!(answer.series.len(), 1, "{source}");
                assert_eq!(floats(&answer.series[0]), expected, "{source}");
                let samples = work.statistics.samples;
                assert_eq!(
                    (samples.total_queryable_samples, samples.samples_read),
                    statistics,
                    "{source}"
                );
                // One read of each series at the fixed time.
                assert_eq!(
                    provider.series[0]
                        .source
                        .counters
                        .opened
                        .load(Ordering::Relaxed),
                    2,
                    "{source}"
                );
                drop(answer);
                work.assert_memory_released();
            }
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

// Expected bits: the pinned Prometheus oracle (`oracle --cases`) on the same series.
#[test]
fn aggregations_of_windows_fixed_with_at_but_not_wrapped_call_their_function_on_every_tick() {
    fn p_sample(index: usize) -> Sample {
        let value = [1.0, 3.0, 4.0, 8.0][index];
        Sample {
            value: SampleValue::Float(value),
            ..crate::testing::test_storage::counter(index)
        }
    }
    let control = Control::default();
    let engine = Engine::default();
    let mut options = EngineOptions::default();
    options.parser.extended_range_selectors = true;
    // Go wraps neither an aggregation parameter nor an @-unsafe call such as predict_linear: it
    // reads the matrix at the first tick and calls the function on every tick, so a rate
    // measures its range, and predict_linear predicts, from each tick.
    let body = r#"(counter_total{instance="0"} * 0 or counter_total{instance="1"} * 0 + 10)"#;
    let rate = format!("quantile(scalar(sum(rate(p[2s] @ 3))) / 10, {body})");
    let predict = "sum(predict_linear(p[2s] @ 3, 1))".to_string();
    let info = &[AnnotationKind::PossibleNonCounter][..];
    for (source, request, expected, notes, statistics) in [
        (
            rate.clone(),
            range(3000, 5000, 1000),
            &[
                (3000, 0x3ff0_0000_0000_0000),
                (4000, 0x3ff0_0000_0000_0000),
                (5000, 0x3fd0_0000_0000_0000),
            ][..],
            info,
            (12, 10),
        ),
        // Ticks before the @ time call the function too.
        (
            rate.clone(),
            range(1000, 3000, 1000),
            &[
                (1000, 0x3ff0_0000_0000_0000),
                (2000, 0x3ff0_0000_0000_0000),
                (3000, 0x3fd0_0000_0000_0000),
            ][..],
            info,
            (12, 8),
        ),
        (
            rate.clone(),
            QueryRequest::Instant { time_ms: 4000 },
            &[(4000, 0x3ff0_0000_0000_0000)][..],
            info,
            (4, 10),
        ),
        (
            format!("quantile(scalar(max(sum_over_time(p[2s] @ 3))) / 100, {body})"),
            range(3000, 5000, 1000),
            &[
                (3000, 0x3fe6_6666_6666_6667),
                (4000, 0x3fe6_6666_6666_6667),
                (5000, 0x3fe6_6666_6666_6667),
            ][..],
            &[][..],
            (12, 10),
        ),
        // The anchored range leaves the matrix at the last tick: no sample, a NaN quantile.
        (
            format!("quantile(scalar(sum(rate(p[2s] anchored @ 3))) / 10, {body})"),
            range(3000, 5000, 1000),
            &[
                (3000, 0x3ff8_0000_0000_0000),
                (4000, 0x3fe0_0000_0000_0000),
                (5000, 0x7ff8_0000_0000_0001),
            ][..],
            &[
                AnnotationKind::PossibleNonCounter,
                AnnotationKind::InvalidQuantile,
            ][..],
            (15, 11),
        ),
        (
            predict.clone(),
            range(3000, 5000, 1000),
            &[
                (3000, 0x4014_0000_0000_0000),
                (4000, 0x4018_0000_0000_0000),
                (5000, 0x401c_0000_0000_0000),
            ][..],
            &[][..],
            (6, 2),
        ),
        (
            predict.clone(),
            range(1000, 3000, 1000),
            &[
                (1000, 0x4008_0000_0000_0000),
                (2000, 0x4010_0000_0000_0000),
                (3000, 0x4014_0000_0000_0000),
            ][..],
            &[][..],
            (6, 2),
        ),
    ] {
        let query = engine
            .compile(source.as_bytes(), options, &control)
            .unwrap();
        for page in [1, 17, 1024] {
            let mut provider = FixtureProvider::new(4, page, 3);
            provider.series[2].labels[0].1 = b"p".to_vec();
            provider.series[2].source.sample = p_sample;
            let (answer, work, account) = collect_with_account(&query, &provider, request);
            assert_eq!(answer.series.len(), 1, "{source}");
            assert_eq!(floats(&answer.series[0]), expected, "{source}");
            let kinds: Vec<_> = answer.annotations.iter().map(|note| note.kind).collect();
            assert_eq!(kinds.len(), notes.len(), "{source}");
            assert!(notes.iter().all(|kind| kinds.contains(kind)), "{source}");
            let samples = work.statistics.samples;
            assert_eq!(
                (samples.total_queryable_samples, samples.samples_read),
                statistics,
                "{source}"
            );
            // The series share their counters: one cursor per body series, and one window
            // reader, read once and replayed from memory on later ticks.
            let counters = &provider.series[2].source.counters;
            assert_eq!(
                counters.opened.load(Ordering::Relaxed),
                if source.starts_with("sum") { 1 } else { 3 },
                "{source}"
            );
            drop(answer);
            account.snapshot().assert_memory_released();
        }
    }
    // A provider failure on the second member's read, after the first member's first tick. The
    // first member is drained through the last tick before the error wins: its 2 samples on
    // each of the 3 ticks are the failure's units. They already count every tick, so they are
    // not multiplied by the tick count as the one value of a step-invariant window is.
    let query = engine
        .compile(
            b"quantile(scalar(sum(rate(counter_total[2s] @ 3))) / 10, p)",
            options,
            &control,
        )
        .unwrap();
    for page in [1, 17] {
        let mut provider = FixtureProvider::new(4, page, 3);
        provider.series[2].labels[0].1 = b"p".to_vec();
        provider.series[2].source.sample = p_sample;
        // The page that holds the window's sample at 3 s.
        provider.series[1].source.fail_position = Some(2 / page);
        let account = engine.accounting.query();
        let report =
            query.collect_reported_in(&provider, range(3000, 5000, 1000), &control, &account);
        assert!(
            matches!(&report.result, Err(ExecutionError::Evaluation(
                EvaluationError::Storage(StorageError::Provider(message))
            )) if message.as_ref() == b"injected page failure"),
            "page {page}"
        );
        assert_eq!(
            report
                .observations
                .statistics
                .samples
                .total_queryable_samples,
            6,
            "page {page}"
        );
        provider.assert_closed();
        drop(report);
        account.snapshot().assert_memory_released();
    }
    drop(query);
    // The calls on later ticks stop when cancelled, and the kept windows do not grow with the
    // number of ticks.
    fn p_long(index: usize) -> Sample {
        Sample {
            value: SampleValue::Float((index * index) as f64),
            ..crate::testing::test_storage::counter(index)
        }
    }
    let request = range(3000, 202_000, 1000);
    for source in [
        format!("quantile(scalar(sum(rate(p[50s] @ 100))) / 10, {body})"),
        format!("quantile(scalar(sum(rate(p[50s] anchored @ 100))) / 10, {body})"),
        "sum(predict_linear(p[50s] @ 100, 1))".to_string(),
    ] {
        for page in [1, 17, 1024] {
            let engine = Engine::default();
            let query = engine
                .compile(source.as_bytes(), options, &Control::default())
                .unwrap();
            let mut provider = FixtureProvider::new(400, page, 3);
            provider.series[2].labels[0].1 = b"p".to_vec();
            provider.series[2].source.sample = p_long;
            let peak = |request| {
                let (answer, work) = collect(&query, &provider, request);
                assert!(!answer.series.is_empty(), "{source}");
                [MemoryKind::Workspace, MemoryKind::ProviderHeld]
                    .map(|kind| work.memory[kind as usize].peak)
            };
            assert_eq!(
                peak(range(3000, 5000, 1000)),
                peak(request),
                "{source}, page {page}"
            );
            let complete = query.collect_reported(&provider, request, &Control::default());
            assert!(complete.result.is_ok(), "{source}");
            let work = complete.observations.work;
            let samples = complete
                .observations
                .statistics
                .samples
                .total_queryable_samples;
            drop(complete);
            for remaining in [work / 2, work * 3 / 4] {
                let control = Control::default();
                let account = engine.accounting.query();
                let report = crate::testing::test_storage::interrupt_after_work(
                    &account,
                    &control,
                    remaining,
                    || query.collect_reported_in(&provider, request, &control, &account),
                );
                assert!(
                    matches!(
                        &report.result,
                        Err(ExecutionError::Evaluation(
                            EvaluationError::Interrupted(crate::storage::Interrupted::Cancelled)
                                | EvaluationError::Storage(StorageError::Interrupted(
                                    crate::storage::Interrupted::Cancelled
                                ))
                        ))
                    ),
                    "{source}, page {page}"
                );
                // Some ticks completed, and the rest did not run.
                let reached = report
                    .observations
                    .statistics
                    .samples
                    .total_queryable_samples;
                assert!(0 < reached && reached < samples, "{source}, page {page}");
                provider.assert_closed();
                drop(report);
                account.snapshot().assert_memory_released();
            }
            drop(query);
            engine.accounting.snapshot().assert_memory_released();
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

// Expected bits: the pinned Prometheus oracle (`oracle --cases`) on the same series.
#[test]
fn step_invariant_aggregates_evaluate_parameter_windows_once() {
    fn p_sample(index: usize) -> Sample {
        let value = [1.0, 3.0, 4.0, 8.0][index];
        Sample {
            value: SampleValue::Float(value),
            ..crate::testing::test_storage::counter(index)
        }
    }
    let control = Control::default();
    let engine = Engine::default();
    // Go evaluates a step-invariant aggregation, parameter included, only at its first tick, so
    // k stays 2 there; on later ticks this rate parameter would move its range and give k 1.25.
    let k = "scalar(rate(p[2s] @ 3)) + 1";
    let body = r#"(counter_total{instance="0"} * 0 or counter_total{instance="1"} * 0 + 10)"#;
    let ones: &[&[(i64, u64)]] = &[&[
        (3000, 0x3ff0_0000_0000_0000),
        (4000, 0x3ff0_0000_0000_0000),
        (5000, 0x3ff0_0000_0000_0000),
    ]];
    let fours = [
        (3000, 0x4010_0000_0000_0000),
        (4000, 0x4010_0000_0000_0000),
        (5000, 0x4010_0000_0000_0000),
    ];
    for (source, request, expected) in [
        (format!("topk({k}, vector(1))"), range(3000, 5000, 1000), ones),
        (
            format!("topk({k}, counter_total @ 4)"),
            range(3000, 5000, 1000),
            &[&fours[..], &fours[..]][..],
        ),
        // The outer quantile owns the nested parameter.
        (
            format!("quantile(scalar(topk({k}, p)) / 10, vector(1))"),
            range(3000, 5000, 1000),
            ones,
        ),
        // A subquery between the aggregation and the window runs on the grid of that one tick.
        (
            "topk(scalar(last_over_time(rate(p[2s] @ 3)[1s:1s])) + 1, vector(1))".to_owned(),
            range(3000, 5000, 1000),
            ones,
        ),
        (
            "quantile(scalar(max_over_time(rate(p[2s] @ 3)[2s:1s])) / 10, counter_total @ 4)"
                .to_owned(),
            range(3000, 5000, 1000),
            &[&fours[..]][..],
        ),
        // An aggregation over the window below that subquery calls its function on every tick
        // of the subquery's clock, also on one request tick and for predict_linear.
        (
            "topk(scalar(max_over_time(sum(rate(p[2s] @ 3))[2s:1s])) + 1, vector(1))".to_owned(),
            range(3000, 5000, 1000),
            ones,
        ),
        (
            "topk(scalar(max_over_time(sum(rate(p[2s] @ 3))[2s:1s])) + 1, vector(1))".to_owned(),
            QueryRequest::Instant { time_ms: 4000 },
            &[&[(4000, 0x3ff0_0000_0000_0000)][..]][..],
        ),
        (
            "topk(scalar(max_over_time(sum(predict_linear(p[2s] @ 3, 1))[2s:1s])), counter_total @ 4)"
                .to_owned(),
            range(3000, 5000, 1000),
            &[&fours[..], &fours[..]][..],
        ),
        // One tick evaluates the parameter once, as Go does.
        (
            format!("topk({k}, vector(1))"),
            QueryRequest::Instant { time_ms: 4000 },
            &[&[(4000, 0x3ff0_0000_0000_0000)][..]][..],
        ),
        // Without a subquery the aggregation over the window shares its owner's single tick:
        // it is evaluated once and repeated, as Go does.
        (
            "topk(scalar(sum(rate(p[2s] @ 3))) + 1, vector(1))".to_owned(),
            range(3000, 5000, 1000),
            ones,
        ),
        // The same subquery in a parameter of an aggregation that is not step-invariant.
        (
            format!("quantile(scalar(max_over_time(rate(p[2s] @ 3)[2s:1s])) / 10, {body})"),
            range(3000, 5000, 1000),
            &[&[
                (3000, 0x3ff0_0000_0000_0000),
                (4000, 0x3ff0_0000_0000_0000),
                (5000, 0x3fd0_0000_0000_0000),
            ][..]][..],
        ),
        // Go evaluates the parameter of an aggregation that is not step-invariant at each tick.
        (
            format!("topk({k}, {body})"),
            range(3000, 5000, 1000),
            &[
                &[(3000, 0), (4000, 0)][..],
                &[
                    (3000, 0x4024_0000_0000_0000),
                    (4000, 0x4024_0000_0000_0000),
                    (5000, 0x4024_0000_0000_0000),
                ][..],
            ][..],
        ),
        (
            format!("quantile(scalar(topk({k}, p)) / 10, {body})"),
            range(3000, 5000, 1000),
            &[&[
                (3000, 0x4010_0000_0000_0000),
                (4000, 0x4020_0000_0000_0000),
                (5000, 0x4020_0000_0000_0000),
            ][..]][..],
        ),
    ] {
        let query = engine
            .compile(source.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, 3);
        provider.series[2].labels[0].1 = b"p".to_vec();
        provider.series[2].source.sample = p_sample;
        let (answer, _) = collect(&query, &provider, request);
        let series: Vec<_> = answer.series.iter().map(floats).collect();
        assert_eq!(series, expected, "{source}");
        // predict_linear needs no counter.
        let notes: Vec<_> = answer.annotations.iter().map(|note| note.kind).collect();
        let counter = !source.contains("predict_linear");
        assert_eq!(notes.len(), usize::from(counter), "{source}");
        assert!(
            notes.iter().all(|kind| *kind == AnnotationKind::PossibleNonCounter),
            "{source}"
        );
    }
    engine.accounting.snapshot().assert_memory_released();
}

// Expected bits: the pinned Prometheus oracle (`oracle --cases`) on the same series.
#[test]
fn aggregate_parameter_windows_ignore_an_unresolved_start_or_end() {
    fn p_sample(index: usize) -> Sample {
        let value = [1.0, 3.0, 4.0, 8.0][index];
        Sample {
            value: SampleValue::Float(value),
            ..crate::testing::test_storage::counter(index)
        }
    }
    let control = Control::default();
    let engine = Engine::default();
    // Go resolves start() and end() while it preprocesses, which never visits a parameter:
    // there the window moves with the request as if it had no @.
    let body = r#"(counter_total{instance="0"} * 0 or counter_total{instance="1"} * 0 + 10)"#;
    for (parameter, expected, info, statistics) in [
        (
            "scalar(rate(p[2s] @ end())) / 10",
            [
                0x3ff8_0000_0000_0000,
                0x3ff0_0000_0000_0000,
                0x4010_0000_0000_0000,
            ],
            true,
            (12, 12),
        ),
        (
            "scalar(sum(increase(p[2s] @ start()))) / 100",
            [
                0x3fd3_3333_3333_3333,
                0x3fc9_9999_9999_999a,
                0x3fe9_9999_9999_999a,
            ],
            true,
            (12, 12),
        ),
        (
            "scalar(sum_over_time(p[2s] @ start())) / 100",
            [
                0x3fd9_9999_9999_999a,
                0x3fe6_6666_6666_6667,
                0x3ff3_3333_3333_3333,
            ],
            false,
            (12, 12),
        ),
    ] {
        let source = format!("quantile({parameter}, {body})");
        let query = engine
            .compile(source.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        for page in [1, 17, 1024] {
            let mut provider = FixtureProvider::new(4, page, 3);
            provider.series[2].labels[0].1 = b"p".to_vec();
            provider.series[2].source.sample = p_sample;
            provider.series[2].source.counters = Default::default();
            let (answer, work, account) =
                collect_with_account(&query, &provider, range(2000, 4000, 1000));
            // The moving window of the same query without @: one read of p.
            assert_eq!(
                provider.series[2]
                    .source
                    .counters
                    .opened
                    .load(Ordering::Relaxed),
                1,
                "{source}"
            );
            assert_eq!(answer.series.len(), 1, "{source}");
            assert_eq!(
                floats(&answer.series[0]),
                [2000, 3000, 4000]
                    .into_iter()
                    .zip(expected)
                    .collect::<Vec<_>>(),
                "{source}"
            );
            let notes: Vec<_> = answer.annotations.iter().map(|note| note.kind).collect();
            let expected_notes = if info {
                vec![AnnotationKind::PossibleNonCounter]
            } else {
                vec![]
            };
            assert_eq!(notes, expected_notes, "{source}");
            let samples = work.statistics.samples;
            assert_eq!(
                (samples.total_queryable_samples, samples.samples_read),
                statistics,
                "{source}"
            );
            drop(answer);
            account.snapshot().assert_memory_released();
        }
    }
    // A step-invariant aggregation evaluates its parameter once, also through a subquery: Go
    // answers 1 and 4 at each tick.
    let ones = [2000, 3000, 4000].map(|time| (time, 0x3ff0_0000_0000_0000));
    let fours = [2000, 3000, 4000].map(|time| (time, 0x4010_0000_0000_0000));
    for (source, request, expected) in [
        (
            "topk(scalar(rate(p[2s] @ end())) + 1, vector(1))",
            range(2000, 4000, 1000),
            &ones[..],
        ),
        (
            "quantile(scalar(max_over_time(rate(p[2s] @ start())[2s:1s])) / 10, counter_total @ 4)",
            range(2000, 4000, 1000),
            &fours[..],
        ),
        (
            "topk(scalar(rate(p[2s] @ end())) + 1, vector(1))",
            QueryRequest::Instant { time_ms: 4000 },
            &[(4000, 0x3ff0_0000_0000_0000)][..],
        ),
    ] {
        let query = engine
            .compile(source.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, 3);
        provider.series[2].labels[0].1 = b"p".to_vec();
        provider.series[2].source.sample = p_sample;
        let (answer, _) = collect(&query, &provider, request);
        let series: Vec<_> = answer.series.iter().map(floats).collect();
        assert_eq!(series, [expected], "{source}");
        let notes: Vec<_> = answer.annotations.iter().map(|note| note.kind).collect();
        assert_eq!(notes, [AnnotationKind::PossibleNonCounter], "{source}");
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn timestamp_reads_the_step_time_unless_its_argument_is_a_selector() {
    // Go takes a sample's own time only when timestamp()'s argument is a selector (engine.go
    // 2167-2174); otherwise rangeEval gives it the step time (4916). Preprocessing strips the
    // parentheses of call arguments but never visits an aggregation parameter (4610-4613), and
    // it keeps a unary plus. m{instance=i} is i at 0s to 2s; p is at 0.5s and 1.5s, so the
    // quantile of m is timestamp/2. Expected values: Prometheus v0.315.0 through the oracle.
    fn m0(index: usize) -> Sample {
        m(index, 0.0)
    }
    fn m1(index: usize) -> Sample {
        m(index, 1.0)
    }
    fn m2(index: usize) -> Sample {
        m(index, 2.0)
    }
    fn m(index: usize, value: f64) -> Sample {
        Sample {
            time_ms: index as i64 * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(value),
        }
    }
    fn p(index: usize) -> Sample {
        Sample {
            time_ms: 500 + index as i64 * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(index as f64 + 1.0),
        }
    }
    let instant = QueryRequest::Instant { time_ms: 2000 };
    let (half, three_quarters, one) = (0.5f64.to_bits(), 0.75f64.to_bits(), 1f64.to_bits());
    let cases: [(&str, QueryRequest, &[(i64, u64)]); 6] = [
        (
            "quantile(scalar(timestamp((p)))/4, m)",
            instant,
            &[(2000, one)],
        ),
        (
            "quantile(scalar(timestamp((p)))/4, m)",
            range(1000, 2000, 1000),
            &[(1000, half), (2000, one)],
        ),
        (
            "quantile(scalar(timestamp((p @ 0.5)))/4, m)",
            range(1000, 2000, 1000),
            &[(1000, half), (2000, one)],
        ),
        (
            "quantile(scalar(timestamp(p))/4, m)",
            instant,
            &[(2000, three_quarters)],
        ),
        ("timestamp(+p)", instant, &[(2000, 2f64.to_bits())]),
        ("timestamp((p))", instant, &[(2000, 1.5f64.to_bits())]),
    ];
    let control = Control::default();
    let engine = Engine::default();
    for page in [1, 17, 1024] {
        for (source, request, expected) in cases {
            let query = engine
                .compile(source.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let mut provider = FixtureProvider::new(3, page, 4);
            let samples: [fn(usize) -> Sample; 4] = [m0, m1, m2, p];
            for (index, member) in provider.series.iter_mut().enumerate() {
                member.labels[0].1 = if index == 3 { b"p" } else { b"m" }.to_vec();
                member.source.sample = samples[index];
            }
            provider.series[3].source.count = 2;
            let (answer, _, account) = collect_with_account(&query, &provider, request);
            let series: Vec<_> = answer.series.iter().map(floats).collect();
            assert_eq!(series, [expected], "{source}/{page}");
            drop(answer);
            account.snapshot().assert_memory_released();
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

// Expected bits and messages: the pinned Prometheus oracle (`oracle --cases`) on the same series.
#[test]
fn step_invariant_aggregates_evaluate_their_parameter_once_at_the_first_tick() {
    fn p_sample(index: usize) -> Sample {
        let value = [1.0, 3.0, 4.0, 8.0][index];
        Sample {
            value: SampleValue::Float(value),
            ..crate::testing::test_storage::counter(index)
        }
    }
    enum Expect {
        Series(
            &'static [&'static [(i64, u64)]],
            Option<(AnnotationKind, &'static str)>,
        ),
        Error(bool, &'static str),
    }
    const INF: u64 = 0x7ff0_0000_0000_0000;
    const FOUR: u64 = 0x4010_0000_0000_0000;
    let control = Control::default();
    let engine = Engine::default();
    let mut options = EngineOptions::default();
    options.parser.experimental_functions = true;
    // p is 1, 3, 4 and 8 at 1s to 4s. `p < 4` has no sample from 3s on, so its scalar is NaN.
    for (source, request, expected) in [
        // Go warns with the first tick's quantile, 3, and not the largest one, 8.
        (
            "quantile(scalar(p), vector(1))",
            range(2000, 4000, 1000),
            Expect::Series(
                &[&[(2000, INF), (3000, INF), (4000, INF)]],
                Some((AnnotationKind::InvalidQuantile, "got 3 ")),
            ),
        ),
        // Inside a subquery the first tick is the subquery's first tick, 2s.
        (
            "max_over_time(quantile(scalar(p), vector(1))[2s:1s])",
            range(3000, 5000, 1000),
            Expect::Series(
                &[&[(3000, INF), (4000, INF), (5000, INF)]],
                Some((AnnotationKind::InvalidQuantile, "got 3 ")),
            ),
        ),
        // The NaN of later ticks is never evaluated.
        (
            "topk(scalar(p < 4), counter_total @ 4)",
            range(2000, 4000, 1000),
            Expect::Series(
                &[
                    &[(2000, FOUR), (3000, FOUR), (4000, FOUR)],
                    &[(2000, FOUR), (3000, FOUR), (4000, FOUR)],
                ],
                None,
            ),
        ),
        (
            "max_over_time(topk(scalar(p < 4), vector(1))[2s:1s])",
            range(3000, 5000, 1000),
            Expect::Series(
                &[&[
                    (3000, 0x3ff0_0000_0000_0000),
                    (4000, 0x3ff0_0000_0000_0000),
                    (5000, 0x3ff0_0000_0000_0000),
                ]],
                None,
            ),
        ),
        // time() is read at the first tick too: -0.5 keeps one series and needs no warning.
        (
            "limit_ratio(time() - 2.5, counter_total @ 4)",
            range(2000, 4000, 1000),
            Expect::Series(&[&[(2000, FOUR), (3000, FOUR), (4000, FOUR)]], None),
        ),
        // A parenthesized matrix is evaluated on one tick, where Go's rate fails its conversion.
        (
            "quantile(scalar(rate((p[2s]))), vector(1))",
            range(3000, 5000, 1000),
            Expect::Error(
                true,
                "unexpected error: interface conversion: parser.Expr is *parser.ParenExpr, not *parser.MatrixSelector",
            ),
        ),
        // Aggregations that are not step-invariant, and one tick, see every tick's parameter.
        (
            "topk(scalar(p < 4), counter_total)",
            range(2000, 4000, 1000),
            Expect::Error(false, "Parameter value is NaN"),
        ),
        (
            "quantile(scalar(p), counter_total)",
            range(2000, 4000, 1000),
            Expect::Series(
                &[&[(2000, INF), (3000, INF), (4000, INF)]],
                Some((AnnotationKind::InvalidQuantile, "got 8 ")),
            ),
        ),
        (
            "topk(scalar(p < 4), counter_total @ 4)",
            QueryRequest::Instant { time_ms: 3000 },
            Expect::Error(false, "Parameter value is NaN"),
        ),
    ] {
        let query = engine
            .compile(source.as_bytes(), options, &control)
            .unwrap();
        for page in [1, 17, 1024] {
            let mut provider = FixtureProvider::new(4, page, 3);
            provider.series[2].labels[0].1 = b"p".to_vec();
            provider.series[2].source.sample = p_sample;
            match &expected {
                Expect::Series(series, note) => {
                    let (answer, _) = collect(&query, &provider, request);
                    let actual: Vec<_> = answer.series.iter().map(floats).collect();
                    assert_eq!(actual, *series, "{source}");
                    let notes: Vec<_> = answer
                        .annotations
                        .iter()
                        .map(|note| (note.kind, std::str::from_utf8(note.message).unwrap()))
                        .collect();
                    match note {
                        Some((kind, text)) => {
                            assert_eq!(notes.len(), 1, "{source}");
                            assert_eq!(notes[0].0, *kind, "{source}");
                            assert!(notes[0].1.contains(text), "{source}: {}", notes[0].1);
                        }
                        None => assert!(notes.is_empty(), "{source}"),
                    }
                }
                Expect::Error(wrapped, text) => {
                    let report = query.collect_reported(&provider, request, &control);
                    let message = match (&report.result, wrapped) {
                        (
                            Err(ExecutionError::Evaluation(EvaluationError::WrappedRuntime(
                                message,
                            ))),
                            true,
                        ) => &message[..],
                        (
                            Err(ExecutionError::Evaluation(EvaluationError::Runtime(message))),
                            false,
                        ) => &message[..],
                        (result, _) => panic!("{source}: unexpected result {result:?}"),
                    };
                    assert_eq!(message, text.as_bytes(), "{source}");
                    provider.assert_closed();
                }
            }
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

// The parameter of a step-invariant aggregation is read once, whatever the number of ticks.
#[test]
fn step_invariant_aggregate_parameters_are_read_once_and_stop_when_cancelled() {
    fn p_sample(index: usize) -> Sample {
        Sample {
            value: SampleValue::Float((index * index) as f64),
            ..crate::testing::test_storage::counter(index)
        }
    }
    let body = r#"(counter_total{instance="0"} * 0 or counter_total{instance="1"} * 0 + 10)"#;
    // (total queryable samples, samples read) on 3 and on 200 ticks. The parameter of a
    // step-invariant aggregation is read once. Go evaluates it once as well, reads its samples
    // once, and counts the single evaluation's total at every step (`engine.go`,
    // `StepInvariantExpr`), as the engine did when it evaluated the parameter at every tick.
    for (source, short, long) in [
        (
            "topk(scalar(rate(p[2s] @ 3)) + 1, vector(1))".to_owned(),
            (6, 2),
            (400, 2),
        ),
        // The fixed vector argument counts its two samples at every tick as well.
        (
            "quantile(scalar(sum_over_time(p[5s] @ 50)) / 1e6, counter_total @ 100)".to_owned(),
            (21, 205),
            (1400, 205),
        ),
        (
            "max_over_time(topk(scalar(p) + 1, vector(1))[2s:1s])".to_owned(),
            (6, 2),
            (400, 2),
        ),
        // Answered alike when the parameter was evaluated at every tick: the same totals. A moving
        // parameter read its new samples at every tick then (13 and 210 samples read).
        (
            "topk(scalar(p), counter_total @ 4)".to_owned(),
            (9, 11),
            (600, 11),
        ),
        (
            "quantile(scalar(p) / 100, counter_total @ 4)".to_owned(),
            (9, 11),
            (600, 11),
        ),
        (
            "topk(scalar(p @ 2), counter_total @ 4)".to_owned(),
            (9, 10),
            (600, 10),
        ),
        // Not step-invariant: the window is read again on every tick.
        (
            format!("topk(scalar(rate(p[2s] @ 3)) + 1, {body})"),
            (12, 12),
            (800, 406),
        ),
    ] {
        for page in [1, 17, 1024] {
            let engine = Engine::default();
            let query = engine
                .compile(
                    source.as_bytes(),
                    EngineOptions::default(),
                    &Control::default(),
                )
                .unwrap();
            let mut provider = FixtureProvider::new(400, page, 3);
            provider.series[2].labels[0].1 = b"p".to_vec();
            provider.series[2].source.sample = p_sample;
            for (request, expected) in [
                (range(3000, 5000, 1000), short),
                (range(3000, 202_000, 1000), long),
            ] {
                let (answer, work, account) = collect_with_account(&query, &provider, request);
                let samples = work.statistics.samples;
                assert_eq!(
                    (samples.total_queryable_samples, samples.samples_read),
                    expected,
                    "{source}, page {page}"
                );
                drop(answer);
                account.snapshot().assert_memory_released();
            }
            let request = range(3000, 202_000, 1000);
            let complete = query.collect_reported(&provider, request, &Control::default());
            assert!(complete.result.is_ok(), "{source}");
            let work = complete.observations.work;
            drop(complete);
            for remaining in [work / 4, work / 2, work * 3 / 4] {
                let control = Control::default();
                let account = engine.accounting.query();
                let report = crate::testing::test_storage::interrupt_after_work(
                    &account,
                    &control,
                    remaining,
                    || query.collect_reported_in(&provider, request, &control, &account),
                );
                assert!(
                    matches!(
                        &report.result,
                        Err(ExecutionError::Evaluation(
                            EvaluationError::Interrupted(crate::storage::Interrupted::Cancelled)
                                | EvaluationError::Storage(StorageError::Interrupted(
                                    crate::storage::Interrupted::Cancelled
                                ))
                        ))
                    ),
                    "{source}, page {page}"
                );
                provider.assert_closed();
                drop(report);
                account.snapshot().assert_memory_released();
            }
            drop(query);
            engine.accounting.snapshot().assert_memory_released();
        }
    }
    // Interrupts inside the parameter's single evaluation: its 400-sample window is the only
    // storage the query reads, and it is read before the first tick of the vector argument.
    let parameter = "scalar(sum_over_time(p[400s] @ 400))";
    let source = format!("topk({parameter} - 79000, vector(1))");
    let request = range(3000, 202_000, 1000);
    for page in [1, 17, 1024] {
        let engine = Engine::default();
        let provider = || {
            let mut provider = FixtureProvider::new(400, page, 3);
            provider.series[2].labels[0].1 = b"p".to_vec();
            provider.series[2].source.sample = p_sample;
            provider
        };
        let alone = engine
            .compile(
                parameter.as_bytes(),
                EngineOptions::default(),
                &Control::default(),
            )
            .unwrap();
        let alone_work = alone
            .collect_reported(
                &provider(),
                QueryRequest::Instant { time_ms: 3000 },
                &Control::default(),
            )
            .observations
            .work;
        drop(alone);
        let query = engine
            .compile(
                source.as_bytes(),
                EngineOptions::default(),
                &Control::default(),
            )
            .unwrap();
        let (answer, work, account) = collect_with_account(&query, &provider(), request);
        let samples = work.statistics.samples;
        assert_eq!(
            (samples.total_queryable_samples, samples.samples_read),
            (80_000, 400),
            "page {page}"
        );
        drop(answer);
        account.snapshot().assert_memory_released();
        for remaining in [alone_work / 2, alone_work * 3 / 4] {
            let provider = provider();
            let control = Control::default();
            let account = engine.accounting.query();
            let report = crate::testing::test_storage::interrupt_after_work(
                &account,
                &control,
                remaining,
                || query.collect_reported_in(&provider, request, &control, &account),
            );
            assert!(
                matches!(
                    &report.result,
                    Err(ExecutionError::Evaluation(
                        EvaluationError::Interrupted(crate::storage::Interrupted::Cancelled)
                            | EvaluationError::Storage(StorageError::Interrupted(
                                crate::storage::Interrupted::Cancelled
                            ))
                    ))
                ),
                "page {page}, after {remaining}"
            );
            // The parameter's window was being read when the work limit was reached.
            assert!(report.observations.samples_fetched > 0, "page {page}");
            assert!(report.observations.work < work.work / 4, "page {page}");
            provider.assert_closed();
            drop(report);
            account.snapshot().assert_memory_released();
        }
        drop(query);
        engine.accounting.snapshot().assert_memory_released();
    }
}

// Expected bits: the pinned Prometheus oracle (`oracle --cases`) on the same series.
#[test]
fn maps_above_a_recomputed_step_invariant_input_apply_at_every_tick() {
    fn p_sample(index: usize) -> Sample {
        let value = [1.0, 3.0, 4.0, 8.0][index];
        Sample {
            value: SampleValue::Float(value),
            ..crate::testing::test_storage::counter(index)
        }
    }
    let control = Control::default();
    let engine = Engine::default();
    let at = |value: u64| [1000, 2000, 3000].map(|time| (time, value));
    let two = at(0x4000_0000_0000_0000);
    let four = at(0x4010_0000_0000_0000);
    let six = at(0x4018_0000_0000_0000);
    let zero = at(0);
    let minus_one = at(0xbff0_0000_0000_0000);
    // Go evaluates each step-invariant expression once and repeats it. The engine recomputes an
    // aggregation over a number-literal input at every tick, so the map above it must too.
    for (source, expected) in [
        ("sum(vector(1)) * 2", &[&two[..]][..]),
        ("topk(2, vector(1)) * 2", &[&two[..]][..]),
        (
            "quantile(0.5, vector(1) or vector(2)) - 1",
            &[&zero[..]][..],
        ),
        ("-topk(2, vector(1))", &[&minus_one[..]][..]),
        ("sum(vector(1)) > 1", &[][..]),
        ("abs(sum(vector(1)) * 2) - 3", &[&minus_one[..]][..]),
        (
            r#"clamp_max(sum(vector(3)), scalar(counter_total{instance="0"} @ 2))"#,
            &[&two[..]][..],
        ),
        (r#"count_values("v", vector(1)) * 2"#, &[&two[..]][..]),
        (
            r#"label_replace(sum(vector(1)), "x", "y", "", "") * 2"#,
            &[&two[..]][..],
        ),
        // An aggregation over a binary operation, and a binary operation of aggregations.
        ("max(vector(1) + vector(2)) * 2", &[&six[..]][..]),
        ("(sum(vector(1)) + sum(vector(2))) * 2", &[&six[..]][..]),
        // The map inside a subquery, an aggregation and a binary operation.
        (
            "max_over_time((sum(vector(1)) * 2)[3s:1s])",
            &[&two[..]][..],
        ),
        ("sum(sum(vector(1)) * 2)", &[&two[..]][..]),
        (
            "sum(vector(1)) * 2 + on() group_left sum(counter_total)",
            &[&[
                (1000, 0x4010_0000_0000_0000),
                (2000, 0x4018_0000_0000_0000),
                (3000, 0x4020_0000_0000_0000),
            ][..]][..],
        ),
        // A binary operation keeps its output while both operands are fixed, so a map above it
        // repeats as well; a recomputed operand makes both recompute.
        ("(vector(1) or vector(2)) * 2", &[&two[..]][..]),
        (
            r#"(counter_total{instance="0"} @ 2 or vector(1)) * 2"#,
            &[&two[..], &four[..]][..],
        ),
    ] {
        let query = engine
            .compile(source.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        for page in [1, 17, 1024] {
            let mut provider = FixtureProvider::new(4, page, 3);
            provider.series[2].labels[0].1 = b"p".to_vec();
            provider.series[2].source.sample = p_sample;
            let (answer, _, account) =
                collect_with_account(&query, &provider, range(1000, 3000, 1000));
            let series: Vec<_> = answer.series.iter().map(floats).collect();
            assert_eq!(series, expected, "{source}, page {page}");
            assert!(answer.annotations.is_empty(), "{source}");
            drop(answer);
            account.snapshot().assert_memory_released();
        }
    }
    // The map's operand is recomputed at every tick of a long request, and so is the map:
    // cancellation stops it on a later tick.
    let source = "sum(vector(1)) * 2 + on() group_left sum(counter_total)";
    let request = range(3000, 202_000, 1000);
    for page in [1, 17, 1024] {
        let query = engine
            .compile(source.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let provider = FixtureProvider::new(400, page, 2);
        let complete = query.collect_reported(&provider, request, &Control::default());
        assert!(complete.result.is_ok(), "page {page}");
        let work = complete.observations.work;
        drop(complete);
        for remaining in [work / 2, work * 3 / 4] {
            let control = Control::default();
            let account = engine.accounting.query();
            let report = crate::testing::test_storage::interrupt_after_work(
                &account,
                &control,
                remaining,
                || query.collect_reported_in(&provider, request, &control, &account),
            );
            assert!(
                matches!(
                    &report.result,
                    Err(ExecutionError::Evaluation(
                        EvaluationError::Interrupted(crate::storage::Interrupted::Cancelled)
                            | EvaluationError::Storage(StorageError::Interrupted(
                                crate::storage::Interrupted::Cancelled
                            ))
                    ))
                ),
                "page {page}"
            );
            provider.assert_closed();
            drop(report);
            account.snapshot().assert_memory_released();
        }
        drop(query);
        engine.accounting.snapshot().assert_memory_released();
    }
    engine.accounting.snapshot().assert_memory_released();
}

// Expected bits: the pinned Prometheus oracle (`oracle --cases`) on the same series.
#[test]
fn maps_above_a_binary_operation_follow_whether_its_operands_repeat() {
    fn p_sample(index: usize) -> Sample {
        let value = [1.0, 3.0, 4.0, 8.0][index];
        Sample {
            value: SampleValue::Float(value),
            ..crate::testing::test_storage::counter(index)
        }
    }
    let control = Control::default();
    let engine = Engine::default();
    let ticks = range(1000, 3000, 1000);
    let at = |value: u64| [1000, 2000, 3000].map(|time| (time, value));
    let one = at(0x3ff0_0000_0000_0000);
    let two = at(0x4000_0000_0000_0000);
    let four = at(0x4010_0000_0000_0000);
    let eighteen = at(0x4032_0000_0000_0000);
    let doubled = [
        (1000, 0x4034_0000_0000_0000),
        (2000, 0x4040_0000_0000_0000),
        (3000, 0x4046_0000_0000_0000),
    ];
    // A binary operation keeps its output only while both operand roots repeat theirs. An
    // operand root recomputed at every tick over a fixed leaf makes the binary recompute, so the
    // map above it must too; two repeating roots over recomputed leaves make it repeat, so the
    // map above it must not apply twice.
    for (source, request, expected) in [
        (
            "(sum(counter_total @ 3 * time()) + sum(counter_total @ 2)) * 2",
            ticks,
            &[&doubled[..]][..],
        ),
        (
            r#"-(sum(counter_total{instance="0"} @ 3 * time()) + sum(p @ 2))"#,
            ticks,
            &[&[
                (1000, 0xc018_0000_0000_0000),
                (2000, 0xc022_0000_0000_0000),
                (3000, 0xc028_0000_0000_0000),
            ][..]][..],
        ),
        (
            "abs(sum(hour(counter_total @ 3)) - count(p @ 2))",
            ticks,
            &[&one[..]][..],
        ),
        (
            r#"(counter_total{instance="0"} @ 3 * time() + on() group_left sum(counter_total @ 2)) > bool 7"#,
            ticks,
            &[&[
                (1000, 0),
                (2000, 0x3ff0_0000_0000_0000),
                (3000, 0x3ff0_0000_0000_0000),
            ][..]][..],
        ),
        (
            "sum((sum(counter_total @ 3 * time()) + sum(counter_total @ 2)) * 2)",
            ticks,
            &[&doubled[..]][..],
        ),
        (
            "max_over_time(((sum(counter_total @ 3 * time()) + sum(counter_total @ 2)) * 2)[2s:1s])",
            ticks,
            &[&doubled[..]][..],
        ),
        (
            "-(sum(counter_total @ 3 * time()) + sum(counter_total @ 2))",
            QueryRequest::Instant { time_ms: 2000 },
            &[&[(2000, 0xc030_0000_0000_0000)][..]][..],
        ),
        (
            "(absent(sum(vector(1)) > 5) + absent(vector(1) > 5)) * 2",
            ticks,
            &[&four[..]][..],
        ),
        (
            "(absent(sum(vector(1)) > 5) or absent(vector(1) > 5)) * 2",
            ticks,
            &[&two[..]][..],
        ),
        // Both operand roots repeat over fixed leaves: the binary and the map repeat.
        (
            "(sum(counter_total @ 3) + sum(p @ 2)) * 2",
            ticks,
            &[&eighteen[..]][..],
        ),
    ] {
        let query = engine
            .compile(source.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        for page in [1, 17, 1024] {
            let mut provider = FixtureProvider::new(4, page, 3);
            provider.series[2].labels[0].1 = b"p".to_vec();
            provider.series[2].source.sample = p_sample;
            let (answer, _, account) = collect_with_account(&query, &provider, request);
            let series: Vec<_> = answer.series.iter().map(floats).collect();
            assert_eq!(series, expected, "{source}, page {page}");
            assert!(answer.annotations.is_empty(), "{source}");
            drop(answer);
            account.snapshot().assert_memory_released();
        }
    }
    // The binary now recomputes at every tick of a long request: cancellation stops it there.
    let source = "(sum(counter_total @ 3 * time()) + sum(counter_total @ 2)) * 2";
    let request = range(3000, 202_000, 1000);
    for page in [1, 17, 1024] {
        let query = engine
            .compile(source.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let provider = FixtureProvider::new(400, page, 2);
        let complete = query.collect_reported(&provider, request, &Control::default());
        assert!(complete.result.is_ok(), "page {page}");
        let work = complete.observations.work;
        drop(complete);
        for remaining in [work / 2, work * 3 / 4] {
            let control = Control::default();
            let account = engine.accounting.query();
            let report = crate::testing::test_storage::interrupt_after_work(
                &account,
                &control,
                remaining,
                || query.collect_reported_in(&provider, request, &control, &account),
            );
            assert!(
                matches!(
                    &report.result,
                    Err(ExecutionError::Evaluation(
                        EvaluationError::Interrupted(crate::storage::Interrupted::Cancelled)
                            | EvaluationError::Storage(StorageError::Interrupted(
                                crate::storage::Interrupted::Cancelled
                            ))
                    ))
                ),
                "page {page}"
            );
            provider.assert_closed();
            drop(report);
            account.snapshot().assert_memory_released();
        }
        drop(query);
        engine.accounting.snapshot().assert_memory_released();
    }
    engine.accounting.snapshot().assert_memory_released();
}

// Expected bits: the pinned Prometheus oracle (`oracle --cases`) on the same series.
#[test]
fn maps_above_a_step_invariant_absence_apply_at_every_tick() {
    fn p_sample(index: usize) -> Sample {
        let value = [1.0, 3.0, 4.0, 8.0][index];
        Sample {
            value: SampleValue::Float(value),
            ..crate::testing::test_storage::counter(index)
        }
    }
    let control = Control::default();
    let engine = Engine::default();
    let ticks = range(1000, 3000, 1000);
    let at = |value: u64| [1000, 2000, 3000].map(|time| (time, value));
    let zero = at(0);
    let two = at(0x4000_0000_0000_0000);
    let three = at(0x4008_0000_0000_0000);
    let minus_one = at(0xbff0_0000_0000_0000);
    // The absence of a step-invariant argument is marked fixed, so a map above it rewrites its
    // row once and repeats it: the absence must repeat that row instead of writing a new one.
    for (source, request, expected) in [
        ("absent(nonexistent @ 3) == bool 2", ticks, &[&zero[..]][..]),
        ("absent(nonexistent @ 3) * 3", ticks, &[&three[..]][..]),
        (
            "-absent_over_time(nonexistent[2s] @ 3)",
            ticks,
            &[&minus_one[..]][..],
        ),
        (
            r#"label_replace(absent(nonexistent @ 3), "a", "b", "", "") + 1"#,
            ticks,
            &[&two[..]][..],
        ),
        (
            "sort(absent(nonexistent @ 3) * scalar(p @ 2))",
            ticks,
            &[&three[..]][..],
        ),
        (
            "max_over_time((absent(nonexistent @ 3) * 2)[2s:1s])",
            ticks,
            &[&two[..]][..],
        ),
        (
            r#"sum(absent(counter_total{instance="0"} @ 3 > 100) * 2)"#,
            ticks,
            &[&two[..]][..],
        ),
        (
            "absent(nonexistent @ 3) == bool 2",
            QueryRequest::Instant { time_ms: 2000 },
            &[&[(2000, 0)][..]][..],
        ),
        // Controls: a moving absence recomputes with its map; a present argument stays empty.
        ("absent(nonexistent) * 2", ticks, &[&two[..]][..]),
        ("absent(counter_total @ 3) * 2", ticks, &[][..]),
    ] {
        let query = engine
            .compile(source.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        for page in [1, 17, 1024] {
            let mut provider = FixtureProvider::new(4, page, 3);
            provider.series[2].labels[0].1 = b"p".to_vec();
            provider.series[2].source.sample = p_sample;
            let (answer, _, account) = collect_with_account(&query, &provider, request);
            let series: Vec<_> = answer.series.iter().map(floats).collect();
            assert_eq!(series, expected, "{source}, page {page}");
            assert!(answer.annotations.is_empty(), "{source}");
            drop(answer);
            account.snapshot().assert_memory_released();
        }
        drop(query);
        engine.accounting.snapshot().assert_memory_released();
    }
    engine.accounting.snapshot().assert_memory_released();
}

// Expected bits: the pinned Prometheus oracle (`oracle --cases`) on the same series.
#[test]
fn maps_between_a_sort_and_a_window_fixed_with_at_apply_at_every_tick() {
    fn p_sample(index: usize) -> Sample {
        let value = [1.0, 3.0, 4.0, 8.0][index];
        Sample {
            value: SampleValue::Float(value),
            ..crate::testing::test_storage::counter(index)
        }
    }
    fn bucket<const RATE: usize>(index: usize) -> Sample {
        Sample {
            value: SampleValue::Float(((index + 1) * RATE) as f64),
            ..crate::testing::test_storage::counter(index)
        }
    }
    let control = Control::default();
    let engine = Engine::default();
    let ticks = range(1000, 3000, 1000);
    let points = |values: [u64; 3]| {
        [1000, 2000, 3000]
            .into_iter()
            .zip(values)
            .collect::<Vec<_>>()
    };
    let product = points([
        0x4008_0000_0000_0000,
        0x4022_0000_0000_0000,
        0x4028_0000_0000_0000,
    ]);
    let clamped = points([
        0x3ff0_0000_0000_0000,
        0x4008_0000_0000_0000,
        0x4008_0000_0000_0000,
    ]);
    // A window fixed with @ is evaluated once. The maps above it up to the first moving one are
    // fixed too; a sort or another whole-vector operator above them must not shift that boundary
    // onto the moving map, which would then repeat its first answer.
    let floats_rows: [(&str, Vec<Vec<(i64, u64)>>); 10] = [
        (
            r#"sort(last_over_time(counter_total{instance="0"}[2s] @ 3) * scalar(p))"#,
            vec![product.clone()],
        ),
        (
            "sort_desc(clamp(last_over_time(counter_total[2s] @ 3), 0, scalar(p)))",
            vec![clamped.clone(), clamped.clone()],
        ),
        (
            r#"sort(sort_desc(round(last_over_time(counter_total{instance="0"}[2s] @ 3), scalar(p))))"#,
            vec![points([
                0x4008_0000_0000_0000,
                0x4008_0000_0000_0000,
                0x4010_0000_0000_0000,
            ])],
        ),
        (
            r#"label_replace(sort(last_over_time(counter_total{instance="0"}[2s] @ 3) * scalar(p)), "a", "b", "", "")"#,
            vec![product.clone()],
        ),
        (
            r#"sort(last_over_time(counter_total{instance="0"}[2s] @ 3) * scalar(p)) * 2"#,
            vec![points([
                0x4018_0000_0000_0000,
                0x4032_0000_0000_0000,
                0x4038_0000_0000_0000,
            ])],
        ),
        (
            r#"sort(clamp(label_replace(last_over_time(counter_total{instance="0"}[2s] @ 3), "a", "b", "", ""), 0, scalar(p)))"#,
            vec![clamped.clone()],
        ),
        // A sort below the moving map is step-invariant and stays fixed.
        (
            r#"sort(clamp(sort_desc(last_over_time(counter_total{instance="0"}[2s] @ end())), 0, scalar(p)))"#,
            vec![clamped.clone()],
        ),
        // Controls: a map by time(), an instant selector with @, and a moving window.
        (
            r#"sort(last_over_time(counter_total{instance="0"}[2s] @ 4 offset 1s) - time())"#,
            vec![points([0x4000_0000_0000_0000, 0x3ff0_0000_0000_0000, 0])],
        ),
        (
            r#"sort(counter_total{instance="0"} @ 3 * scalar(p))"#,
            vec![product.clone()],
        ),
        (
            r#"sort(last_over_time(counter_total{instance="0"}[2s]) * scalar(p))"#,
            vec![points([
                0x3ff0_0000_0000_0000,
                0x4018_0000_0000_0000,
                0x4028_0000_0000_0000,
            ])],
        ),
    ];
    // Classic buckets 1, 2, +Inf whose rates have the ratio 1:3:4, and the quantile p / 10.
    let bucket_rows: [(&str, Vec<Vec<(i64, u64)>>); 2] = [
        (
            "sort(histogram_quantile(scalar(p) / 10, rate(counter_total[2s] @ 3)))",
            vec![points([
                0x3fd9_9999_9999_999a,
                0x3ff1_9999_9999_999a,
                0x3ff4_cccc_cccc_cccd,
            ])],
        ),
        (
            "sort(histogram_quantile(scalar(p) / 10, rate(counter_total[2s] @ 3)) * 2)",
            vec![points([
                0x3fe9_9999_9999_999a,
                0x4001_9999_9999_999a,
                0x4004_cccc_cccc_cccd,
            ])],
        ),
    ];
    for (rows, buckets) in [(&floats_rows[..], false), (&bucket_rows[..], true)] {
        for (source, expected) in rows {
            let query = engine
                .compile(source.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            for page in [1, 17, 1024] {
                let mut provider = FixtureProvider::new(4, page, if buckets { 4 } else { 3 });
                if buckets {
                    let bounds: [(&[u8], fn(usize) -> Sample); 3] = [
                        (b"1", bucket::<1>),
                        (b"2", bucket::<3>),
                        (b"+Inf", bucket::<4>),
                    ];
                    for (series, (bound, sample)) in provider.series.iter_mut().zip(bounds) {
                        series.labels[1] = (b"le".to_vec(), bound.to_vec());
                        series.labels.sort_by(|a, b| a.0.cmp(&b.0));
                        series.source.sample = sample;
                    }
                }
                let p = provider.series.len() - 1;
                provider.series[p].labels[0].1 = b"p".to_vec();
                provider.series[p].source.sample = p_sample;
                let (answer, _, account) = collect_with_account(&query, &provider, ticks);
                let series: Vec<_> = answer.series.iter().map(floats).collect();
                assert_eq!(&series, expected, "{source}, page {page}");
                assert_eq!(
                    answer
                        .annotations
                        .iter()
                        .map(|annotation| annotation.kind)
                        .collect::<Vec<_>>(),
                    [AnnotationKind::SortInRangeQuery],
                    "{source}"
                );
                drop(answer);
                account.snapshot().assert_memory_released();
            }
            drop(query);
            engine.accounting.snapshot().assert_memory_released();
        }
    }
    // The moving map recomputes at every tick of a long request: cancellation stops it on a
    // later tick.
    let source = r#"sort(last_over_time(counter_total{instance="0"}[2s] @ 3) * scalar(p))"#;
    let request = range(3000, 202_000, 1000);
    for page in [1, 17, 1024] {
        let query = engine
            .compile(source.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(400, page, 2);
        provider.series[1].labels[0].1 = b"p".to_vec();
        let complete = query.collect_reported(&provider, request, &Control::default());
        assert!(complete.result.is_ok(), "page {page}");
        let work = complete.observations.work;
        drop(complete);
        for remaining in [work / 2, work * 3 / 4] {
            let control = Control::default();
            let account = engine.accounting.query();
            let report = crate::testing::test_storage::interrupt_after_work(
                &account,
                &control,
                remaining,
                || query.collect_reported_in(&provider, request, &control, &account),
            );
            assert!(
                matches!(
                    &report.result,
                    Err(ExecutionError::Evaluation(
                        EvaluationError::Interrupted(crate::storage::Interrupted::Cancelled)
                            | EvaluationError::Storage(StorageError::Interrupted(
                                crate::storage::Interrupted::Cancelled
                            ))
                    ))
                ),
                "page {page}"
            );
            provider.assert_closed();
            drop(report);
            account.snapshot().assert_memory_released();
        }
        drop(query);
        engine.accounting.snapshot().assert_memory_released();
    }
    engine.accounting.snapshot().assert_memory_released();
}
