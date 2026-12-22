// SPDX-License-Identifier: GPL-3.0-or-later
//! Selectors, fixed by @ or moving, and the functions over them: when they are evaluated, reads and faults.
use super::*;
use crate::testing::test_storage::counter;

#[derive(Default)]
struct Sink {
    points: Vec<(i64, u64)>,
    committed: bool,
    aborted: bool,
}

impl OutputSink for Sink {
    fn begin(&mut self, _: OutputHeader) -> Result<(), AccountedVec<u8>> {
        Ok(())
    }

    fn chunk(&mut self, chunk: OutputChunk<'_>) -> Result<(), AccountedVec<u8>> {
        if let OutputChunk::Series { labels, points, .. } = chunk {
            assert!(labels.iter().all(|label| label.name != b"__name__"));
            for point in points {
                let SampleValueRef::Float(value) = point.value else {
                    panic!("expected clock output");
                };
                self.points.push((point.time_ms, value.to_bits()));
            }
        }
        Ok(())
    }

    fn commit(&mut self, _: &QueryObservations) -> Result<(), AccountedVec<u8>> {
        self.committed = true;
        Ok(())
    }

    fn abort(&mut self) {
        self.aborted = true;
    }
}

#[test]
fn label_preflight_releases_unchanged_label_bytes_before_sampling() {
    let control = Control::default();
    let engine = Engine::default();
    let query = engine
        .compile(
            br#"label_replace(label_join(counter_total, "row", "/", "job", "instance"), "copy", "$1", "row", "(.*)")"#,
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let members = 64;
    let widths = [1, 8192];
    let peaks = widths.map(|width| {
        let mut provider = FixtureProvider::new(0, 1, members);
        for row in &mut provider.series {
            row.labels.push((b"padding".to_vec(), vec![b'x'; width]));
        }
        let report =
            query.collect_reported(&provider, QueryRequest::Instant { time_ms: 1000 }, &control);
        assert!(report.result.unwrap().series.is_empty());
        provider.assert_closed();
        report.observations.memory[MemoryKind::Workspace as usize].peak
    });
    // Keeping every member's unchanged field would add at least this entire payload.
    let roster_growth = members * (widths[1] - widths[0]);
    assert!(
        peaks[1].saturating_sub(peaks[0]) < roster_growth as u64 / 2,
        "{peaks:?}"
    );
}

#[test]
fn label_calls_preserve_selector_values_and_rewrite_each_fixed_or_moving_member() {
    let engine = Engine::default();
    let control = Control::default();
    for (selector, values) in [
        ("counter_total", [3.0_f64, 4.0, 5.0]),
        ("counter_total @ 2", [2.0_f64; 3]),
    ] {
        let expression = format!(
            r#"label_replace(label_join({selector}, "row", "/", "job", "instance"), "__name__", "$1", "row", "(.*)")"#
        );
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let provider = FixtureProvider::new(8, 1, 2);
        let report = query.collect_reported(
            &provider,
            QueryRequest::Range {
                start_ms: 3000,
                end_ms: 5000,
                step_ms: 1000,
            },
            &control,
        );
        let answer = report.result.unwrap();
        assert_eq!(answer.series.len(), 2);
        for (ordinal, row) in answer.series.iter().enumerate() {
            let key = format!("worker/{ordinal}");
            for name in [b"__name__".as_slice(), b"row"] {
                let label = row
                    .labels
                    .0
                    .iter()
                    .find(|label| &label.name[..] == name)
                    .unwrap();
                assert_eq!(&label.value[..], key.as_bytes());
            }
            assert_eq!(row.points.len(), values.len());
            for (i, (point, expected)) in row.points.iter().zip(values).enumerate() {
                assert_eq!(point.time_ms, 3000 + i as i64 * 1000);
                assert!(
                    matches!(point.value, crate::model::result::OwnedValue::Float(v) if v.to_bits() == expected.to_bits())
                );
            }
        }
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed),
            2
        );
        provider.assert_closed();
        drop((answer, query));
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn a_fixed_literal_map_preserves_filter_values_and_repeats_one_physical_result() {
    let engine = Engine::default();
    let control = Control::default();
    let request = QueryRequest::Range {
        start_ms: 7000,
        end_ms: 10000,
        step_ms: 1000,
    };
    for (expr, expected, keep_name) in [
        ("3 < counter_total @ 4", 4.0_f64, true),
        ("counter_total @ 4 < bool 3", 0.0, false),
        ("(-2) * last_over_time(counter_total[3s] @ 4)", -8.0, false),
    ] {
        let query = engine
            .compile(expr.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let provider = FixtureProvider::new(8, 1, 2);
        let output = query
            .collect_reported(&provider, request, &control)
            .result
            .unwrap();
        assert_eq!(output.series.len(), 2);
        for series in &output.series {
            assert_eq!(
                series
                    .labels
                    .0
                    .iter()
                    .any(|label| &label.name[..] == b"__name__"),
                keep_name
            );
            assert_eq!(series.points.len(), 4);
            for (i, p) in series.points.iter().enumerate() {
                assert_eq!(p.time_ms, 7000 + i as i64 * 1000);
                assert!(
                    matches!(p.value, crate::model::result::OwnedValue::Float(v) if v.to_bits() == expected.to_bits())
                );
            }
        }
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed),
            2
        );
        provider.assert_closed();
    }
}

#[test]
fn a_fixed_value_map_reads_each_member_once_and_uses_the_request_output_clock() {
    let control = Control::default();
    let query = Engine::default()
        .compile(
            b"abs(counter_total @ 2 offset 500ms)",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let request = QueryRequest::Range {
        start_ms: 6000,
        end_ms: 8399,
        step_ms: 750,
    };
    let provider = FixtureProvider::new(8, 1, 2);
    let mut sink = Sink::default();
    let report = query.execute_reported(&provider, request, &control, &mut sink);
    report.result.unwrap();
    assert!(sink.committed);
    let row = [6000, 6750, 7500, 8250].map(|t| (t, 1.0_f64.to_bits()));
    assert_eq!(sink.points, row.repeat(2));
    let samples = report.observations.statistics.samples;
    assert_eq!(
        (samples.samples_read, samples.total_queryable_samples),
        (2, 8)
    );
    assert_eq!(
        provider.series[0]
            .source
            .counters
            .opened
            .load(Ordering::Relaxed),
        2
    );
    provider.assert_closed();
    report.observations.assert_memory_released();
}

#[test]
fn a_fixed_direct_clock_uses_the_raw_lookup_and_counts_one_read() {
    let control = Control::default();
    for (expression, expected) in [
        ("timestamp(counter_total @ 4 offset -1s)", 4.0_f64),
        ("abs(start_timestamp(counter_total @ 4 offset -1s))", 1.5),
    ] {
        let query = Engine::default()
            .compile(
                expression.as_bytes(),
                EngineOptions {
                    parser: ParserOptions {
                        experimental_functions: true,
                        ..ParserOptions::default()
                    },
                    lookback_ms: 2000,
                    start_timestamps: true,
                    ..EngineOptions::default()
                },
                &control,
            )
            .unwrap();
        let mut provider = FixtureProvider::new(8, 2, 1);
        provider.series[0].source.sample = |index| Sample {
            start_time_ms: 1500,
            ..counter(index)
        };
        let mut sink = Sink::default();
        let report = query.execute_reported(
            &provider,
            QueryRequest::Range {
                start_ms: 8200,
                end_ms: 11350,
                step_ms: 1000,
            },
            &control,
            &mut sink,
        );
        report.result.unwrap();
        assert!(sink.committed);
        assert_eq!(
            sink.points,
            [8200, 9200, 10200, 11200].map(|t| (t, expected.to_bits()))
        );
        let samples = report.observations.statistics.samples;
        assert_eq!(
            (samples.samples_read, samples.total_queryable_samples),
            (1, 4)
        );
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed),
            1
        );
        provider.assert_closed();
        report.observations.assert_memory_released();
    }
}

#[test]
fn request_clock_maps_evaluate_after_the_fixed_child() {
    let control = Control::default();
    let ticks = [59_000, 90_000, 121_000];
    // The fixed lookup selects one sample, a float or a histogram of 11 units.
    for (expression, histogram, expected, reads, logical_units) in [
        (
            "minute(timestamp(abs(counter_total @ 8)))",
            false,
            Some([0.0, 1.0, 2.0]),
            1,
            3,
        ),
        ("timestamp(abs(counter_total @ 8))", true, None, 11, 33),
        ("minute(counter_total @ 8)", true, None, 11, 33),
        (
            "timestamp(timestamp(counter_total @ 8))",
            true,
            Some([59.0, 90.0, 121.0]),
            1,
            3,
        ),
    ] {
        let query = Engine::default()
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(10, 4, 1);
        if histogram {
            provider.series[0].source.sample = |i| Sample {
                value: crate::testing::samples::SampleValue::FloatHistogram(Default::default()),
                ..counter(i)
            };
        }
        let mut sink = Sink::default();
        let report = query.execute_reported(
            &provider,
            QueryRequest::Range {
                start_ms: ticks[0],
                end_ms: ticks[2],
                step_ms: 31_000,
            },
            &control,
            &mut sink,
        );
        report.result.unwrap();
        assert!(sink.committed);
        let want: Vec<_> = expected
            .into_iter()
            .flat_map(|row: [f64; 3]| ticks.into_iter().zip(row.map(f64::to_bits)))
            .collect();
        assert_eq!(sink.points, want, "{expression}");
        let samples = report.observations.statistics.samples;
        assert_eq!(samples.samples_read, reads);
        assert_eq!(samples.total_queryable_samples, logical_units);
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed),
            1
        );
        provider.assert_closed();
        report.observations.assert_memory_released();
    }
}

#[test]
fn fixed_clock_faults_follow_the_lookup_and_the_original_storage_bounds() {
    let control = Control::default();
    // The single page stays pinned, so the read past 3s that the lookup at 4s offset 1s makes finds the end
    // of the data without a page acquisition: its fault is the terminal one. The exact hit at 3 makes no
    // terminal read, so the same fault leaves it untouched.
    for (reference, fail_page, fail_terminal, succeeds) in [
        ("3", 1, true, true),
        ("4 offset 1s", 1, true, false),
        ("4 offset -8s", 0, false, false),
    ] {
        let query = Engine::default()
            .compile(
                format!("timestamp(counter_total @ {reference})").as_bytes(),
                EngineOptions {
                    lookback_ms: 3000,
                    ..EngineOptions::default()
                },
                &control,
            )
            .unwrap();
        let mut provider = FixtureProvider::new(16, 16, 1);
        provider.series[0].source.fail_page = Some(fail_page);
        provider.series[0].source.fail_terminal = fail_terminal;
        let mut sink = Sink::default();
        let report = query.execute_reported(
            &provider,
            QueryRequest::Instant { time_ms: 15_000 },
            &control,
            &mut sink,
        );
        if succeeds {
            report.result.unwrap();
            assert_eq!(sink.points, [(15_000, 3.0_f64.to_bits())]);
            report.observations.assert_memory_released();
        } else {
            assert!(matches!(
                report.result,
                Err(ExecutionError::Evaluation(EvaluationError::Storage(
                    StorageError::Provider(_)
                )))
            ));
            assert!(sink.aborted && sink.points.is_empty());
            report.assert_retained_callback_error_memory();
        }
        provider.assert_closed();
    }
}

#[test]
fn a_fixed_request_boundary_uses_the_requested_time_even_between_output_ticks() {
    fn sample(i: usize) -> Sample {
        Sample {
            time_ms: [1000, 2000, 3000, 4000, 4250][i],
            ..counter(i)
        }
    }
    let control = Control::default();
    let engine = Engine::default();
    let request = QueryRequest::Range {
        start_ms: 1000,
        end_ms: 4250,
        step_ms: 1000,
    };
    for (reference, expected) in [
        ("start()", 1.0_f64),
        ("end()", 5.0),
        ("end() offset 250ms", 4.0),
    ] {
        let query = engine
            .compile(
                format!("abs(counter_total @ {reference})").as_bytes(),
                EngineOptions::default(),
                &control,
            )
            .unwrap();
        let mut provider = FixtureProvider::new(5, 1, 1);
        provider.series[0].source.sample = sample;
        let mut sink = Sink::default();
        let report = query.execute_reported(&provider, request, &control, &mut sink);
        report.result.unwrap();
        assert_eq!(
            sink.points,
            [1000, 2000, 3000, 4000].map(|t| (t, expected.to_bits()))
        );
        assert_eq!(
            report
                .observations
                .statistics
                .samples
                .total_queryable_samples,
            4
        );
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed),
            1
        );
        provider.assert_closed();
        report.observations.assert_memory_released();
    }
}

#[test]
fn a_fixed_histogram_has_the_same_retained_cost_for_four_and_four_hundred_ticks() {
    use crate::histogram::{FloatHistogram, Span};
    use crate::testing::samples::SampleValue;
    fn histogram(i: usize) -> Sample {
        Sample {
            value: SampleValue::FloatHistogram(FloatHistogram {
                schema: 0,
                count: 6.0,
                sum: 9.0,
                positive_spans: Some(
                    vec![Span {
                        offset: 0,
                        length: 3,
                    }]
                    .into(),
                ),
                positive_buckets: Some(vec![1.0, 2.0, 3.0].into()),
                ..Default::default()
            }),
            ..counter(i)
        }
    }
    struct HistogramSink {
        first: i64,
        points: i64,
    }
    impl OutputSink for HistogramSink {
        fn begin(&mut self, _: OutputHeader) -> Result<(), AccountedVec<u8>> {
            Ok(())
        }
        fn chunk(&mut self, chunk: OutputChunk<'_>) -> Result<(), AccountedVec<u8>> {
            if let OutputChunk::Series { labels, points, .. } = chunk {
                assert!(labels.iter().any(|label| label.name == b"__name__"));
                for point in points {
                    assert_eq!(point.time_ms, self.first + self.points * 1000);
                    let SampleValueRef::FloatHistogram(h) = point.value else {
                        panic!("expected histogram")
                    };
                    assert_eq!(h.positive_buckets, Some(&[1.0, 2.0, 3.0][..]));
                    self.points += 1;
                }
            }
            Ok(())
        }
        fn commit(&mut self, _: &QueryObservations) -> Result<(), AccountedVec<u8>> {
            Ok(())
        }
        fn abort(&mut self) {
            panic!("fixed histogram aborted")
        }
    }
    let control = Control::default();
    let query = Engine::default()
        .compile(b"counter_total @ 1", EngineOptions::default(), &control)
        .unwrap();
    let peaks = [4, 400].map(|ticks| {
        let mut provider = FixtureProvider::new(1, 1, 1);
        provider.series[0].source.sample = histogram;
        // The chosen sample is exact. A fault on the following page must remain unreachable.
        provider.series[0].source.fail_page = Some(1);
        let mut sink = HistogramSink {
            first: 9000,
            points: 0,
        };
        let request = QueryRequest::Range {
            start_ms: 9000,
            end_ms: 9000 + (ticks - 1) * 1000,
            step_ms: 1000,
        };
        let report = query.execute_reported(&provider, request, &control, &mut sink);
        report.result.unwrap();
        assert_eq!(sink.points, ticks);
        let samples = report.observations.statistics.samples;
        // One three-bucket histogram weighs 13 units. The sink borrows it and retains no points.
        assert_eq!(samples.peak_samples, 13);
        assert_eq!(samples.samples_read, 13);
        assert_eq!(samples.total_queryable_samples, 13 * ticks as u64);
        assert_eq!(report.observations.samples_fetched, 1);
        provider.assert_closed();
        report.observations.assert_memory_released();
        (
            samples.peak_samples,
            report.observations.memory[MemoryKind::Workspace as usize].peak,
        )
    });
    assert_eq!(peaks[0], peaks[1]);

    // The same disk point is exact at 1s, within lookback at 2s and expired at 3s.
    let moving = Engine::default()
        .compile(
            b"counter_total",
            EngineOptions {
                lookback_ms: 1500,
                ..EngineOptions::default()
            },
            &control,
        )
        .unwrap();
    let mut provider = FixtureProvider::new(1, 1, 1);
    provider.series[0].source.sample = histogram;
    let mut sink = HistogramSink {
        first: 1000,
        points: 0,
    };
    let report = moving.execute_reported(&provider, range(1000, 3000, 1000), &control, &mut sink);
    report.result.unwrap();
    assert_eq!(sink.points, 2);
    let samples = report.observations.statistics.samples;
    assert_eq!(
        (
            samples.samples_read,
            samples.total_queryable_samples,
            samples.peak_samples
        ),
        (26, 26, 13)
    );
    provider.assert_closed();
    report.observations.assert_memory_released();
}

#[test]
fn nested_maps_keep_distinct_rows_with_the_same_intermediate_hash() {
    let control = Control::default();
    let engine = Engine::default();
    let expression = b"abs(histogram_count({__name__=~\"a|b\"}))";
    let request = QueryRequest::Instant { time_ms: 1000 };

    // These different sets hash alike after dropping the name. Dropping the unit separates them.
    let units: [&[u8]; 2] = [
        b"Aaaaa\0\0\0\0\0\0\0\0pad!",
        b"Bbbbb\x1d\x3d\x12\x15\x19\x40\x4c\x18\xf5ad!",
    ];
    for delayed in [false, true] {
        let query = engine
            .compile(
                expression,
                EngineOptions {
                    delayed_name_removal: delayed,
                    ..Default::default()
                },
                &control,
            )
            .unwrap();
        let mut provider = FixtureProvider::new(1, 1, 2);
        for (i, row) in provider.series.iter_mut().enumerate() {
            let name = [b"a", b"b"][i];
            row.labels = vec![
                (b"__name__".to_vec(), name.to_vec()),
                (b"__unit__".to_vec(), units[i].to_vec()),
                (b"z".to_vec(), name.to_vec()),
            ];
            row.source.sample = |index| Sample {
                value: crate::testing::samples::SampleValue::FloatHistogram(
                    crate::histogram::FloatHistogram {
                        schema: 0,
                        count: 2.0,
                        sum: 3.0,
                        ..Default::default()
                    },
                ),
                ..counter(index)
            };
        }
        let mut sink = Sink::default();
        let report = query.execute_reported(&provider, request, &control, &mut sink);
        // The hash indexes candidates. Distinct projected label bytes keep separate identities.
        report.result.unwrap();
        assert_eq!(sink.points, [(1000, 2.0_f64.to_bits()); 2]);
        provider.assert_closed();
        report.observations.assert_memory_released();
    }
}

#[test]
fn a_single_map_only_checks_productive_label_hashes_at_their_owner() {
    let control = Control::default();
    let engine = Engine::default();
    let [first, second] = crate::testing::test_storage::FULL_LABEL_HASH_COLLISION_VALUES;
    let requests = [
        QueryRequest::Instant { time_ms: 1000 },
        QueryRequest::Range {
            start_ms: 1000,
            end_ms: 1000,
            step_ms: 1000,
        },
        QueryRequest::Range {
            start_ms: 1000,
            end_ms: 1001,
            step_ms: 1000,
        },
    ];
    for delayed in [false, true] {
        let query = engine
            .compile(
                b"abs({__name__=~\"a|b\"})",
                EngineOptions {
                    delayed_name_removal: delayed,
                    ..Default::default()
                },
                &control,
            )
            .unwrap();
        for request in requests {
            for identical_input in [false, true] {
                let mut provider = FixtureProvider::new(1, 1, 2);
                for (i, row) in provider.series.iter_mut().enumerate() {
                    let (name, label) = if i == 0 || identical_input {
                        (b"a", first)
                    } else {
                        (b"b", second)
                    };
                    row.labels = vec![
                        (b"__name__".to_vec(), name.to_vec()),
                        (b"a".to_vec(), label.to_vec()),
                    ];
                }
                let mut sink = Sink::default();
                let report = query.execute_reported(&provider, request, &control, &mut sink);
                if identical_input {
                    assert!(matches!(
                        report.result,
                        Err(ExecutionError::Evaluation(EvaluationError::Invalid(
                            "vector cannot contain metrics with the same labelset"
                        )))
                    ));
                    let uncollapsed = matches!(request, QueryRequest::Range { start_ms, end_ms, .. } if start_ms != end_ms);
                    assert_eq!(sink.points.len(), usize::from(delayed && !uncollapsed));
                    assert!(sink.aborted && !sink.committed);
                } else {
                    // Equal hashes do not make distinct projected label sets duplicates.
                    report.result.unwrap();
                    assert_eq!(sink.points.len(), 2);
                    assert!(sink.committed && !sink.aborted);
                }

                // The second label hash still collides when its sample is stale.
                provider.series[1].source.sample = |i| Sample {
                    value: crate::testing::samples::SampleValue::Float(f64::from_bits(
                        crate::model::value::STALE_NAN_BITS,
                    )),
                    ..counter(i)
                };
                let mut sink = Sink::default();
                let report = query.execute_reported(&provider, request, &control, &mut sink);
                report.result.unwrap();
                assert_eq!(sink.points, [(1000, 1.0_f64.to_bits())]);
                assert!(sink.committed && !sink.aborted);
                provider.assert_closed();
            }
        }
    }
}

#[test]
fn a_late_provider_failure_precedes_a_productive_map_collision() {
    let control = Control::default();
    for delayed in [false, true] {
        let query = Engine::default()
            .compile(
                b"timestamp(counter_total)",
                EngineOptions {
                    delayed_name_removal: delayed,
                    ..Default::default()
                },
                &control,
            )
            .unwrap();
        let mut provider = FixtureProvider::new(1, 1, 3);
        provider.series[1].labels = provider.series[0].labels.clone();
        provider.series[2].source.fail_page = Some(0);
        let mut sink = Sink::default();
        let report = query.execute_reported(
            &provider,
            QueryRequest::Instant { time_ms: 1000 },
            &control,
            &mut sink,
        );
        assert!(matches!(
            report.result,
            Err(ExecutionError::Evaluation(EvaluationError::Storage(
                StorageError::Provider(_)
            )))
        ));
        assert!(sink.aborted && sink.points.is_empty());
        provider.assert_closed();
        report.assert_retained_callback_error_memory();
    }
}

#[test]
fn a_late_selector_error_aborts_emitted_clock_values_after_releasing_the_cursor() {
    let control = Control::default();
    let engine = Engine::default();
    for (expression, first_value) in [
        ("timestamp(counter_total)", 1.0_f64),
        ("timestamp(abs(counter_total))", 1.5_f64),
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let request = QueryRequest::Range {
            start_ms: 1500,
            end_ms: 4500,
            step_ms: 1000,
        };
        let mut provider = FixtureProvider::new(4, 1, 1);
        provider.series[0].source.fail_page = Some(2);
        let mut sink = Sink::default();
        let report = query.execute_reported(&provider, request, &control, &mut sink);
        assert!(matches!(
            report.result,
            Err(ExecutionError::Evaluation(EvaluationError::Storage(
                StorageError::Provider(_)
            )))
        ));
        assert_eq!(sink.points, [(1500, first_value.to_bits())], "{expression}");
        assert!(!sink.committed);
        assert!(sink.aborted);
        assert_eq!(report.observations.output_samples, 1);
        // Only the first lookup selected its sample.
        assert_eq!(report.observations.statistics.samples.samples_read, 1);
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed),
            1
        );
        provider.assert_closed();
        report.assert_retained_callback_error_memory();
    }
}

#[test]
fn direct_clocks_reach_earlier_member_faults_before_reading_later_ticks() {
    let control = Control::default();
    let query = Engine::default()
        .compile(
            b"timestamp(counter_total)",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let request = QueryRequest::Range {
        start_ms: 1000,
        end_ms: 4000,
        step_ms: 1000,
    };
    let mut provider = FixtureProvider::new(4, 1, 2);
    for (row, fail_page) in provider.series.iter_mut().zip([3, 0]) {
        row.source.counters = Default::default();
        row.source.fail_page = Some(fail_page);
    }
    let mut sink = Sink::default();
    let report = query.execute_reported(&provider, request, &control, &mut sink);
    assert!(matches!(
        report.result,
        Err(ExecutionError::Evaluation(EvaluationError::Storage(
            StorageError::Provider(_)
        )))
    ));
    assert_eq!(sink.points, [(1000, 1.0f64.to_bits())]);
    assert!(!sink.committed);
    assert!(sink.aborted);
    assert_eq!(report.observations.samples_fetched, 1);
    for row in &provider.series {
        assert_eq!(row.source.counters.next_calls.load(Ordering::Relaxed), 1);
    }
    provider.assert_closed();
    report.assert_retained_callback_error_memory();
}

#[test]
fn direct_clocks_reuse_sparse_predecessors_and_stop_after_the_final_hit() {
    fn sparse(index: usize) -> Sample {
        Sample {
            time_ms: [1000, 4000, 5000][index],
            ..counter(index)
        }
    }
    let control = Control::default();
    let query = Engine::default()
        .compile(
            b"timestamp(counter_total)",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let request = QueryRequest::Range {
        start_ms: 1000,
        end_ms: 4000,
        step_ms: 1000,
    };
    let mut provider = FixtureProvider::new(3, 1, 2);
    for row in &mut provider.series {
        row.source.sample = sparse;
        row.source.fail_page = Some(3);
    }
    let mut sink = Sink::default();
    let report = query.execute_reported(&provider, request, &control, &mut sink);
    report.result.unwrap();
    assert!(sink.committed);
    assert!(!sink.aborted);
    let first = 1.0f64.to_bits();
    let last = 4.0f64.to_bits();
    assert_eq!(
        sink.points,
        [
            (1000, first),
            (1000, first),
            (2000, first),
            (2000, first),
            (3000, first),
            (3000, first),
            (4000, last),
            (4000, last),
        ]
    );
    let samples = report.observations.statistics.samples;
    assert_eq!(samples.samples_read, 8);
    assert_eq!(samples.total_queryable_samples, 8);
    // Page reborrow retains the lookahead for its own tick instead of fetching it twice.
    assert_eq!(report.observations.samples_fetched, 4);
    provider.assert_closed();
    report.observations.assert_memory_released();
}

#[test]
fn a_final_typed_hit_does_not_poll_the_provider_after_its_endpoint() {
    let control = Control::default();
    let engine = Engine::default();
    let request = QueryRequest::Range {
        start_ms: 1000,
        end_ms: 4000,
        step_ms: 1000,
    };
    for expression in [
        "counter_total",
        "abs(counter_total)",
        "timestamp(abs(counter_total))",
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, 1);
        provider.series[0].source.fail_page = Some(4);
        let report = query.collect_reported(&provider, request, &control);
        let result = report.result.unwrap();
        assert_eq!(result.series.len(), 1);
        assert_eq!(result.series[0].points.len(), 4);
        assert_eq!(report.observations.samples_fetched, 4);
        provider.assert_closed();
    }
}

#[test]
fn a_sparse_value_selector_delivers_each_forward_point_once_without_seeking() {
    fn sample(i: usize) -> Sample {
        Sample {
            time_ms: [1000, 2000, 4000, 5000][i],
            ..counter(i)
        }
    }
    let control = Control::default();
    let query = Engine::default()
        .compile(
            b"abs(counter_total)",
            EngineOptions {
                lookback_ms: 500,
                ..Default::default()
            },
            &control,
        )
        .unwrap();
    let mut delivered = Vec::new();
    for page_size in [1, 17, 1024] {
        let mut provider = FixtureProvider::new(4, page_size, 1);
        provider.series[0].source.sample = sample;
        let report = query.collect_reported(
            &provider,
            QueryRequest::Range {
                start_ms: 1000,
                end_ms: 5000,
                step_ms: 4000,
            },
            &control,
        );
        let result = report.result.unwrap();
        let points = &result.series[0].points;
        assert_eq!(
            points.iter().map(|p| p.time_ms).collect::<Vec<_>>(),
            [1000, 5000]
        );
        delivered.push(report.observations.samples_fetched);
        provider.assert_closed();
    }
    // Delivered counts must not depend on the provider page size.
    assert!(
        delivered.windows(2).all(|pair| pair[0] == pair[1]),
        "{delivered:?}"
    );
}

#[test]
fn histogram_map_errors_follow_the_completed_input_and_the_evaluation_clock() {
    use crate::histogram::{CUSTOM_BUCKETS_SCHEMA, FloatHistogram, Span};
    use crate::testing::samples::SampleValue;
    fn histogram<const BAD_AT: usize, const INDEX: i32>(i: usize) -> Sample {
        Sample {
            time_ms: (i as i64 + 1) * 1000,
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(FloatHistogram {
                schema: CUSTOM_BUCKETS_SCHEMA,
                count: 1.0,
                sum: 1.0,
                positive_spans: Some(
                    vec![Span {
                        offset: if i == BAD_AT { INDEX } else { 0 },
                        length: 1,
                    }]
                    .into(),
                ),
                positive_buckets: Some(vec![1.0].into()),
                custom_values: Some(vec![1.0].into()),
                ..Default::default()
            }),
        }
    }
    let control = Control::default();
    for expression in [
        "histogram_stdvar(counter_total)",
        "abs(histogram_stddev(counter_total))",
    ] {
        let query = Engine::default()
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        for failed_member in [None, Some(0), Some(1)] {
            let mut provider = FixtureProvider::new(3, 1, 2);
            // The first roster member fails arithmetic at 2s, the other at 1s.
            provider.series[0].source.sample = histogram::<1, 3>;
            provider.series[1].source.sample = histogram::<0, 2>;
            if let Some(i) = failed_member {
                provider.series[i].source.fail_page = Some(2);
            }
            let report = query.collect_reported(
                &provider,
                QueryRequest::Range {
                    start_ms: 1000,
                    end_ms: 3000,
                    step_ms: 1000,
                },
                &control,
            );
            match (&report.result, failed_member) {
                (
                    Err(ExecutionError::Evaluation(EvaluationError::Storage(
                        StorageError::Provider(message),
                    ))),
                    Some(_),
                ) => assert_eq!(&**message, b"injected page failure"),
                (Err(ExecutionError::Evaluation(EvaluationError::Runtime(message))), None) => {
                    assert_eq!(
                        &**message,
                        b"index 2 out of bounds for custom bounds of length 1"
                    )
                }
                other => panic!("unexpected histogram error priority: {other:?}"),
            }
            provider.assert_closed();
        }
    }
}
