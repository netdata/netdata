// SPDX-License-Identifier: GPL-3.0-or-later
//! topk, bottomk, limitk and quantile: winners, parameters, reads and failures.
use super::*;

fn ranking_winner_subset_provider(bottom: bool, page: usize) -> FixtureProvider {
    fn sample<const ROW: usize, const BOTTOM: bool>(
        index: usize,
    ) -> crate::testing::samples::Sample {
        let winner = match index {
            0 => ROW == 2 || ROW == 5,
            1 => ROW == 1 || ROW == 5,
            _ => ROW == 1 || ROW == 3,
        };
        let magnitude = if winner {
            (10 * (ROW + 1) + index) as f64
        } else {
            0.0
        };
        crate::testing::samples::Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(if BOTTOM {
                -magnitude
            } else {
                magnitude
            }),
        }
    }
    fn provider<const BOTTOM: bool>(page: usize) -> FixtureProvider {
        let mut result = FixtureProvider::new(3, page, 6);
        let samples: [fn(usize) -> crate::testing::samples::Sample; 6] = [
            sample::<0, BOTTOM>,
            sample::<1, BOTTOM>,
            sample::<2, BOTTOM>,
            sample::<3, BOTTOM>,
            sample::<4, BOTTOM>,
            sample::<5, BOTTOM>,
        ];
        for (row, sample) in result.series.iter_mut().zip(samples) {
            row.source.counters = Default::default();
            row.source.sample = sample;
        }
        result.series.reverse();
        result
    }
    if bottom {
        provider::<true>(page)
    } else {
        provider::<false>(page)
    }
}

struct RankingSubsetSink<'a> {
    output: RecordingSink,
    provider: &'a FixtureProvider,
    marks: Vec<Vec<usize>>,
    identities: Vec<(u8, usize)>,
    first_in_tick: Option<u8>,
    cancel_after_first: bool,
    control: &'a Control,
}

impl OutputSink for RankingSubsetSink<'_> {
    fn begin(&mut self, header: OutputHeader) -> Result<(), AccountedVec<u8>> {
        assert_eq!(header.value_type, ValueType::Matrix);
        assert_eq!(
            (header.start_ms, header.end_ms, header.step_ms),
            (1000, 3000, 1000)
        );
        self.output.begin(header)
    }
    fn chunk(&mut self, chunk: OutputChunk<'_>) -> Result<(), AccountedVec<u8>> {
        let OutputChunk::Series {
            series_id,
            labels,
            points,
        } = &chunk
        else {
            panic!("subset series")
        };
        let expected = [
            (5, 1000, 60.0_f64),
            (2, 1000, 30.0),
            (5, 2000, 61.0),
            (1, 2000, 21.0),
            (3, 3000, 42.0),
            (1, 3000, 22.0),
        ];
        let tick = self.output.chunks / 2;
        let identity = labels[0].value[0] - b'0';
        let &(_, time, value) = expected[2 * tick..2 * tick + 2]
            .iter()
            .find(|(member, _, _)| *member == identity)
            .expect("winner for this tick");
        if self.output.chunks.is_multiple_of(2) {
            self.first_in_tick = Some(identity);
        } else {
            assert_ne!(self.first_in_tick.take(), Some(identity));
        }
        if let Some((_, prior)) = self.identities.iter().find(|(label, _)| *label == identity) {
            assert_eq!(*series_id, *prior);
        } else {
            assert!(
                self.identities
                    .iter()
                    .all(|(_, prior)| *prior != *series_id)
            );
            self.identities.push((identity, *series_id));
        }
        assert_eq!(labels.len(), 2);
        assert_eq!(labels[0].name, b"instance");
        assert_eq!(labels[0].value, [b'0' + identity]);
        assert_eq!(labels[1].name, b"job");
        assert_eq!(labels[1].value, b"worker");
        assert_eq!(points.len(), 1);
        assert_eq!(points[0].time_ms, time);
        assert_eq!(points[0].start_time_ms, 0);
        let crate::model::value::SampleValueRef::Float(actual) = points[0].value else {
            panic!("float subset point")
        };
        assert_eq!(actual.to_bits(), value.to_bits());
        self.output.chunk(chunk)?;
        self.marks.push(
            self.provider
                .series
                .iter()
                .map(|row| row.source.counters.opened.load(Ordering::Relaxed))
                .collect(),
        );
        if self.cancel_after_first && self.output.chunks == 1 {
            self.control.cancellation.cancel();
        }
        Ok(())
    }
    fn commit(&mut self, observations: &QueryObservations) -> Result<(), AccountedVec<u8>> {
        assert_eq!(observations.output_samples, 6);
        assert_eq!(observations.statistics.samples.total_queryable_samples, 18);
        self.output.commit(observations)
    }
    fn abort(&mut self) {
        self.output.abort();
    }
}

#[test]
fn ranking_winner_subset_keeps_empty_cold_delivery_and_actual_failure_phases() {
    let request = QueryRequest::Range {
        start_ms: 1000,
        end_ms: 3000,
        step_ms: 1000,
    };
    for bottom in [false, true] {
        for delayed in [false, true] {
            for page in [1, 17, 1024] {
                let engine = Engine::default();
                let control = Control::default();
                let operator = if bottom { "bottomk" } else { "topk" };
                let compiled = engine
                    .compile(
                        format!("abs({operator}(2,counter_total))").as_bytes(),
                        options(delayed),
                        &control,
                    )
                    .unwrap();
                let healthy = ranking_winner_subset_provider(bottom, page);
                let mut sink = RankingSubsetSink {
                    output: RecordingSink::default(),
                    provider: &healthy,
                    marks: Vec::new(),
                    identities: Vec::new(),
                    first_in_tick: None,
                    cancel_after_first: false,
                    control: &control,
                };
                let report = compiled.execute_reported(&healthy, request, &control, &mut sink);
                report.result.as_ref().unwrap();
                assert!(report.annotations.is_empty());
                assert!(sink.output.committed && !sink.output.aborted);
                assert_eq!(sink.marks.len(), 6);
                let position = |identity: u8| {
                    healthy
                        .series
                        .iter()
                        .position(|row| {
                            row.labels.iter().any(|(name, value)| {
                                name == b"instance" && value.as_slice() == [b'0' + identity]
                            })
                        })
                        .unwrap()
                };
                let loser = position(0);
                let suffix = position(5);
                let selected = position(2);
                healthy.assert_closed();
                drop((report, sink));
                for (phase, target, acquisition, outputs) in [
                    ("cold-loser", loser, 1, 0),
                    ("cold-suffix", suffix, 1, 0),
                    ("selected", selected, 1, 0),
                    ("new-clock-loser", loser, 1, 2),
                    ("output", loser, 0, 1),
                    ("cancel", loser, 0, 1),
                ] {
                    let mut input = ranking_winner_subset_provider(bottom, page);
                    if phase == "new-clock-loser" {
                        // The exact 1s sample satisfies tick one. Tick two requires terminal Next.
                        input.series[target].source.count = 1;
                        input.series[target].source.fail_terminal = true;
                    } else if acquisition != 0 {
                        input.series[target].source.fail_position = Some(0);
                    }
                    let control = Control::default();
                    let account = compiled.execution_accounting();
                    let mut sink = RankingSubsetSink {
                        output: RecordingSink {
                            fail_after: (phase == "output").then_some(1),
                            ..RecordingSink::default()
                        },
                        provider: &input,
                        marks: Vec::new(),
                        identities: Vec::new(),
                        first_in_tick: None,
                        cancel_after_first: phase == "cancel",
                        control: &control,
                    };
                    let report = compiled
                        .execute_reported_in(&input, request, &control, &mut sink, &account);
                    match (phase, &report.result) {
                        ("output", Err(ExecutionError::Sink(_))) => (),
                        (
                            "cancel",
                            Err(ExecutionError::Evaluation(EvaluationError::Interrupted(
                                Interrupted::Cancelled,
                            ))),
                        ) => (),
                        (
                            _,
                            Err(ExecutionError::Evaluation(EvaluationError::Storage(
                                StorageError::Provider(bytes),
                            ))),
                        ) if &**bytes == b"injected page failure" => (),
                        _ => panic!("unexpected subset failure {phase}: {:?}", report.result),
                    }
                    assert!(sink.output.begun && sink.output.aborted && !sink.output.committed);
                    assert_eq!(sink.output.chunks, outputs, "{phase}");
                    assert_eq!(
                        report.observations.output_samples,
                        (outputs - usize::from(phase == "output")) as u64
                    );
                    if acquisition != 0 {
                        assert_eq!(
                            input.series[target]
                                .source
                                .counters
                                .opened
                                .load(Ordering::Relaxed),
                            acquisition
                        );
                    }
                    input.assert_closed();
                    drop((report, sink));
                    account.snapshot().assert_memory_released();
                }
                drop(compiled);
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn mapped_ranking_range_avoids_repeated_completed_winner_reads() {
    let mut observations = Vec::new();
    for operator in ["topk", "bottomk"] {
        for wrapper in 0..4 {
            let ranking = format!("{operator} by(instance)(1,counter_total)");
            let expression = match wrapper {
                0 => ranking,
                1 => format!("abs({ranking})"),
                2 => format!("({ranking})*2"),
                _ => format!("-({ranking})"),
            };
            for page in [1, 17, 1024] {
                let mut reads = Vec::new();
                for count in [2, 4, 8, 16] {
                    let engine = Engine::default();
                    let control = Control::default();
                    let mut input = FixtureProvider::new(3, page, count);
                    for series in &mut input.series {
                        series.source.counters = Default::default();
                        series.source.sample = |index| crate::testing::samples::Sample {
                            time_ms: (index as i64 + 1) * 1000,
                            start_time_ms: 0,
                            value: crate::testing::samples::SampleValue::Float(1.0),
                        };
                    }
                    input.series.reverse();
                    let query = engine
                        .compile(expression.as_bytes(), EngineOptions::default(), &control)
                        .unwrap();
                    let report = query.collect_reported(
                        &input,
                        QueryRequest::Range {
                            start_ms: 1000,
                            end_ms: 3000,
                            step_ms: 1000,
                        },
                        &control,
                    );
                    let output = report.result.as_ref().unwrap();
                    assert_eq!(output.series.len(), count);
                    assert!(report.annotations.is_empty());
                    let mut identities: Vec<_> = (0..count).map(|i| i.to_string()).collect();
                    identities.sort();
                    for (row, identity) in output.series.iter().zip(&identities) {
                        let labels: Vec<_> = row
                            .labels
                            .0
                            .iter()
                            .map(|label| (&*label.name, &*label.value))
                            .collect();
                        let mut expected = vec![
                            (b"instance".as_slice(), identity.as_bytes()),
                            (b"job".as_slice(), b"worker".as_slice()),
                        ];
                        if wrapper == 0 {
                            expected.insert(0, (b"__name__", b"counter_total"));
                        }
                        assert_eq!(labels, expected, "{expression}, page={page}");
                        assert_eq!(row.points.len(), 3);
                        let value: f64 = match wrapper {
                            2 => 2.0,
                            3 => -1.0,
                            _ => 1.0,
                        };
                        for (position, point) in row.points.iter().enumerate() {
                            assert_eq!(point.time_ms, (position as i64 + 1) * 1000);
                            assert_eq!(float_bits(point), value.to_bits());
                        }
                    }
                    assert_eq!(report.observations.output_samples, 3 * count as u64);
                    assert_eq!(
                        report
                            .observations
                            .statistics
                            .samples
                            .total_queryable_samples,
                        3 * count as u64
                    );
                    let fetched: usize = input
                        .series
                        .iter()
                        .map(|row| row.source.counters.samples_returned.load(Ordering::Relaxed))
                        .sum();
                    assert_eq!(report.observations.samples_fetched, fetched as u64);
                    assert!(
                        input
                            .series
                            .iter()
                            .all(|row| { row.source.counters.peak.load(Ordering::Relaxed) == 1 })
                    );
                    reads.push(report.observations.samples_fetched);
                    input.assert_closed();
                    drop((report, query));
                    engine.accounting.snapshot().assert_memory_released();
                }
                observations.push((expression.clone(), page, reads));
            }
        }
    }
    // Check growth only after every complete result and owner has been checked.
    assert!(
        observations
            .iter()
            .filter(|(expression, _, _)| expression.starts_with("abs("))
            .all(|(_, _, reads)| reads[3] <= 3 * reads[2]),
        "mapped rankings must avoid repeated completed winner reads: {observations:?}"
    );
}

#[test]
fn completed_ranking_machine_preserves_provider_failures_at_actual_delivery_phases() {
    struct Sink<'a> {
        output: RecordingSink,
        provider: &'a FixtureProvider,
        marks: Vec<Vec<usize>>,
        cancel_after: Option<usize>,
        control: &'a Control,
    }
    impl OutputSink for Sink<'_> {
        fn begin(&mut self, header: OutputHeader) -> Result<(), AccountedVec<u8>> {
            self.output.begin(header)
        }
        fn chunk(&mut self, chunk: OutputChunk<'_>) -> Result<(), AccountedVec<u8>> {
            assert!(matches!(chunk, OutputChunk::Series { .. }));
            self.output.chunk(chunk)?;
            self.marks.push(
                self.provider
                    .series
                    .iter()
                    .map(|series| series.source.counters.opened.load(Ordering::Relaxed))
                    .collect(),
            );
            if self.cancel_after == Some(self.output.chunks) {
                self.control.cancellation.cancel();
            }
            Ok(())
        }
        fn commit(&mut self, observations: &QueryObservations) -> Result<(), AccountedVec<u8>> {
            self.output.commit(observations)
        }
        fn abort(&mut self) {
            self.output.abort();
        }
    }
    let provider = |page| {
        let mut input = FixtureProvider::new(2, page, 3);
        for row in &mut input.series {
            row.source.counters = Default::default();
        }
        input.series.reverse();
        input
    };
    let request = QueryRequest::Range {
        start_ms: 1000,
        end_ms: 2000,
        step_ms: 1000,
    };
    for operator in ["topk", "bottomk"] {
        for delayed in [false, true] {
            for page in [1, 17, 1024] {
                let engine = Engine::default();
                let control = Control::default();
                let compiled = engine
                    .compile(
                        format!("abs({operator} by(instance)(1,counter_total))").as_bytes(),
                        options(delayed),
                        &control,
                    )
                    .unwrap();
                let calibration = provider(page);
                let mut sink = Sink {
                    output: RecordingSink::default(),
                    provider: &calibration,
                    marks: Vec::new(),
                    cancel_after: None,
                    control: &control,
                };
                let report = compiled.execute_reported(&calibration, request, &control, &mut sink);
                report.result.as_ref().unwrap();
                assert!(sink.output.committed && !sink.output.aborted);
                assert_eq!(sink.marks.len(), 6);
                calibration.assert_closed();
                drop((report, sink));
                for (phase, target, acquisition, outputs) in [
                    ("cold-suffix", 0, 1, 0),
                    ("cold-selected", 1, 1, 0),
                    ("next-clock", 0, 1, 3),
                    ("output", 0, 0, 1),
                    ("cancel", 0, 0, 1),
                ] {
                    let mut input = provider(page);
                    if phase == "next-clock" {
                        // All three 1s points precede the required 2s EOF on this member.
                        input.series[target].source.count = 1;
                        input.series[target].source.fail_terminal = true;
                    } else if acquisition != 0 {
                        input.series[target].source.fail_position = Some(0);
                    }
                    let control = Control::default();
                    let account = compiled.execution_accounting();
                    let mut sink = Sink {
                        output: RecordingSink {
                            fail_after: (phase == "output").then_some(1),
                            ..RecordingSink::default()
                        },
                        provider: &input,
                        marks: Vec::new(),
                        cancel_after: (phase == "cancel").then_some(1),
                        control: &control,
                    };
                    let report = compiled
                        .execute_reported_in(&input, request, &control, &mut sink, &account);
                    match (phase, &report.result) {
                        ("output", Err(ExecutionError::Sink(_))) => (),
                        (
                            "cancel",
                            Err(ExecutionError::Evaluation(EvaluationError::Interrupted(
                                Interrupted::Cancelled,
                            ))),
                        ) => (),
                        (
                            _,
                            Err(ExecutionError::Evaluation(EvaluationError::Storage(
                                StorageError::Provider(bytes),
                            ))),
                        ) if &**bytes == b"injected page failure" => (),
                        _ => panic!("unexpected failure phase {phase}: {:?}", report.result),
                    }
                    assert!(sink.output.begun && sink.output.aborted && !sink.output.committed);
                    assert_eq!(sink.output.chunks, outputs, "{phase}, page={page}");
                    assert_eq!(
                        report.observations.output_samples,
                        (outputs - usize::from(phase == "output")) as u64
                    );
                    if acquisition != 0 {
                        assert_eq!(
                            input.series[target]
                                .source
                                .counters
                                .opened
                                .load(Ordering::Relaxed),
                            acquisition
                        );
                    }
                    input.assert_closed();
                    drop((report, sink));
                    account.snapshot().assert_memory_released();
                }
                drop(compiled);
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn aggregate_quantile_keeps_singleton_ieee_operations_and_releases_replay_state() {
    fn point<const BITS: u64>(_: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: 1000,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(f64::from_bits(BITS)),
        }
    }
    for (sample, expected) in [
        (
            point::<0x8000_0000_0000_0000> as fn(usize) -> _,
            0x8000_0000_0000_0000,
        ),
        (point::<0x7ff0_0000_0000_0000>, 0xfff8_0000_0000_0000),
        (point::<0xfff0_0000_0000_0000>, 0xfff8_0000_0000_0000),
        (point::<0x7ff8_0000_0000_0063>, 0x7ff8_0000_0000_0063),
        (point::<0xfff8_0000_0000_0027>, 0xfff8_0000_0000_0027),
        (point::<0x7ff0_0000_0000_0044>, 0x7ff8_0000_0000_0044),
        (point::<0xfff0_0000_0000_0045>, 0xfff8_0000_0000_0045),
    ] {
        let mut provider = FixtureProvider::new(1, 1, 1);
        provider.series[0].source.sample = sample;
        for parameter in ["0", "0.5", "1"] {
            let engine = Engine::default();
            let control = Control::default();
            let source = format!("quantile({parameter},counter_total)");
            let query = engine
                .compile(source.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let (result, observed) = query
                .collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control)
                .unwrap();
            assert_eq!(result.series.len(), 1);
            assert_eq!(
                float_bits(&result.series[0].points[0]),
                expected,
                "{source}"
            );
            assert_eq!(observed.memory[MemoryKind::Workspace as usize].current, 0);
            provider.assert_closed();
            drop((result, query));
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn aggregate_quantile_scans_histogram_only_bodies_before_invalid_parameter_results() {
    fn histogram(_: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: 1000,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::FloatHistogram(
                crate::histogram::FloatHistogram {
                    count: 3.0,
                    sum: 3.0,
                    ..crate::histogram::FloatHistogram::default()
                },
            ),
        }
    }
    for (parameter, warning, body_column) in
        [("2", true, 16), ("NaN", true, 18), ("0.5", false, 18)]
    {
        let mut provider = FixtureProvider::new(1, 1, 1);
        provider.series[0].source.sample = histogram;
        let engine = Engine::default();
        let control = Control::default();
        let source = format!("(quantile(({parameter}),(counter_total)))");
        let query = engine
            .compile(source.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let report =
            query.collect_reported(&provider, QueryRequest::Instant { time_ms: 1000 }, &control);
        assert!(report.result.as_ref().unwrap().series.is_empty());
        assert_eq!(report.annotations.len(), 1 + usize::from(warning));
        let message =
            format!("PromQL info: ignored histogram in quantile aggregation (1:{body_column})");
        assert!(
            report
                .annotations
                .iter()
                .any(|note| note.message == message.as_bytes())
        );
        if warning {
            let message = format!(
                "PromQL warning: quantile value should be between 0 and 1, got {parameter} (1:12)"
            );
            assert!(
                report
                    .annotations
                    .iter()
                    .any(|note| note.message == message.as_bytes())
            );
        }
        provider.assert_closed();
        drop((report, query));
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn aggregate_quantile_over_sums_keeps_workspace_bounded_across_growing_history() {
    for page_size in [1, 17, 1024] {
        let mut peaks = Vec::new();
        for count in [2048, 100_000] {
            let provider = FixtureProvider::new(count, page_size, 3);
            let engine = Engine::default();
            let control = Control::default();
            let settings = EngineOptions {
                lookback_ms: 1_000_000_000,
                ..EngineOptions::default()
            };
            let query = engine
                .compile(
                    b"quantile(0.5,sum_over_time(counter_total[1000000s]))",
                    settings,
                    &control,
                )
                .unwrap();
            let (result, observed) = query
                .collect(
                    &provider,
                    QueryRequest::Instant {
                        time_ms: count as i64 * 1000,
                    },
                    &control,
                )
                .unwrap();
            assert_eq!(result.series.len(), 1);
            assert_eq!(result.series[0].points.len(), 1);
            assert_eq!(
                float_bits(&result.series[0].points[0]),
                ((count as u64 * (count as u64 + 1) / 2) as f64).to_bits()
            );
            // Each of the three series contributes one sum after reading exactly count inputs.
            assert_eq!(observed.samples_fetched, 3 * count as u64);
            assert_eq!(
                provider.series[0]
                    .source
                    .counters
                    .peak
                    .load(Ordering::Relaxed),
                3
            );
            peaks.push(
                [
                    MemoryKind::Workspace,
                    MemoryKind::ProviderHeld,
                    MemoryKind::BorrowedView,
                ]
                .map(|kind| {
                    let value = observed.memory[kind as usize];
                    assert_eq!(value.current, 0);
                    value.peak
                }),
            );
            provider.assert_closed();
            drop((result, query));
            engine.accounting.snapshot().assert_memory_released();
        }
        assert_eq!(peaks[0], peaks[1], "quantile page {page_size}");
    }
}

#[test]
fn ratio_warnings_use_the_visited_parameter_span_after_parenthesis_preprocessing() {
    let provider = FixtureProvider::new(1, 1, 1);
    let engine = Engine::default();
    let control = Control::default();
    let mut settings = EngineOptions::default();
    settings.parser.experimental_functions = true;
    let query = engine
        .compile(b"(limit_ratio((2),counter_total))", settings, &control)
        .unwrap();
    let report =
        query.collect_reported(&provider, QueryRequest::Instant { time_ms: 1000 }, &control);
    assert!(report.result.is_ok());
    assert_eq!(report.annotations.len(), 1);
    assert_eq!(
        report.annotations.iter().next().unwrap().message,
        b"PromQL warning: ratio value should be between -1 and 1, got 2, capping to 1 (1:15)"
    );
    provider.assert_closed();
    drop((report, query));
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn selection_preserves_forward_sum_conservation_with_bounded_workspace() {
    for page_size in [1, 17, 1024] {
        for (operator, parameter, selected) in [
            ("topk", "2", 2),
            ("bottomk", "2", 2),
            ("limitk", "2", 2),
            ("limit_ratio", "-1", 3),
        ] {
            let mut peaks = Vec::new();
            for count in [2048, 100_000] {
                let provider = FixtureProvider::new(count, page_size, 3);
                let engine = Engine::default();
                let control = Control::default();
                let source =
                    format!("{operator}({parameter},sum_over_time(counter_total[1000000s]))");
                let mut settings = EngineOptions::default();
                settings.parser.experimental_functions = true;
                let query = engine
                    .compile(source.as_bytes(), settings, &control)
                    .unwrap();
                let (result, observed) = query
                    .collect(
                        &provider,
                        QueryRequest::Instant {
                            time_ms: count as i64 * 1000,
                        },
                        &control,
                    )
                    .unwrap();
                assert_eq!(result.series.len(), selected);
                for row in &result.series {
                    assert_eq!(row.points.len(), 1);
                    assert_eq!(
                        float_bits(&row.points[0]),
                        ((count as u64 * (count as u64 + 1) / 2) as f64).to_bits()
                    );
                }
                // The range operand reads count points once per member and supplies three sums.
                assert_eq!(observed.samples_fetched, 3 * count as u64);
                assert_eq!(
                    provider.series[0]
                        .source
                        .counters
                        .peak
                        .load(Ordering::Relaxed),
                    3
                );
                peaks.push(
                    [
                        MemoryKind::Workspace,
                        MemoryKind::ProviderHeld,
                        MemoryKind::BorrowedView,
                    ]
                    .map(|kind| {
                        let value = observed.memory[kind as usize];
                        assert_eq!(value.current, 0);
                        value.peak
                    }),
                );
                provider.assert_closed();
                drop((result, query));
                engine.accounting.snapshot().assert_memory_released();
            }
            assert_eq!(peaks[0], peaks[1], "{operator} page {page_size}");
        }
    }
}

#[test]
fn nested_selection_reads_grow_below_the_known_cardinality_factor() {
    fn one(_: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: 1000,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(1.0),
        }
    }
    for operator in ["topk", "bottomk", "limitk", "limit_ratio"] {
        let mut reads = Vec::new();
        for depth in [1, 4] {
            let mut provider = FixtureProvider::new(1, 1, 24);
            for series in &mut provider.series {
                series.source.sample = one;
            }
            let engine = Engine::default();
            let control = Control::default();
            let parameter = if operator == "limit_ratio" { "-1" } else { "5" };
            let mut source = format!("{operator}({parameter},counter_total)");
            for _ in 0..depth {
                source = if operator == "limit_ratio" {
                    format!("{operator}(-scalar(sum({source}))/24,counter_total)")
                } else {
                    format!("{operator}(scalar(sum({source})),counter_total)")
                };
            }
            let mut settings = EngineOptions::default();
            settings.parser.experimental_functions = true;
            let query = engine
                .compile(source.as_bytes(), settings, &control)
                .unwrap();
            let (result, observed) = query
                .collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control)
                .unwrap();
            assert_eq!(
                result.series.len(),
                if operator == "limit_ratio" { 24 } else { 5 }
            );
            assert!(
                result
                    .series
                    .iter()
                    .all(|row| float_bits(&row.points[0]) == 1.0_f64.to_bits())
            );
            reads.push(observed.samples_fetched);
            provider.assert_closed();
            // The base and each nested ranking call select all 24 members.
            assert_eq!(
                provider.series[0]
                    .source
                    .counters
                    .peak
                    .load(Ordering::Relaxed),
                24 * (1 + depth)
            );
            drop((result, query));
            engine.accounting.snapshot().assert_memory_released();
        }
        // This producer class rules out its known repeated-parameter factor, not every expression shape.
        assert!(reads[1] < reads[0] * 6, "{operator}: {reads:?}");
    }
}

#[test]
fn the_work_of_a_ranking_step_does_not_depend_on_the_labels() {
    // The labels enter the plan once; each further step must cost the same for any label set.
    for expression in [
        "count(topk by (job) (2, counter_total))",
        "count(bottomk by (job) (2, counter_total))",
        "count(limit_ratio by (job) (0.9, counter_total))",
        "quantile by (job) (0.5, counter_total)",
    ] {
        let work_of_steps = |extra_labels: usize| {
            let work = [10, 20].map(|steps| {
                let mut provider = FixtureProvider::new(100, 1024, 12);
                for series in &mut provider.series {
                    series.labels.extend((0..extra_labels).map(|index| {
                        let name = format!("label_{index:02}").into_bytes();
                        (name, b"a value of some length".to_vec())
                    }));
                }
                let engine = Engine::default();
                let control = Control::default();
                let mut settings = options(false);
                settings.parser.experimental_functions = true;
                let query = engine
                    .compile(expression.as_bytes(), settings, &control)
                    .unwrap();
                let request = QueryRequest::Range {
                    start_ms: 1_000,
                    end_ms: steps * 1_000,
                    step_ms: 1_000,
                };
                let (result, observed) = query.collect(&provider, request, &control).unwrap();
                let points: usize = result.series.iter().map(|row| row.points.len()).sum();
                assert!(points as i64 >= steps, "{expression}");
                observed.work
            });
            work[1] - work[0]
        };
        assert_eq!(work_of_steps(0), work_of_steps(20), "{expression}");
    }
}
