// SPDX-License-Identifier: GPL-3.0-or-later
//! The answer of a query. The points of a series arrive over the whole evaluation, so they wait here, as small as
//! possible, until the evaluation ends.
use crate::{
    base::accounting::{QueryAccounting, QueryObservations},
    eval::execution::ExecutionError,
    frontend::ast::ValueType,
    histogram::{
        iterator::{AllFloatBucketIterator, Bucket},
        work::HistogramWork,
    },
    model::{
        annotations::Severity,
        result::{OutputChunk, OutputHeader, OutputSink, OwnedValue, duplicate_series},
        value::{SampleRef, SampleValueRef},
    },
    plan::rules::EvaluationError,
    storage::{Control, ControlStride, Interrupted, LabelsRef},
};
use std::{
    collections::TryReserveError,
    fmt,
    time::{Duration, Instant},
};

/// The labels of a series in an answer, in the order of their names.
#[derive(Clone, Debug, Default, Eq, Ord, PartialEq, PartialOrd)]
pub struct Labels(Vec<(Vec<u8>, Vec<u8>)>);

impl Labels {
    /// The names and the values.
    pub fn iter(&self) -> impl Iterator<Item = (&[u8], &[u8])> {
        self.0.iter().map(|(name, value)| (&**name, &**value))
    }
}

/// `{instance="a", job="b"}`.
impl fmt::Display for Labels {
    fn fmt(&self, out: &mut fmt::Formatter<'_>) -> fmt::Result {
        out.write_str("{")?;
        for (index, (name, value)) in self.iter().enumerate() {
            let comma = if index == 0 { "" } else { ", " };
            let (name, value) = (
                String::from_utf8_lossy(name),
                go_regex::quote::quoted(value),
            );
            write!(out, "{comma}{name}={value}")?;
        }
        out.write_str("}")
    }
}

/// A histogram in an answer.
#[derive(Clone, Debug, PartialEq)]
pub struct Histogram {
    pub count: f64,
    pub sum: f64,
    /// The buckets that are not empty, from the lowest one.
    pub buckets: Vec<Bucket>,
}

/// A value at a time, which is in milliseconds since 1970.
#[derive(Clone, Copy, Debug, PartialEq)]
pub struct Point<T> {
    pub time_ms: i64,
    pub value: T,
}

/// A series of an answer. The points are in the order of time.
#[derive(Clone, Debug, PartialEq)]
pub struct AnswerSeries<L = Labels, H = Histogram> {
    pub labels: L,
    pub floats: Vec<Point<f64>>,
    pub histograms: Vec<Point<H>>,
}

/// The value of an expression.
#[derive(Clone, Debug, PartialEq)]
pub enum Value<L = Labels, H = Histogram> {
    Scalar(Point<f64>),
    String(Point<Vec<u8>>),
    /// Each series has one point, a float or a histogram. The order says something only for functions such as `sort`.
    Vector(Vec<AnswerSeries<L, H>>),
    /// In the order of the labels.
    Matrix(Vec<AnswerSeries<L, H>>),
}

/// What a query gives.
#[derive(Clone, Debug, PartialEq)]
pub struct Answer<L = Labels, H = Histogram> {
    pub value: Value<L, H>,
    /// What can make the value wrong, such as a function for counters over a gauge.
    pub warnings: Vec<Vec<u8>>,
    pub infos: Vec<Vec<u8>>,
}

/// How an answer keeps labels and histograms. A caller that only writes an answer in some format can keep them in it from
/// the start, which needs less memory than [`Labels`] and [`Histogram`].
pub trait AnswerFormat {
    /// The order must be that of the label sets: by the first name that differs or else its value.
    type Labels: Ord;
    type Histogram;

    fn labels(&self, labels: LabelsRef<'_>) -> Self::Labels;
    fn histogram(&self, time_ms: i64, histogram: Histogram) -> Self::Histogram;
}

/// The format of [`Labels`] and [`Histogram`].
pub(super) struct Owned;

impl AnswerFormat for Owned {
    type Labels = Labels;
    type Histogram = Histogram;

    fn labels(&self, labels: LabelsRef<'_>) -> Labels {
        let copy = labels
            .iter()
            .map(|label| (label.name.to_vec(), label.value.to_vec()));
        Labels(copy.collect())
    }

    fn histogram(&self, _: i64, histogram: Histogram) -> Histogram {
        histogram
    }
}

/// Collects the answer while the engine evaluates the query.
pub(super) struct Collected<'a, F: AnswerFormat> {
    format: &'a F,
    control: &'a Control,
    account: &'a QueryAccounting,
    value_type: ValueType,
    scalar: Option<Point<f64>>,
    string: Option<Point<Vec<u8>>>,
    series: Vec<AnswerSeries<F::Labels, F::Histogram>>,
    /// The position in `series` + 1 for each series ID, 0 for none.
    positions: Vec<usize>,
    warnings: Vec<Vec<u8>>,
    infos: Vec<Vec<u8>>,
    pub(super) sorting: Duration,
}

impl<'a, F: AnswerFormat> Collected<'a, F> {
    pub(super) fn new(format: &'a F, control: &'a Control, account: &'a QueryAccounting) -> Self {
        Self {
            format,
            control,
            account,
            value_type: ValueType::Invalid,
            scalar: None,
            string: None,
            series: Vec::new(),
            positions: Vec::new(),
            warnings: Vec::new(),
            infos: Vec::new(),
            sorting: Duration::ZERO,
        }
    }

    /// Of a query that did not fail.
    pub(super) fn answer(self) -> Answer<F::Labels, F::Histogram> {
        const SENT: &str = "the engine sent the value";
        Answer {
            value: match self.value_type {
                ValueType::Scalar => Value::Scalar(self.scalar.expect(SENT)),
                ValueType::String => Value::String(self.string.expect(SENT)),
                ValueType::Vector => Value::Vector(self.series),
                ValueType::Matrix => Value::Matrix(self.series),
                ValueType::Invalid => unreachable!("a compiled expression has a type"),
            },
            warnings: self.warnings,
            infos: self.infos,
        }
    }

    fn position(&self, id: usize) -> Option<usize> {
        self.positions.get(id)?.checked_sub(1)
    }

    /// The labels of a known series are not looked at.
    fn series(
        &mut self,
        id: usize,
        labels: LabelsRef<'_>,
    ) -> &mut AnswerSeries<F::Labels, F::Histogram> {
        let position = self.position(id).unwrap_or_else(|| {
            if self.positions.len() <= id {
                self.positions.resize(id + 1, 0);
            }
            self.series.push(AnswerSeries {
                labels: self.format.labels(labels),
                floats: Vec::new(),
                histograms: Vec::new(),
            });
            self.positions[id] = self.series.len();
            self.series.len() - 1
        });
        &mut self.series[position]
    }
}

impl<F: AnswerFormat> OutputSink for Collected<'_, F> {
    fn begin(&mut self, header: OutputHeader) {
        self.value_type = header.value_type;
    }

    fn chunk(&mut self, chunk: OutputChunk<'_>) -> Result<(), ExecutionError> {
        match chunk {
            OutputChunk::Annotations(annotations) => {
                for note in annotations.iter() {
                    let notes = match note.severity {
                        Severity::Info => &mut self.infos,
                        Severity::Warning => &mut self.warnings,
                    };
                    notes.push(note.message.to_vec());
                }
            }
            OutputChunk::Scalar { time_ms, value } => self.scalar = Some(Point { time_ms, value }),
            OutputChunk::String { time_ms, value } => {
                let value = value.to_vec();
                self.string = Some(Point { time_ms, value });
            }
            OutputChunk::Series {
                series_id,
                labels,
                points,
            } => {
                let (format, account) = (self.format, self.account);
                let series = self.series(series_id, labels);
                for point in points {
                    let time_ms = point.time_ms;
                    match point.value {
                        SampleValueRef::Float(value) => {
                            push(&mut series.floats, Point { time_ms, value })?;
                        }
                        _ => {
                            let value = format.histogram(time_ms, histogram(point, account)?);
                            push(&mut series.histograms, Point { time_ms, value })?;
                        }
                    }
                }
            }
        }
        Ok(())
    }

    fn final_identity(
        &mut self,
        source: usize,
        canonical: usize,
        labels: LabelsRef<'_>,
    ) -> Result<(), ExecutionError> {
        let position = |id| self.position(id).expect("a delivered series");
        let (source, target) = (position(source), position(canonical));
        if source == target {
            self.series[target].labels = self.format.labels(labels);
            return Ok(());
        }
        let floats = std::mem::take(&mut self.series[source].floats);
        let histograms = std::mem::take(&mut self.series[source].histograms);
        merge(&mut self.series[target].floats, floats)?;
        merge(&mut self.series[target].histograms, histograms)
    }

    fn commit(&mut self, _: &QueryObservations) -> Result<(), ExecutionError> {
        // A series that was merged into another one has no points left.
        self.series
            .retain(|series| !series.floats.is_empty() || !series.histograms.is_empty());
        if self.value_type == ValueType::Matrix && !self.series.is_empty() {
            let started = Instant::now();
            let stride = ControlStride::new(self.control);
            // Go's sort decides the order of equal label sets.
            go_std::sort::try_sort_by_with(
                &mut self.series,
                |a, b| Ok::<_, Interrupted>(a.labels.cmp(&b.labels)),
                || stride.step(),
            )?;
            self.sorting = started.elapsed();
        }
        if self.value_type == ValueType::Vector {
            // An instant that has both kinds shows the histogram.
            for series in &mut self.series {
                if !series.histograms.is_empty() {
                    series.floats = Vec::new();
                }
            }
        }
        Ok(())
    }
}

/// Only the query fails. A growth of the points without `try_reserve` would end the process.
fn no_memory(_: TryReserveError) -> ExecutionError {
    ExecutionError::Sink(b"not enough memory for the answer".to_vec())
}

fn push<T>(points: &mut Vec<Point<T>>, point: Point<T>) -> Result<(), ExecutionError> {
    points.try_reserve(1).map_err(no_memory)?;
    points.push(point);
    Ok(())
}

/// Merges two lists that are in the order of time.
fn merge<T>(target: &mut Vec<Point<T>>, source: Vec<Point<T>>) -> Result<(), ExecutionError> {
    let Some(first) = source.first() else {
        return Ok(());
    };
    let ordered = target
        .last()
        .is_none_or(|last| last.time_ms < first.time_ms);
    target.try_reserve(source.len()).map_err(no_memory)?;
    target.extend(source);
    if !ordered {
        // Two points of one time are an error, so their order does not matter, and this sort needs no memory.
        target.sort_unstable_by_key(|point| point.time_ms);
        if target
            .windows(2)
            .any(|pair| pair[0].time_ms == pair[1].time_ms)
        {
            return Err(duplicate_series());
        }
    }
    Ok(())
}

fn histogram(
    sample: &SampleRef<'_>,
    account: &QueryAccounting,
) -> Result<Histogram, ExecutionError> {
    let work = HistogramWork::new(account);
    let converted;
    let histogram = match sample.value {
        SampleValueRef::FloatHistogram(histogram) => histogram,
        value => {
            converted = OwnedValue::copy_from_with(value, work);
            let SampleValueRef::FloatHistogram(histogram) = converted.as_ref() else {
                unreachable!("a histogram stays one");
            };
            histogram
        }
    };
    let mut result = Histogram {
        count: histogram.count,
        sum: histogram.sum,
        buckets: Vec::new(),
    };
    let mut buckets =
        AllFloatBucketIterator::new_with(histogram, false, work).map_err(EvaluationError::from)?;
    while buckets.advance_with(work).map_err(EvaluationError::from)? {
        let bucket = buckets.at();
        if bucket.count != 0.0 {
            result.buckets.push(bucket);
        }
    }
    Ok(result)
}
