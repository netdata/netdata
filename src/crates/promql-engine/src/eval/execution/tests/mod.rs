// SPDX-License-Identifier: GPL-3.0-or-later
use super::*;
use crate::{model::result::OwnedValue, testing::test_storage::FixtureProvider};
use std::sync::atomic::Ordering;

mod absence;
mod aggregations;
mod borrowed_labels;
mod cancellation;
mod clocks;
mod count_values;
mod extended_selectors;
mod grouped_clocks;
mod grouped_operands;
mod histograms;
mod info;
mod joins;
mod label_identity;
mod labels;
mod literals;
mod matrix_arguments;
mod ownership;
mod pointwise;
mod range_functions;
mod ranking;
mod raw_reads;
mod sorting;
mod start_timestamps;
mod statistics;
mod subqueries;

fn local_grouped_operand_provider(page: usize, groups: usize) -> FixtureProvider {
    fn point<const SCALE: u32, const QUADRATIC: bool>(
        index: usize,
    ) -> crate::testing::samples::Sample {
        let tick = (index + 1) as f64;
        crate::testing::samples::Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(
                f64::from(SCALE) * (100.0 + if QUADRATIC { tick * tick } else { tick }),
            ),
        }
    }
    let mut provider = FixtureProvider::new(5, page, groups * 4);
    provider.filter_selectors = true;
    for (position, series) in provider.series.iter_mut().enumerate() {
        let right = position >= groups * 2;
        let row = position % (groups * 2);
        let identity = if right { row / 2 } else { groups - 1 - row / 2 };
        let member = if right { 1 - row % 2 } else { row % 2 };
        series.labels = vec![
            (
                b"__name__".to_vec(),
                if right { b"n_total" } else { b"m_total" }.to_vec(),
            ),
            (b"id".to_vec(), format!("{identity:06}").into_bytes()),
            (b"job".to_vec(), b"worker".to_vec()),
            (b"member".to_vec(), member.to_string().into_bytes()),
        ];
        series.source.sample = if right {
            if member == 0 {
                point::<1, false>
            } else {
                point::<3, false>
            }
        } else if identity.is_multiple_of(2) {
            if member == 0 {
                point::<2, true>
            } else {
                point::<4, true>
            }
        } else if member == 0 {
            point::<8, true>
        } else {
            point::<16, true>
        };
        series.source.counters = Default::default();
    }
    provider
}

fn ordered_binary_provider(page: usize, count: usize) -> FixtureProvider {
    fn point<const SCALE: u32>(index: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(
                (index + 1) as f64 * f64::from(SCALE),
            ),
        }
    }
    let mut provider = FixtureProvider::new(3, page, count * 2);
    provider.filter_selectors = true;
    for (position, series) in provider.series.iter_mut().enumerate() {
        let right = position >= count;
        let identity = count - 1 - position % count;
        series.labels = vec![
            (
                b"__name__".to_vec(),
                if right { b"n" } else { b"m" }.to_vec(),
            ),
            (b"id".to_vec(), format!("{identity:06}").into_bytes()),
            (b"job".to_vec(), b"worker".to_vec()),
        ];
        series.source.sample = if right {
            point::<4>
        } else if identity.is_multiple_of(2) {
            point::<2>
        } else {
            point::<8>
        };
        series.source.counters = Default::default();
    }
    provider
}

fn float_map_join_provider(page: usize) -> FixtureProvider {
    let mut provider = FixtureProvider::new(3, page, 8);
    provider.filter_selectors = true;
    for (index, series) in provider.series.iter_mut().enumerate() {
        series.labels = vec![
            (
                b"__name__".to_vec(),
                if index < 4 { b"a" } else { b"b" }.to_vec(),
            ),
            (
                b"instance".to_vec(),
                [2, 0, 3, 1, 3, 1, 0, 2][index].to_string().into_bytes(),
            ),
        ];
        series.source.counters = Default::default();
    }
    provider
}

fn comparison_set_provider(page: usize) -> FixtureProvider {
    let mut provider = FixtureProvider::new(5, page, 8);
    provider.filter_selectors = true;
    for (index, series) in provider.series.iter_mut().enumerate() {
        series.labels[0].1 = if index < 4 { b"m_total" } else { b"n_total" }.to_vec();
        series.labels[1].1 = (index % 4).to_string().into_bytes();
        series.source.counters = Default::default();
        if index < 4 {
            series.source.sample = |index| {
                let mut sample = crate::testing::test_storage::counter(index);
                sample.value = crate::testing::samples::SampleValue::Float(if index % 2 == 0 {
                    1.0
                } else {
                    -1.0
                });
                sample
            };
        }
    }
    provider
}

#[derive(Default)]
struct RecordingSink {
    begun: bool,
    chunks: usize,
    committed: bool,
    aborted: bool,
    fail_after: Option<usize>,
    cancel: Option<crate::storage::Cancellation>,
    panic_after: Option<usize>,
    reference_accounting: Option<EngineAccounting>,
    fail_begin: bool,
    fail_commit: bool,
    panic_abort: bool,
}

impl RecordingSink {
    fn assert_reference_live(&self) {
        if let Some(accounting) = &self.reference_accounting {
            let observed = accounting.snapshot().cancellation_references;
            assert!(observed.engine_owned.current + observed.external.current > 0);
        }
    }
}

impl OutputSink for RecordingSink {
    fn begin(&mut self, _: OutputHeader) -> Result<(), AccountedVec<u8>> {
        self.assert_reference_live();
        self.begun = true;
        if self.fail_begin {
            return Err(b"sink begin failure".to_vec().into());
        }
        Ok(())
    }
    fn chunk(&mut self, _: OutputChunk<'_>) -> Result<(), AccountedVec<u8>> {
        self.assert_reference_live();
        self.chunks += 1;
        assert_ne!(self.panic_after, Some(self.chunks), "injected output panic");
        if let Some(cancel) = &self.cancel
            && self.chunks == 2
        {
            cancel.cancel();
        }
        if self.fail_after == Some(self.chunks) {
            return Err(b"sink failure".to_vec().into());
        }
        Ok(())
    }
    fn commit(&mut self, observations: &QueryObservations) -> Result<(), AccountedVec<u8>> {
        self.assert_reference_live();
        if self.reference_accounting.is_some() {
            let refs = observations.cancellation_references;
            assert_eq!(refs.engine_owned.current + refs.external.current, 1);
            assert_eq!(
                observations.memory[MemoryKind::Accounting as usize].current,
                QueryAccounting::allocation_bytes()
            );
        }
        if self.fail_commit {
            return Err(b"sink commit failure".to_vec().into());
        }
        self.committed = true;
        Ok(())
    }
    fn abort(&mut self) {
        self.assert_reference_live();
        self.committed = false;
        self.aborted = true;
        assert!(!self.panic_abort, "synthetic sink abort panic");
    }
}

fn second_value(index: usize) -> crate::testing::samples::Sample {
    let mut sample = crate::testing::test_storage::counter(index);
    sample.value = crate::testing::samples::SampleValue::Float(2.0);
    sample
}

fn options(delayed: bool) -> EngineOptions {
    EngineOptions {
        delayed_name_removal: delayed,
        start_timestamps: delayed,
        ..EngineOptions::default()
    }
}

fn float_bits(point: &crate::model::result::OutputPoint) -> u64 {
    let OwnedValue::Float(value) = point.value else {
        panic!("expected float")
    };
    value.to_bits()
}

fn is_duplicate(error: &ExecutionError) -> bool {
    matches!(
        error,
        ExecutionError::Evaluation(EvaluationError::Invalid(
            "vector cannot contain metrics with the same labelset"
        ))
    )
}

fn diagnostic_sample(index: usize) -> crate::testing::samples::Sample {
    let mut sample = crate::testing::test_storage::counter(index);
    sample.value = crate::testing::samples::SampleValue::Float(index as f64);
    sample
}

fn mixed_range_sample(index: usize) -> crate::testing::samples::Sample {
    use crate::testing::samples::{IntegerHistogram, SampleValue};
    use crate::{histogram::FloatHistogram, model::value::STALE_NAN_BITS};
    let mut sample = diagnostic_sample(index);
    sample.value = match index {
        0 | 3 => SampleValue::Float(5.0),
        1 => SampleValue::IntegerHistogram(IntegerHistogram {
            zero_threshold: 0.001,
            zero_count: 2,
            count: 2,
            sum: 0.0001,
            ..IntegerHistogram::default()
        }),
        2 => SampleValue::FloatHistogram(FloatHistogram {
            zero_threshold: 0.001,
            zero_count: 1.0,
            count: 1.0,
            sum: 0.00001,
            ..FloatHistogram::default()
        }),
        4 => SampleValue::Float(f64::from_bits(0x7ff8_0000_0000_0042)),
        5 => SampleValue::Float(f64::from_bits(0x7ff8_0000_0000_0043)),
        6 => SampleValue::Float(f64::from_bits(STALE_NAN_BITS)),
        7 => SampleValue::Float(-0.0),
        8 => SampleValue::Float(0.0),
        _ => unreachable!(),
    };
    sample
}

fn native_range_sample(index: usize) -> crate::testing::samples::Sample {
    use crate::histogram::{FloatHistogram, Span};
    use crate::testing::samples::{Sample, SampleValue};
    Sample {
        time_ms: (index as i64 + 1) * 1000,
        start_time_ms: 0,
        value: SampleValue::FloatHistogram(FloatHistogram {
            schema: 0,
            zero_threshold: 0.001,
            zero_count: 2.0,
            count: 8.0,
            sum: (index + 1) as f64,
            positive_spans: Some(
                vec![Span {
                    offset: 0,
                    length: 3,
                }]
                .into(),
            ),
            positive_buckets: Some(vec![1.0, 2.0, 3.0].into()),
            ..FloatHistogram::default()
        }),
    }
}

fn mapped_group_provider(page: usize, groups: usize) -> FixtureProvider {
    fn counter<const SCALE: u64>(index: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(
                (index as u64 + 1) as f64 * SCALE as f64,
            ),
        }
    }
    let mut provider = FixtureProvider::new(5, page, groups * 2);
    for (index, series) in provider.series.iter_mut().enumerate() {
        let group = groups - 1 - index / 2;
        series.labels = vec![
            (b"__name__".to_vec(), b"counter_total".to_vec()),
            (b"instance".to_vec(), format!("g{group:04}").into_bytes()),
            (b"member".to_vec(), (index % 2).to_string().into_bytes()),
        ];
        series.source.sample = if group.is_multiple_of(2) {
            counter::<1>
        } else {
            counter::<2>
        };
        series.source.counters = Default::default();
    }
    provider
}

fn native_group_provider<const BUCKETS: bool>(page: usize, groups: usize) -> FixtureProvider {
    fn point<const COUNT: u64, const SUM: u64, const BUCKETS: bool>(
        index: usize,
    ) -> crate::testing::samples::Sample {
        let time = (index + 1) as f64;
        crate::testing::samples::Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::FloatHistogram(
                crate::histogram::FloatHistogram {
                    schema: if BUCKETS {
                        crate::histogram::CUSTOM_BUCKETS_SCHEMA
                    } else {
                        0
                    },
                    zero_threshold: if BUCKETS { 0.0 } else { 128.0 },
                    zero_count: if BUCKETS { 0.0 } else { COUNT as f64 * time },
                    count: COUNT as f64 * time,
                    sum: SUM as f64 * time * time,
                    positive_spans: BUCKETS.then(|| {
                        vec![crate::histogram::Span {
                            offset: 1,
                            length: 1,
                        }]
                        .into()
                    }),
                    positive_buckets: BUCKETS.then(|| vec![COUNT as f64 * time].into()),
                    custom_values: BUCKETS.then(|| vec![1.0, 3.0].into()),
                    ..crate::histogram::FloatHistogram::default()
                },
            ),
        }
    }
    let mut provider = mapped_group_provider(page, groups);
    for (index, series) in provider.series.iter_mut().enumerate() {
        let group = groups - 1 - index / 2;
        series.source.sample = match (group.is_multiple_of(2), index % 2) {
            (true, 0) => point::<1, 2, BUCKETS>,
            (true, _) => point::<3, 12, BUCKETS>,
            (false, 0) => point::<1, 4, BUCKETS>,
            (false, _) => point::<3, 24, BUCKETS>,
        };
    }
    provider
}
