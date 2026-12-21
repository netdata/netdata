// SPDX-License-Identifier: GPL-3.0-or-later
// Ordinary buffer replay derives from pinned storage/buffer.go and matrixIterSlice; see NOTICE.
use crate::model::value::SampleValueRef;

/// A point copied into the historical ring exposes only the fields of its bucket layout.
pub(crate) fn window_value(
    value: SampleValueRef<'_>,
    time_ms: i64,
    end_ms: i64,
) -> SampleValueRef<'_> {
    match value {
        SampleValueRef::FloatHistogram(mut histogram) if time_ms < end_ms => {
            if histogram.schema == crate::histogram::CUSTOM_BUCKETS_SCHEMA {
                histogram.zero_threshold = 0.0;
                histogram.zero_count = 0.0;
                histogram.negative_spans = None;
                histogram.negative_buckets = None;
            } else {
                histogram.custom_values = None;
            }
            SampleValueRef::FloatHistogram(histogram)
        }
        value => value,
    }
}

// Interim: kept only so that the never-read progress fields keep their size until their own patch.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(crate) struct Geometry {
    first_end_ms: i64,
    range_ms: i64,
    buffer_ms: Option<i64>,
    step_ms: i64,
    data_bounds: [i64; 2],
    statistics: bool,
    reduce_delta: bool,
}
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(crate) struct Start {
    target_ms: i64,
    histograms_allocated: bool,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(crate) struct Progress {
    geometry: Geometry,
    end_ms: i64,
    last_time_ms: i64,
    current_time_ms: Option<i64>,
    histograms_allocated: bool,
    start: Option<Start>,
    pub(crate) sample_units: u64,
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{
        functions::range::rolling::first_window_tick,
        histogram::{FloatHistogram, Span},
        model::value::{Sample, SampleValue},
    };

    // A point is projected at the first evaluation that admits it, as the streaming
    // evaluator's first_window_view does for a buffered (step 1000, range 3000) matrix.
    #[test]
    fn matrix_copy_phase_preserves_buffered_and_direct_native_fields() {
        fn custom(index: usize) -> Sample {
            Sample {
                time_ms: [500, 2000][index],
                start_time_ms: 0,
                value: SampleValue::FloatHistogram(FloatHistogram {
                    schema: crate::histogram::CUSTOM_BUCKETS_SCHEMA,
                    zero_threshold: [0.001, 0.002][index],
                    zero_count: 7.0 + index as f64,
                    count: 1.0,
                    sum: 1.0,
                    custom_values: Some(vec![1.0].into()),
                    positive_spans: Some(
                        vec![Span {
                            offset: 0,
                            length: 1,
                        }]
                        .into(),
                    ),
                    positive_buckets: Some(vec![1.0].into()),
                    negative_spans: Some(
                        vec![Span {
                            offset: 1,
                            length: 1,
                        }]
                        .into(),
                    ),
                    negative_buckets: Some(vec![2.0].into()),
                    ..FloatHistogram::default()
                }),
            }
        }
        fn exponential(index: usize) -> Sample {
            let mut sample = custom(index);
            let SampleValue::FloatHistogram(histogram) = &mut sample.value else {
                unreachable!()
            };
            histogram.schema = 0;
            sample
        }
        for end_ms in [2000, 3000] {
            for make in [custom as fn(usize) -> Sample, exponential] {
                let mut count = 0;
                for index in 0..2 {
                    let sample = make(index);
                    let tick = first_window_tick(sample.time_ms, 2000, end_ms, 1000);
                    let value = window_value(sample.as_ref().value, sample.time_ms, tick);
                    let SampleValueRef::FloatHistogram(histogram) = value else {
                        panic!("native point")
                    };
                    let direct = sample.time_ms == 2000;
                    if histogram.schema == crate::histogram::CUSTOM_BUCKETS_SCHEMA {
                        assert_eq!(histogram.zero_threshold, if direct { 0.002 } else { 0.0 });
                        assert_eq!(histogram.zero_count, if direct { 8.0 } else { 0.0 });
                        assert_eq!(histogram.negative_buckets.is_some(), direct);
                        assert_eq!(histogram.custom_values, Some([1.0].as_slice()));
                    } else {
                        assert_eq!(histogram.zero_threshold, if direct { 0.002 } else { 0.001 });
                        assert_eq!(histogram.zero_count, if direct { 8.0 } else { 7.0 });
                        assert!(histogram.negative_buckets.is_some());
                        assert_eq!(histogram.custom_values.is_some(), direct);
                    }
                    count += 1;
                }
                assert_eq!(count, 2);
            }
        }
    }
}
