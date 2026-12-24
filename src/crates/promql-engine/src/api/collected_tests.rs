// SPDX-License-Identifier: GPL-3.0-or-later
//! What `Collected` makes of the parts that the engine sends.
use super::{
    ErrorKind,
    answer::{Collected, Histogram, Labels, Value},
};
use crate::{
    base::accounting::QueryAccounting,
    eval::execution::ExecutionError,
    frontend::ast::ValueType,
    histogram::{CUSTOM_BUCKETS_SCHEMA, FloatHistogram, GAUGE, Span, call::DUPLICATE_LABELSET},
    model::{
        result::{OutputChunk, OutputHeader, OutputSink},
        value::{SampleRef, SampleValueRef},
    },
    plan::rules::EvaluationError,
    storage::{Control, LabelRef},
};

/// Sends parts to a new `Collected`, and takes the series of its answer.
fn collect(
    value_type: ValueType,
    send: impl FnOnce(&mut Collected<'_>) -> Result<(), ExecutionError>,
) -> Result<Vec<super::AnswerSeries>, ExecutionError> {
    let (control, account) = (Control::default(), QueryAccounting::default());
    let mut collected = Collected::new(&control, &account);
    collected.begin(OutputHeader {
        value_type,
        start_ms: 0,
        end_ms: 2000,
        step_ms: 1000,
    });
    send(&mut collected)?;
    collected.commit(&account.snapshot())?;
    match collected.answer().value {
        Value::Vector(series) | Value::Matrix(series) => Ok(series),
        value => panic!("no series: {value:?}"),
    }
}

/// One point of the series `id`, whose only label is `id`, or no label when `label` is empty.
fn put(
    collected: &mut Collected<'_>,
    id: usize,
    label: &str,
    time_ms: i64,
    value: SampleValueRef<'_>,
) -> Result<(), ExecutionError> {
    let label = LabelRef {
        name: b"id",
        value: label.as_bytes(),
    };
    collected.chunk(OutputChunk::Series {
        series_id: id,
        labels: if label.value.is_empty() {
            &[]
        } else {
            std::slice::from_ref(&label)
        },
        points: &[SampleRef {
            time_ms,
            start_time_ms: 0,
            value,
        }],
    })
}

fn float(value: usize) -> SampleValueRef<'static> {
    SampleValueRef::Float(value as f64)
}

fn floats(series: &super::AnswerSeries) -> Vec<(i64, f64)> {
    let points = series.floats.iter();
    points.map(|point| (point.time_ms, point.value)).collect()
}

fn id(labels: &Labels) -> String {
    let (_, value) = labels.iter().next().unwrap();
    String::from_utf8(value.to_vec()).unwrap()
}

#[test]
fn two_values_of_one_series_at_one_time_are_an_error() {
    let result = collect(ValueType::Matrix, |collected| {
        for series in [5, 9] {
            put(collected, series, "before", 1000, float(7))?;
        }
        collected.final_identity(5, 5, &[])?;
        collected.final_identity(9, 5, &[])
    });
    assert!(matches!(
        result,
        Err(ExecutionError::Evaluation(EvaluationError::Invalid(
            DUPLICATE_LABELSET
        )))
    ));
}

#[test]
fn merged_series_are_in_the_order_of_time() {
    for count in [2049, 100_000] {
        let series = collect(ValueType::Matrix, |collected| {
            for tick in 0..count {
                put(collected, tick % 2, "before", tick as i64, float(tick))?;
            }
            collected.final_identity(0, 0, &[])?;
            collected.final_identity(1, 0, &[])
        });
        let [series] = &*series.unwrap() else {
            panic!("both have the same final labels");
        };
        assert_eq!(series.labels, Labels::default());
        let expected: Vec<_> = (0..count).map(|tick| (tick as i64, tick as f64)).collect();
        assert_eq!(floats(series), expected);
    }
}

#[test]
fn a_series_keeps_its_first_labels_and_its_place() {
    let sent = [2, 0, 9, 2, 1, 0];
    let series = collect(ValueType::Vector, |collected| {
        for (tick, &series) in sent.iter().enumerate() {
            let label = format!("chunk {tick}");
            put(collected, series, &label, tick as i64, float(tick))?;
        }
        Ok(())
    });
    let found: Vec<_> = series
        .unwrap()
        .iter()
        .map(|series| (id(&series.labels), floats(series)))
        .collect();
    let expected = [
        ("chunk 0", vec![(0, 0.0), (3, 3.0)]),
        ("chunk 1", vec![(1, 1.0), (5, 5.0)]),
        ("chunk 2", vec![(2, 2.0)]),
        ("chunk 4", vec![(4, 4.0)]),
    ];
    assert_eq!(found, expected.map(|(id, points)| (id.to_owned(), points)));
}

#[test]
fn a_matrix_is_sorted_and_equal_labels_keep_their_order() {
    let series = collect(ValueType::Matrix, |collected| {
        for (series, label) in ["z", "a", "a"].into_iter().enumerate() {
            put(collected, series, label, 0, float(series))?;
        }
        Ok(())
    });
    let series = series.unwrap();
    let found: Vec<_> = series
        .iter()
        .map(|series| (id(&series.labels), series.floats[0].value))
        .collect();
    assert_eq!(
        found,
        [("a", 1.0), ("a", 2.0), ("z", 0.0)].map(|(id, value)| (id.to_owned(), value))
    );
}

#[test]
fn an_instant_with_both_kinds_shows_the_histogram() {
    let histogram = FloatHistogram::default();
    let series = collect(ValueType::Vector, |collected| {
        put(collected, 0, "a", 0, float(1))?;
        let value = SampleValueRef::FloatHistogram(histogram.as_ref());
        put(collected, 1, "b", 0, value)?;
        collected.final_identity(0, 0, &[])?;
        collected.final_identity(1, 0, &[])
    });
    let [series] = &*series.unwrap() else {
        panic!("one series");
    };
    assert!(series.floats.is_empty());
    assert_eq!(series.histograms.len(), 1);
}

#[test]
fn a_histogram_keeps_all_bits_and_empty_lists() {
    for schema in [0, CUSTOM_BUCKETS_SCHEMA] {
        let source = FloatHistogram {
            reset_hint: GAUGE,
            schema,
            zero_threshold: -0.0,
            zero_count: f64::from_bits(0x7ff8_0000_0000_0123),
            count: f64::NEG_INFINITY,
            sum: f64::from_bits(0xfff8_0000_0000_0456),
            positive_spans: Some(Vec::new()),
            negative_spans: None,
            positive_buckets: None,
            negative_buckets: Some(Vec::new()),
            custom_values: Some(Vec::new().into()),
        };
        let series = collect(ValueType::Vector, |collected| {
            let value = SampleValueRef::FloatHistogram(source.as_ref());
            put(collected, 0, "a", 0, value)
        });
        let histogram: &Histogram = &series.unwrap()[0].histograms[0].value;
        let found = histogram.inner();
        // The text of Rust tells -0 from 0, and the bits tell the NaNs.
        assert_eq!(format!("{found:?}"), format!("{source:?}"));
        let bits =
            |histogram: &FloatHistogram| [histogram.zero_count, histogram.sum].map(f64::to_bits);
        assert_eq!(bits(found), bits(&source));
    }
}

#[test]
fn buckets_without_bounds_are_an_error() {
    let source = FloatHistogram {
        schema: CUSTOM_BUCKETS_SCHEMA,
        positive_spans: Some(vec![Span {
            offset: 0,
            length: 3,
        }]),
        positive_buckets: Some(vec![1.0, 2.0, 3.0]),
        custom_values: Some(vec![1.0].into()),
        ..FloatHistogram::default()
    };
    let series = collect(ValueType::Vector, |collected| {
        let value = SampleValueRef::FloatHistogram(source.as_ref());
        put(collected, 0, "a", 0, value)
    });
    let error = series.unwrap()[0].histograms[0]
        .value
        .buckets()
        .unwrap_err();
    assert_eq!(error.kind(), ErrorKind::Evaluation);
}
