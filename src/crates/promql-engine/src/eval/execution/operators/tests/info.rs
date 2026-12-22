// SPDX-License-Identifier: GPL-3.0-or-later
//! info().
use super::*;

#[test]
fn instant_info_uses_source_time_and_preserves_or_drops_the_base_name() {
    let control = Control::default();
    let engine = Engine::default();
    for delayed in [false, true] {
        let options = EngineOptions {
            parser: ParserOptions {
                experimental_functions: true,
                ..Default::default()
            },
            delayed_name_removal: delayed,
            ..Default::default()
        };
        for (expr, name, value) in [
            ("info(metric @ 2)", true, 4.0_f64),
            ("info(metric * 2)", false, 8.0),
        ] {
            let query = engine.compile(expr.as_bytes(), options, &control).unwrap();
            let mut provider = binary_provider(1, 1, &[b"metric", b"target_info", b"target_info"]);
            provider.filter_selectors = true;
            provider.series[0].source.sample = |i| doubled_counter(i + 1);
            for (index, member) in provider.series.iter_mut().enumerate().skip(1) {
                member.labels[1].1 = b"0".to_vec();
                member.labels.push((
                    b"version".to_vec(),
                    if index == 1 {
                        b"old".to_vec()
                    } else {
                        b"new".to_vec()
                    },
                ));
            }
            provider.series[2].source.sample = |i| doubled_counter(i + 1);
            let time = if name { 900_000 } else { 2000 };
            let (answer, observations) =
                collect(&query, &provider, QueryRequest::Instant { time_ms: time });
            let [series] = &answer.series[..] else {
                panic!("one productive base series")
            };
            assert_eq!(floats(series), [(time, value.to_bits())]);
            assert!(
                series
                    .labels
                    .0
                    .iter()
                    .any(|label| &*label.name == b"version" && &*label.value == b"new")
            );
            assert_eq!(
                series
                    .labels
                    .0
                    .iter()
                    .any(|label| &*label.name == b"__name__"),
                name
            );
            // The one base sample and both elected info floats participate; the later info timestamp wins.
            assert_eq!(observations.statistics.samples.total_queryable_samples, 3);
            drop(answer);
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn range_info_keeps_a_carried_base_and_credits_the_selected_candidates() {
    let engine = Engine::default();
    let options = EngineOptions {
        parser: ParserOptions {
            experimental_functions: true,
            ..Default::default()
        },
        ..Default::default()
    };
    let mut provider = binary_provider(
        1,
        1,
        &[b"metric", b"target_info", b"target_info", b"target_info"],
    );
    provider.filter_selectors = true;
    for (index, tag) in [(1, b"old".as_slice()), (2, b"new")] {
        provider.series[index].labels[1].1 = b"0".to_vec();
        provider.series[index]
            .labels
            .push((b"version".to_vec(), tag.to_vec()));
    }
    provider.series[2].source.sample = |i| doubled_counter(i + 1);
    // This histogram belongs to an instance the base never selects.
    provider.series[3].source.sample = native_counter;
    let query = engine
        .compile(b"info(metric)", options, &Control::default())
        .unwrap();
    let (answer, cost) = collect(&query, &provider, range(1000, 3000, 1000));
    assert_eq!(answer.series.len(), 2);
    for series in &answer.series {
        let version = series
            .labels
            .0
            .iter()
            .find(|label| &*label.name == b"version")
            .unwrap();
        let times: &[i64] = match &*version.value {
            b"old" => &[1000],
            b"new" => &[2000, 3000],
            other => panic!("unexpected version {other:?}"),
        };
        assert_eq!(
            floats(series),
            times
                .iter()
                .map(|&t| (t, 1.0_f64.to_bits()))
                .collect::<Vec<_>>()
        );
    }
    // The base and old info point participate at all three ticks; the new info point at two.
    assert_eq!(cost.statistics.samples.total_queryable_samples, 3 + 3 + 2);
    drop((query, answer));
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn range_info_checks_candidate_errors_against_the_completed_base() {
    let engine = Engine::default();
    let options = EngineOptions {
        parser: ParserOptions {
            experimental_functions: true,
            ..Default::default()
        },
        ..Default::default()
    };
    let control = Control::default();
    let query = engine.compile(b"info(metric)", options, &control).unwrap();
    for late_base in [false, true] {
        for open_fault in [false, true] {
            let mut provider = binary_provider(1, 1, &[b"metric", b"metric", b"target_info"]);
            provider.filter_selectors = true;
            provider.series[1].source.sample = if late_base {
                |i| doubled_counter(i + 1)
            } else {
                |_| Sample {
                    time_ms: 2000,
                    start_time_ms: 0,
                    value: SampleValue::Float(f64::from_bits(STALE_NAN_BITS)),
                }
            };
            provider.series[2].labels[1].1 = b"1".to_vec();
            provider.series[2].source.sample = native_counter;
            provider.series[2].source.fail_open = open_fault;
            let mut sink = Transaction::default();
            let report =
                query.execute_reported(&provider, range(1000, 2000, 1000), &control, &mut sink);
            if late_base {
                if open_fault {
                    assert!(
                        matches!(
                            report.result,
                            Err(ExecutionError::Evaluation(EvaluationError::Storage(
                                StorageError::Provider(_)
                            )))
                        ),
                        "{:?}",
                        report.result
                    );
                } else {
                    assert!(
                        matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Runtime(message))) if message.starts_with(b"this should be an info metric, with float samples:")),
                        "{:?}",
                        report.result
                    );
                }
                assert_eq!((sink.commits, sink.aborts), (0, 1));
            } else {
                report.result.unwrap();
                assert_eq!((sink.commits, sink.aborts), (1, 0));
            }
            // Instance 0 appears twice. Instance 1 first appears at the final tick, if at all.
            // Go rejects an info histogram before charging it, and an unopened series contributes zero.
            assert_eq!(
                report
                    .observations
                    .statistics
                    .samples
                    .total_queryable_samples,
                2 + u64::from(late_base)
            );
            provider.assert_closed();
        }
    }
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn range_info_builds_identifying_patterns_before_charging_candidates() {
    let engine = Engine::default();
    let control = Control::default();
    let options = EngineOptions {
        parser: ParserOptions {
            experimental_functions: true,
            ..Default::default()
        },
        ..Default::default()
    };
    let query = engine.compile(b"info(metric)", options, &control).unwrap();
    let mut provider = binary_provider(1, 1, &[b"metric", b"target_info"]);
    provider.filter_selectors = true;
    for member in &mut provider.series {
        member.labels[1].1 = vec![0xff, b'+'];
    }
    provider.series[1].source.sample = native_counter;
    let mut sink = Transaction::default();
    let report = query.execute_reported(&provider, range(1000, 2000, 1000), &control, &mut sink);
    // infoIdentifyingMatcherSets quotes '+' before compiling the whole sorted pattern.
    assert!(
        matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Regex(message))) if &message[..] == b"error parsing regexp: invalid UTF-8: `\xff\\+`"),
        "{:?}",
        report.result
    );
    assert_eq!(
        report
            .observations
            .statistics
            .samples
            .total_queryable_samples,
        2
    );
    assert_eq!((sink.commits, sink.aborts), (0, 1));
    provider.assert_closed();
    drop((query, report));
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn instant_info_reads_all_candidates_before_reporting_a_timestamp_conflict() {
    let control = Control::default();
    let engine = Engine::default();
    let settings = EngineOptions {
        parser: ParserOptions {
            experimental_functions: true,
            ..Default::default()
        },
        ..Default::default()
    };
    let query = engine.compile(b"info(metric)", settings, &control).unwrap();
    for histogram in [false, true] {
        let mut provider = binary_provider(
            1,
            1,
            &[b"metric", b"target_info", b"target_info", b"target_info"],
        );
        provider.filter_selectors = true;
        for (index, series) in provider.series.iter_mut().enumerate().skip(1) {
            series.labels[1].1 = b"0".to_vec();
            series
                .labels
                .push((b"revision".to_vec(), index.to_string().into_bytes()));
        }
        if histogram {
            provider.series[3].source.sample = native_counter;
        }
        let mut sink = Transaction::default();
        let report = query.execute_reported(
            &provider,
            QueryRequest::Instant { time_ms: 1000 },
            &control,
            &mut sink,
        );
        let prefix: &[u8] = if histogram {
            b"this should be an info metric, with float samples:"
        } else {
            b"found duplicate series for info metric:"
        };
        assert!(
            matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Runtime(message))) if message.starts_with(prefix)),
            "{:?}",
            report.result
        );
        assert_eq!(
            report
                .observations
                .statistics
                .samples
                .total_queryable_samples,
            if histogram { 3 } else { 4 }
        );
        assert_eq!((sink.commits, sink.aborts), (0, 1));
        provider.assert_closed();
    }
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn aggregate_groups_the_enriched_instant_row() {
    let engine = Engine::default();
    let opts = EngineOptions {
        parser: ParserOptions {
            experimental_functions: true,
            ..Default::default()
        },
        ..Default::default()
    };
    let mut provider = binary_provider(1, 1, &[b"metric", b"target_info"]);
    provider.filter_selectors = true;
    provider.series[1].labels[1].1 = b"0".to_vec();
    provider.series[1]
        .labels
        .push((b"version".to_vec(), b"new".to_vec()));
    for (expr, keep) in [
        ("sum(info(metric))", false),
        ("sum by(version)(info(metric))", true),
    ] {
        let query = engine
            .compile(expr.as_bytes(), opts, &Control::default())
            .unwrap();
        let (answer, cost) = collect(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
        let [series] = &answer.series[..] else {
            panic!("one base value")
        };
        assert_eq!(floats(series), [(1000, 1.0_f64.to_bits())]);
        let labels: Vec<_> = series
            .labels
            .0
            .iter()
            .map(|l| (&l.name[..], &l.value[..]))
            .collect();
        assert_eq!(
            labels,
            if keep {
                vec![(&b"version"[..], &b"new"[..])]
            } else {
                vec![]
            }
        );
        assert_eq!(cost.statistics.samples.total_queryable_samples, 2);
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn instant_info_uses_the_absent_rows_identifying_labels_and_reference_time() {
    let engine = Engine::default();
    let opts = EngineOptions {
        parser: ParserOptions {
            experimental_functions: true,
            ..Default::default()
        },
        ..Default::default()
    };
    const FAR: i64 = (1_i64 << 53) + 2;
    for (reference, far) in [("2", false), ("9007199254740.994", true)] {
        let expr = format!(r#"info(absent(missing{{instance="0",job="worker"}} @ {reference}))"#);
        let query = engine
            .compile(expr.as_bytes(), opts, &Control::default())
            .unwrap();
        let mut provider = binary_provider(1, 1, &[b"target_info"]);
        provider.filter_selectors = true;
        provider.series[0].source.sample = if far {
            |_| Sample {
                time_ms: FAR,
                start_time_ms: 0,
                value: SampleValue::Float(1.),
            }
        } else {
            |_| Sample {
                time_ms: 2000,
                start_time_ms: 0,
                value: SampleValue::Float(1.),
            }
        };
        provider.series[0]
            .labels
            .push((b"version".to_vec(), b"new".to_vec()));
        let (answer, cost) = collect(&query, &provider, QueryRequest::Instant { time_ms: 0 });
        let [series] = &answer.series[..] else {
            panic!("absent produces one row")
        };
        assert_eq!(floats(series), [(0, 1.0_f64.to_bits())]);
        assert!(
            series
                .labels
                .0
                .iter()
                .any(|l| &*l.name == b"version" && &*l.value == b"new")
        );
        assert_eq!(cost.statistics.samples.total_queryable_samples, 1);
        drop((answer, query));
        cost.assert_memory_released();
    }
}
