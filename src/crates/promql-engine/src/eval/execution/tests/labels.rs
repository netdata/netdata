// SPDX-License-Identifier: GPL-3.0-or-later
//! label_replace() and label_join().
use super::*;

#[test]
fn label_operations_replay_nested_source_free_and_grouped_children() {
    // Pinned functions.go:2483-2571 changes labels after complete child evaluation.
    type Labels = &'static [(&'static [u8], &'static [u8])];
    let cases: &[(&[u8], Labels, f64)] = &[
        (
            b"label_join(label_replace(vector(2),\"a\",\"one\",\"missing\",\".*\"),\"b\",\"/\",\"a\",\"missing\",\"a\")",
            &[(b"a", b"one"), (b"b", b"one//one")],
            2.0,
        ),
        (
            b"sum by (b) (label_join(label_replace(vector(2),\"a\",\"one\",\"missing\",\".*\"),\"b\",\"/\",\"a\"))",
            &[(b"b", b"one")],
            2.0,
        ),
        (
            b"label_replace(sum(vector(3)),\"a\",\"x\",\"missing\",\".*\")",
            &[(b"a", b"x")],
            3.0,
        ),
        (
            b"label_join(absent(m{job=\"demo\"}),\"a\",\"/\",\"job\",\"missing\")",
            &[(b"a", b"demo/"), (b"job", b"demo")],
            1.0,
        ),
    ];
    for delayed in [false, true] {
        let engine = Engine::default();
        let provider = FixtureProvider::new(0, 1, 0);
        let control = Control::default();
        for (expression, expected_labels, value) in cases {
            let query = engine
                .compile(expression, options(delayed), &control)
                .unwrap();
            let (result, observed) = query
                .collect(
                    &provider,
                    QueryRequest::Range {
                        start_ms: 1000,
                        end_ms: 3000,
                        step_ms: 1000,
                    },
                    &control,
                )
                .unwrap();
            assert_eq!(result.series.len(), 1, "{expression:?}");
            let series = &result.series[0];
            let labels: Vec<_> = series
                .labels
                .0
                .iter()
                .map(|label| (&label.name[..], &label.value[..]))
                .collect();
            assert_eq!(labels, *expected_labels, "{expression:?}");
            assert_eq!(series.points.len(), 3, "{expression:?}");
            for (index, point) in series.points.iter().enumerate() {
                assert_eq!(point.time_ms, (index as i64 + 1) * 1000);
                assert_eq!(float_bits(point), value.to_bits(), "{expression:?}");
            }
            assert_eq!(observed.memory[MemoryKind::Workspace as usize].current, 0);
            provider.assert_closed();
        }
    }
}

#[test]
fn nested_label_replay_retains_disjoint_merged_rows_and_payload_bits() {
    fn first(index: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: [1000, 2000][index],
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(if index == 0 {
                -0.0
            } else {
                f64::from_bits(crate::model::value::STALE_NAN_BITS)
            }),
        }
    }
    fn second(index: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: [1000, 3000][index],
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(f64::from_bits(if index == 0 {
                crate::model::value::STALE_NAN_BITS
            } else {
                0x7ff8_0000_0000_0073
            })),
        }
    }
    let expression = b"label_replace(label_join(label_replace(counter_total,\"instance\",\"\",\"instance\",\".*\"),\"x\",\"/\",\"job\",\"missing\"),\"job\",\"renamed\",\"job\",\".*\")";
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            let mut provider = FixtureProvider::new(2, page, 2);
            provider.series[0].source.sample = first;
            provider.series[1].source.sample = second;
            let engine = Engine::default();
            let control = Control::default();
            let mut settings = options(delayed);
            settings.lookback_ms = 1500;
            let query = engine.compile(expression, settings, &control).unwrap();
            let (result, observed) = query
                .collect(
                    &provider,
                    QueryRequest::Range {
                        start_ms: 1000,
                        end_ms: 4000,
                        step_ms: 1000,
                    },
                    &control,
                )
                .unwrap();
            assert_eq!(result.series.len(), 1);
            let series = &result.series[0];
            let labels: Vec<_> = series
                .labels
                .0
                .iter()
                .map(|label| (&label.name[..], &label.value[..]))
                .collect();
            assert_eq!(
                labels,
                [
                    (b"__name__".as_slice(), b"counter_total".as_slice()),
                    (b"job", b"renamed"),
                    (b"x", b"worker/")
                ]
            );
            let points: Vec<_> = series
                .points
                .iter()
                .map(|point| (point.time_ms, float_bits(point)))
                .collect();
            assert_eq!(
                points,
                [
                    (1000, (-0.0f64).to_bits()),
                    (3000, 0x7ff8_0000_0000_0073),
                    (4000, 0x7ff8_0000_0000_0073)
                ]
            );
            assert_eq!(observed.memory[MemoryKind::Workspace as usize].current, 0);
            provider.assert_closed();
        }
    }
}

#[test]
fn label_replay_keeps_raw_workspace_independent_of_history_length() {
    for page in [1, 17, 1024] {
        let mut peaks = Vec::new();
        for count in [2048, 16384] {
            let engine = Engine::default();
            let provider = FixtureProvider::new(count, page, 2);
            let control = Control::default();
            let query = engine.compile(
                b"count(label_join(label_replace(counter_total,\"x\",\"$1\",\"job\",\"(.*)\"),\"y\",\"/\",\"x\",\"instance\"))",
                EngineOptions { lookback_ms: 1_000_000_000, ..EngineOptions::default() },
                &control,
            ).unwrap();
            let mut sink = RecordingSink::default();
            let observed = query
                .execute(
                    &provider,
                    QueryRequest::Instant {
                        time_ms: count as i64 * 1000,
                    },
                    &control,
                    &mut sink,
                )
                .unwrap();
            assert!(sink.committed && !sink.aborted);
            assert_eq!(observed.output_samples, 1);
            // Both members feed one selector below the label calls.
            assert_eq!(
                provider.series[0]
                    .source
                    .counters
                    .peak
                    .load(Ordering::Relaxed),
                2
            );
            peaks.push(
                [
                    MemoryKind::Workspace,
                    MemoryKind::ProviderHeld,
                    MemoryKind::BorrowedView,
                ]
                .map(|kind| {
                    let memory = observed.memory[kind as usize];
                    assert_eq!(memory.current, 0);
                    memory.peak
                }),
            );
            provider.assert_closed();
        }
        assert_eq!(peaks[0], peaks[1], "page {page}");
    }
}
