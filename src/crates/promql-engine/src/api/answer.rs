// SPDX-License-Identifier: GPL-3.0-or-later
//! The answer of a query. The points of a series arrive over the whole evaluation, so they wait here, as small as
//! possible, until the evaluation ends.
use super::Error;
use crate::{
    base::{
        accounting::{QueryAccounting, QueryObservations},
        statistics::{OwnedSamples, weight},
    },
    eval::execution::ExecutionError,
    frontend::ast::ValueType,
    histogram::{
        FloatHistogram,
        iterator::{AllFloatBucketIterator, Bucket},
        work::HistogramWork,
    },
    model::{
        annotations::Severity,
        result::{OutputChunk, OutputHeader, OutputSink, duplicate_series},
        value::SampleValueRef,
    },
    plan::rules::EvaluationError,
    storage::{Control, ControlStride, Interrupted, LabelsRef},
};
use std::{
    collections::TryReserveError,
    fmt,
    time::{Duration, Instant},
};

/// The labels of a series in an answer, in the order of their names. One block of memory: each name and each value after
/// its length.
#[derive(Clone, Default, Eq, Hash, PartialEq)]
pub struct Labels(Box<[u8]>);

const LENGTH: usize = 4;

impl Labels {
    fn new(labels: LabelsRef<'_>) -> Self {
        let fields = || labels.iter().flat_map(|label| [label.name, label.value]);
        let mut bytes = Vec::with_capacity(fields().map(|field| LENGTH + field.len()).sum());
        for field in fields() {
            // The engine refuses a label of 16 MiB.
            bytes.extend_from_slice(&(field.len() as u32).to_le_bytes());
            bytes.extend_from_slice(field);
        }
        Self(bytes.into())
    }

    /// None when the series does not have the label.
    pub fn get(&self, name: impl AsRef<[u8]>) -> Option<&[u8]> {
        let name = name.as_ref();
        self.iter()
            .find(|label| label.0 == name)
            .map(|label| label.1)
    }

    /// The names and the values.
    pub fn iter(&self) -> impl Iterator<Item = (&[u8], &[u8])> {
        let mut rest = &*self.0;
        let mut field = move || {
            let (length, after) = rest.split_first_chunk::<LENGTH>()?;
            let (field, after) = after.split_at(u32::from_le_bytes(*length) as usize);
            rest = after;
            Some(field)
        };
        std::iter::from_fn(move || Some((field()?, field()?)))
    }
}

impl Ord for Labels {
    fn cmp(&self, other: &Self) -> std::cmp::Ordering {
        self.iter().cmp(other.iter())
    }
}

impl PartialOrd for Labels {
    fn partial_cmp(&self, other: &Self) -> Option<std::cmp::Ordering> {
        Some(self.cmp(other))
    }
}

impl fmt::Debug for Labels {
    fn fmt(&self, out: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(out, "{self}")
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
pub struct Histogram(FloatHistogram);

impl Histogram {
    fn new(sample: SampleValueRef<'_>, work: HistogramWork<'_>) -> Self {
        Self(match sample {
            SampleValueRef::FloatHistogram(histogram) => histogram.to_owned_fields_with(work),
            SampleValueRef::IntegerHistogram(histogram) => histogram.to_float_with(work),
            SampleValueRef::Float(_) => unreachable!("not a histogram"),
        })
    }

    pub fn count(&self) -> f64 {
        self.0.count
    }

    pub fn sum(&self) -> f64 {
        self.0.sum
    }

    /// The buckets that are not empty, from the lowest one. An error when the histogram has more buckets than bounds.
    pub fn buckets(&self) -> Result<Vec<Bucket>, Error> {
        let account = QueryAccounting::default();
        let work = HistogramWork::new(&account);
        let error = |error| Error::from(ExecutionError::from(EvaluationError::from(error)));
        let mut all = Vec::new();
        let mut buckets =
            AllFloatBucketIterator::new_with(self.0.as_ref(), false, work).map_err(error)?;
        while buckets.advance_with(work).map_err(error)? {
            if buckets.at().count != 0.0 {
                all.push(buckets.at());
            }
        }
        Ok(all)
    }

    #[cfg(any(test, feature = "fixtures"))]
    pub(crate) fn inner(&self) -> &FloatHistogram {
        &self.0
    }
}

/// A value at a time, which is in milliseconds since 1970.
#[derive(Clone, Copy, Debug, PartialEq)]
pub struct Point<T> {
    pub time_ms: i64,
    pub value: T,
}

/// A series of an answer. The points are in the order of time.
#[derive(Clone, Debug, PartialEq)]
pub struct AnswerSeries {
    pub labels: Labels,
    pub floats: Vec<Point<f64>>,
    // Hidden, as in `storage`: no data source can give the engine a histogram yet.
    #[doc(hidden)]
    pub histograms: Vec<Point<Histogram>>,
}

/// The value of an expression.
#[derive(Clone, Debug, PartialEq)]
pub enum Value {
    Scalar(Point<f64>),
    String(Point<Vec<u8>>),
    /// Each series has one point. The order says something only for functions such as `sort`.
    Vector(Vec<AnswerSeries>),
    /// In the order of the labels.
    Matrix(Vec<AnswerSeries>),
}

/// What a query gives.
#[derive(Clone, Debug, PartialEq)]
pub struct Answer {
    pub value: Value,
    /// What can make the value wrong, such as a quantile that is not between 0 and 1.
    pub warnings: Vec<Vec<u8>>,
    /// What can be a mistake in the expression, such as a function for counters over a metric with the name of a gauge.
    pub infos: Vec<Vec<u8>>,
}

/// Collects the answer while the engine evaluates the query.
pub(crate) struct Collected<'a> {
    control: &'a Control,
    account: &'a QueryAccounting,
    header: Option<OutputHeader>,
    scalar: Option<Point<f64>>,
    string: Option<Point<Vec<u8>>>,
    series: Vec<AnswerSeries>,
    /// The position in `series` + 1 for each series ID, 0 for none.
    positions: Vec<usize>,
    warnings: Vec<Vec<u8>>,
    infos: Vec<Vec<u8>>,
    /// The samples of the series count in `peakSamples`, as in Prometheus.
    held: OwnedSamples,
    pub(super) sorting: Duration,
}

impl<'a> Collected<'a> {
    pub(super) fn new(control: &'a Control, account: &'a QueryAccounting) -> Self {
        Self {
            control,
            account,
            header: None,
            scalar: None,
            string: None,
            series: Vec::new(),
            positions: Vec::new(),
            warnings: Vec::new(),
            infos: Vec::new(),
            held: OwnedSamples::new(account, 0),
            sorting: Duration::ZERO,
        }
    }

    #[cfg(any(test, feature = "fixtures"))]
    pub(crate) fn header(&self) -> OutputHeader {
        self.header.expect("the engine began the answer")
    }

    /// Of a query that did not fail.
    pub(crate) fn answer(self) -> Answer {
        const SENT: &str = "the engine sent the value";
        Answer {
            value: match self.value_type() {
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

    fn value_type(&self) -> ValueType {
        self.header
            .map_or(ValueType::Invalid, |header| header.value_type)
    }

    fn position(&self, id: usize) -> Option<usize> {
        self.positions.get(id)?.checked_sub(1)
    }

    /// The labels of a known series are not looked at.
    fn series(&mut self, id: usize, labels: LabelsRef<'_>) -> &mut AnswerSeries {
        let position = self.position(id).unwrap_or_else(|| {
            if self.positions.len() <= id {
                self.positions.resize(id + 1, 0);
            }
            self.series.push(AnswerSeries {
                labels: Labels::new(labels),
                floats: Vec::new(),
                histograms: Vec::new(),
            });
            self.positions[id] = self.series.len();
            self.series.len() - 1
        });
        &mut self.series[position]
    }
}

impl OutputSink for Collected<'_> {
    fn begin(&mut self, header: OutputHeader) {
        self.header = Some(header);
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
                self.held
                    .add(points.iter().map(|point| weight(point.value)).sum());
                let account = self.account;
                let series = self.series(series_id, labels);
                for point in points {
                    let time_ms = point.time_ms;
                    match point.value {
                        SampleValueRef::Float(value) => {
                            push(&mut series.floats, Point { time_ms, value })?;
                        }
                        value => {
                            let value = Histogram::new(value, HistogramWork::new(account));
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
            self.series[target].labels = Labels::new(labels);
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
        if self.value_type() == ValueType::Matrix && !self.series.is_empty() {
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
        if self.value_type() == ValueType::Vector {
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
