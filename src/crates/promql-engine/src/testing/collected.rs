// SPDX-License-Identifier: GPL-3.0-or-later
//! The answer of a query as the tests and the helper programs read it: the points of a series in one list, and the
//! annotations with all their parts. It comes from the answer that the product gives.
use crate::{
    AnswerSeries, Value,
    api::Collected,
    base::accounting::QueryAccounting,
    eval::execution::{CompiledQuery, ExecutionReport, QueryRequest},
    histogram::work::HistogramWork,
    model::{
        annotations::{Annotations, Severity},
        result::{OutputHeader, OwnedLabel, OwnedLabels, OwnedValue},
        value::SampleValueRef,
    },
    plan::time::{QueryTime, Request},
    storage::{Control, Provider},
};
#[cfg(test)]
use crate::{base::accounting::QueryObservations, eval::execution::ExecutionError};

#[derive(Debug)]
pub struct OutputPoint {
    pub time_ms: i64,
    pub value: OwnedValue,
}

#[derive(Debug)]
pub struct ResultSeries {
    pub labels: OwnedLabels,
    pub points: Vec<OutputPoint>,
}

#[derive(Debug)]
pub struct CollectedResult {
    pub header: OutputHeader,
    pub scalar: Option<(i64, f64)>,
    pub string: Option<(i64, Vec<u8>)>,
    pub series: Vec<ResultSeries>,
    pub annotations: Annotations,
}

impl CollectedResult {
    fn new(collected: Collected<'_>, annotations: &Annotations) -> Self {
        let header = collected.header();
        let answer = collected.answer();
        let messages = |severity| {
            let notes = annotations.iter().filter(|note| note.severity == severity);
            notes.map(|note| note.message.to_vec()).collect::<Vec<_>>()
        };
        assert_eq!(answer.warnings, messages(Severity::Warning));
        assert_eq!(answer.infos, messages(Severity::Info));
        let mut result = Self {
            header,
            scalar: None,
            string: None,
            series: Vec::new(),
            annotations: annotations.clone(),
        };
        match answer.value {
            Value::Scalar(point) => result.scalar = Some((point.time_ms, point.value)),
            Value::String(point) => result.string = Some((point.time_ms, point.value)),
            Value::Vector(series) | Value::Matrix(series) => {
                result.series = series.into_iter().map(ResultSeries::new).collect();
            }
        }
        result
    }
}

impl ResultSeries {
    fn new(series: AnswerSeries) -> Self {
        let labels = series.labels.iter().map(|(name, value)| OwnedLabel {
            name: name.to_vec(),
            value: value.to_vec(),
        });
        let floats = series.floats.into_iter().map(|point| OutputPoint {
            time_ms: point.time_ms,
            value: OwnedValue::Float(point.value),
        });
        let account = QueryAccounting::default();
        let histograms = series.histograms.iter().map(|point| OutputPoint {
            time_ms: point.time_ms,
            value: OwnedValue::from_sample_with(
                SampleValueRef::FloatHistogram(point.value.inner().as_ref()),
                HistogramWork::new(&account),
            ),
        });
        let mut points: Vec<_> = floats.chain(histograms).collect();
        points.sort_by_key(|point| point.time_ms);
        Self {
            labels: OwnedLabels(labels.collect()),
            points,
        }
    }
}

impl CompiledQuery {
    pub fn collect_reported<P: Provider>(
        &self,
        provider: &P,
        request: QueryRequest,
        control: &Control,
    ) -> ExecutionReport<CollectedResult> {
        self.collect_in(provider, request, control, &QueryAccounting::default())
    }

    pub fn collect_precise_reported<P: Provider>(
        &self,
        provider: &P,
        time: QueryTime,
        control: &Control,
    ) -> ExecutionReport<CollectedResult> {
        self.collect_in(provider, time, control, &QueryAccounting::default())
    }

    #[cfg(test)]
    pub fn collect<P: Provider>(
        &self,
        provider: &P,
        request: QueryRequest,
        control: &Control,
    ) -> Result<(CollectedResult, QueryObservations), ExecutionError> {
        let report = self.collect_reported(provider, request, control);
        report.result.map(|result| (result, report.observations))
    }

    pub(crate) fn collect_in<P: Provider>(
        &self,
        provider: &P,
        request: impl Into<Request>,
        control: &Control,
        account: &QueryAccounting,
    ) -> ExecutionReport<CollectedResult> {
        let report = self.collect_answer(provider, request.into(), control, account);
        let result = report.result;
        ExecutionReport {
            result: result.map(|collected| CollectedResult::new(collected, &report.annotations)),
            observations: report.observations,
            annotations: report.annotations,
        }
    }
}
