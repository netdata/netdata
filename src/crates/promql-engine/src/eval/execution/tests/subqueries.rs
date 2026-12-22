// SPDX-License-Identifier: GPL-3.0-or-later
//! Subqueries.
use super::*;

#[test]
fn subquery_count_keeps_fixed_float_and_native_children_in_one_slot() {
    fn native(index: usize) -> crate::testing::samples::Sample {
        let mut sample = crate::testing::test_storage::counter(index);
        sample.value = crate::testing::samples::SampleValue::FloatHistogram(
            crate::histogram::FloatHistogram {
                count: 1.0,
                zero_count: 1.0,
                sum: 1.0,
                ..crate::histogram::FloatHistogram::default()
            },
        );
        sample
    }
    for page_size in [1, 17, 1024] {
        for histogram in [false, true] {
            let mut peaks = vec![];
            for count in [1024, 100_000] {
                let engine = Engine::default();
                let mut provider = FixtureProvider::new(1, page_size, 1);
                if histogram {
                    provider.series[0].source.sample = native;
                }
                let control = Control::default();
                let query = engine
                    .compile(
                        format!("count_over_time((counter_total @1)[{count}s:1s])").as_bytes(),
                        EngineOptions::default(),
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
                assert_eq!(
                    float_bits(&result.series[0].points[0]),
                    (count as f64).to_bits()
                );
                peaks.push(observed.memory[MemoryKind::Workspace as usize].peak);
                assert_eq!(
                    provider.series[0]
                        .source
                        .counters
                        .peak
                        .load(Ordering::Relaxed),
                    1
                );
                assert_eq!(
                    observed.memory[MemoryKind::ProviderHeld as usize].current,
                    0
                );
                provider.assert_closed();
                drop((result, query));
                engine.accounting.snapshot().assert_memory_released();
            }
            // The fixed input participates once per inner second. The count
            // owns only one current producer value and a tally for the one output.
            assert_eq!(peaks[0], peaks[1]);
            assert!(peaks[0] >= crate::eval::series::TYPED_SLOT_BYTES);
        }
    }
}

#[test]
fn subquery_keeps_one_computed_ring_and_bounded_raw_history() {
    for body in ["counter_total", "(counter_total*1)"] {
        let mut peaks = vec![];
        for count in [1024, 100_000] {
            let engine = Engine::default();
            let provider = FixtureProvider::new(count, 1, 1);
            let control = Control::default();
            let query = engine
                .compile(
                    format!("count_over_time({body}[{count}s:1s])").as_bytes(),
                    EngineOptions {
                        lookback_ms: 1,
                        ..EngineOptions::default()
                    },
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
            assert_eq!(
                float_bits(&result.series[0].points[0]),
                (count as f64).to_bits()
            );
            assert!(observed.samples_fetched >= count as u64);
            assert!(observed.samples_fetched <= 8 * count as u64 + 16);
            assert!(observed.work <= 5000 * count as u64);
            assert_eq!(
                observed.samples_fetched,
                provider.series[0]
                    .source
                    .counters
                    .samples_returned
                    .load(Ordering::Relaxed) as u64
            );
            assert_eq!(
                provider.series[0]
                    .source
                    .counters
                    .peak
                    .load(Ordering::Relaxed),
                1
            );
            assert_eq!(
                observed.memory[MemoryKind::ProviderHeld as usize].current,
                0
            );
            peaks.push((
                observed.memory[MemoryKind::Workspace as usize].peak,
                observed.memory[MemoryKind::ProviderHeld as usize].peak,
            ));
            provider.assert_closed();
            drop((result, query));
            engine.accounting.snapshot().assert_memory_released();
        }
        // There is one live producer value and one output tally throughout.
        // Longer history neither widens the computed ring nor pins extra pages.
        assert_eq!(peaks[0], peaks[1]);
    }
}

#[test]
fn subquery_first_productive_tick_limits_remaining_ring_slots() {
    fn last(_: usize) -> crate::testing::samples::Sample {
        let mut sample = crate::testing::test_storage::counter(0);
        sample.time_ms = 1_024_000;
        sample
    }
    let engine = Engine::default();
    let control = Control::default();
    let mut provider = FixtureProvider::new(1, 1, 1);
    provider.series[0].source.sample = last;
    let mut peaks = Vec::new();
    for width in [1, 1024] {
        let query = engine
            .compile(
                format!("count_over_time(counter_total[{width}s:1s])").as_bytes(),
                EngineOptions::default(),
                &control,
            )
            .unwrap();
        let (answer, observed) = query
            .collect(
                &provider,
                QueryRequest::Instant { time_ms: 1_024_000 },
                &control,
            )
            .unwrap();
        assert_eq!(answer.series.len(), 1);
        assert_eq!(float_bits(&answer.series[0].points[0]), 1.0f64.to_bits());
        peaks.push(observed.memory[MemoryKind::Workspace as usize].peak);
        drop((answer, query));
        engine.accounting.snapshot().assert_memory_released();
    }
    // Both grids have exactly one possible tick from first production to the end.
    assert_eq!(peaks[0], peaks[1]);
    provider.assert_closed();
}

#[test]
fn direct_subquery_streams_growing_history_without_retaining_output() {
    for body in ["vector(1)", "counter_total", "(counter_total*1)"] {
        let mut peaks = vec![];
        for count in [1024, 100_000] {
            let engine = Engine::default();
            let provider = FixtureProvider::new(if body == "vector(1)" { 1 } else { count }, 1, 1);
            let control = Control::default();
            let query = engine
                .compile(
                    format!("{body}[{count}s:1s]").as_bytes(),
                    EngineOptions::default(),
                    &control,
                )
                .unwrap();
            let mut sink = RecordingSink::default();
            let report = query.execute_reported(
                &provider,
                QueryRequest::Instant {
                    time_ms: count as i64 * 1000,
                },
                &control,
                &mut sink,
            );
            report.result.as_ref().unwrap();
            assert_eq!(sink.chunks, count);
            assert!(sink.begun && sink.committed && !sink.aborted);
            assert_eq!(report.observations.output_samples, count as u64);
            assert!(report.observations.samples_fetched <= 4 * count as u64 + 16);
            assert!(report.observations.work <= 5000 * count as u64);
            assert_eq!(
                report.observations.memory[MemoryKind::Result as usize].peak,
                0
            );
            peaks.push(report.observations.memory[MemoryKind::Workspace as usize].peak);
            provider.assert_closed();
            drop((report, query, sink));
            engine.accounting.snapshot().assert_memory_released();
        }
        assert_eq!(peaks[0], peaks[1]);
    }
}

#[test]
fn direct_subquery_keeps_one_raw_page_as_series_cardinality_grows() {
    for body in ["counter_total", "(counter_total*1)"] {
        for page_size in [1, 17, 1024] {
            for metrics in [2, 257] {
                let engine = Engine::default();
                let mut provider = FixtureProvider::new(64, page_size, metrics);
                let counters =
                    std::sync::Arc::new(crate::testing::test_storage::CursorCounts::default());
                for series in &mut provider.series {
                    series.source.counters = counters.clone();
                }
                let control = Control::default();
                let query = engine
                    .compile(
                        format!("{body}[64s:1s]").as_bytes(),
                        EngineOptions::default(),
                        &control,
                    )
                    .unwrap();
                let mut sink = RecordingSink::default();
                let report = query.execute_reported(
                    &provider,
                    QueryRequest::Instant { time_ms: 64000 },
                    &control,
                    &mut sink,
                );
                report.result.as_ref().unwrap();
                assert_eq!(sink.chunks, metrics * 64);
                // The inner selector visits every member on the same clock.
                assert_eq!(counters.peak.load(Ordering::Relaxed), metrics);
                assert_eq!(counters.active.load(Ordering::Relaxed), 0);
                assert_eq!(
                    report.observations.samples_fetched,
                    counters.samples_returned.load(Ordering::Relaxed) as u64
                );
                // Each member's cursor holds its own state and pins at most one page of page_size
                // Samples; the floats own no bucket arrays.
                let memory = &report.observations.memory;
                assert_eq!(
                    memory[MemoryKind::ProviderHeld as usize].peak,
                    (metrics * size_of::<crate::testing::test_storage::GeneratedVector<'static>>())
                        as u64,
                );
                // The reader samples the provider's resources after `release(t + 1)`. A one-sample page is
                // trimmed by that release; a larger one still holds later samples and stays pinned.
                let pinned = if page_size == 1 { 0 } else { page_size };
                assert_eq!(
                    memory[MemoryKind::SharedCacheReference as usize].peak,
                    (metrics * pinned * size_of::<crate::testing::samples::Sample>()) as u64,
                );
                provider.assert_closed();
                drop((report, query, sink));
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn direct_subquery_aborts_provisional_output_on_failure_cancellation_and_panic() {
    for body in ["vector(1)", "counter_total", "(counter_total*1)"] {
        for phase in 0..3 {
            let engine = Engine::default();
            let provider = FixtureProvider::new(if body == "vector(1)" { 1 } else { 100 }, 1, 1);
            let control = Control::default();
            let query = engine
                .compile(
                    format!("{body}[100s:1s]").as_bytes(),
                    EngineOptions::default(),
                    &control,
                )
                .unwrap();
            let mut sink = RecordingSink {
                fail_after: (phase == 0).then_some(2),
                cancel: (phase == 1).then(|| control.cancellation.clone()),
                panic_after: (phase == 2).then_some(2),
                ..RecordingSink::default()
            };
            let report = query.execute_reported(
                &provider,
                QueryRequest::Instant { time_ms: 100000 },
                &control,
                &mut sink,
            );
            match (&report.result, phase) {
                (Err(ExecutionError::Sink(bytes)), 0) => assert_eq!(&**bytes, b"sink failure"),
                (
                    Err(ExecutionError::Evaluation(EvaluationError::Interrupted(
                        crate::storage::Interrupted::Cancelled,
                    ))),
                    1,
                ) => (),
                (Err(ExecutionError::Internal), 2) => (),
                _ => panic!("derived output failure phase: {:?}", report.result),
            }
            assert_eq!(sink.chunks, 2);
            assert!(sink.begun && sink.aborted && !sink.committed);
            assert_eq!(
                report.observations.output_samples,
                if phase == 1 { 2 } else { 1 }
            );
            provider.assert_closed();
            report.assert_retained_callback_error_memory();
            drop((report, query, sink));
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}
