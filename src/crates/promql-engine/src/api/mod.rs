// SPDX-License-Identifier: GPL-3.0-or-later
//! What the users of the crate call. The rest of the crate does not know this module.
mod answer;
#[cfg(test)]
mod collected_tests;
mod error;
#[cfg(test)]
mod tests;

pub use crate::{
    base::{
        accounting::QueryObservations,
        statistics::{Samples, Statistics, Timings},
    },
    eval::execution::{CompiledQuery, EngineOptions},
    frontend::ast::{ParserOptions, ValueType},
    histogram::iterator::Bucket,
    plan::time::{QueryTime, Timestamp},
};
pub(crate) use answer::Collected;
pub use answer::{Answer, AnswerSeries, Histogram, Labels, Point, Value};
pub use error::{Error, ErrorKind, Position};

use crate::{
    base::accounting::QueryAccounting,
    eval::execution::{ExecutionError, ExecutionReport},
    frontend::{
        ast::{Expr, Matcher},
        number,
        parser::parse_metric_selector_in,
        work::Work,
    },
    model::point::Row,
    plan::time::Request,
    storage::{
        Control, CursorNext, LabelsRef, Provider, SampleRef, SelectionRequest, Series,
        SeriesSelection, StorageError, TimeBounds, VectorCursor, bounded, matches_checked,
    },
};
use std::{ops::ControlFlow, time::Duration};

/// The answer of a query, and what the query used, also when it failed.
#[derive(Debug)]
pub struct Report {
    pub result: Result<Answer, Error>,
    pub observations: QueryObservations,
}

impl CompiledQuery {
    /// Checks an expression and prepares it. The result can be evaluated any number of times.
    pub fn new(source: impl AsRef<[u8]>, options: EngineOptions) -> Result<Self, Error> {
        let source = source.as_ref();
        Self::compile_in(source, options, &QueryAccounting::default())
            .map_err(|error| Error::compile(error, source))
    }

    /// The value of the expression on the data of `provider`.
    pub fn evaluate(
        &self,
        provider: &impl Provider,
        time: QueryTime,
        control: &Control,
    ) -> Result<Answer, Error> {
        self.evaluate_reported(provider, time, control).result
    }

    /// Like [`evaluate`](Self::evaluate), with what the query used, also when it failed.
    pub fn evaluate_reported(
        &self,
        provider: &impl Provider,
        time: QueryTime,
        control: &Control,
    ) -> Report {
        let account = QueryAccounting::default();
        if let Err(error) = self.request_timing(time.into()) {
            let error = Error::from(ExecutionError::from(error));
            return Report {
                result: Err(Error::new(ErrorKind::Request, error.message())),
                observations: account.snapshot(),
            };
        }
        let report = self.collect_answer(provider, time.into(), control, &account);
        Report {
            result: report.result.map(Collected::answer).map_err(Error::from),
            observations: report.observations,
        }
    }

    /// With the errors and annotations as the engine has them, which tests compare with those of Prometheus.
    pub(crate) fn collect_answer<'a>(
        &self,
        provider: &impl Provider,
        request: Request,
        control: &'a Control,
        account: &'a QueryAccounting,
    ) -> ExecutionReport<Collected<'a>> {
        let mut collected = Collected::new(control, account);
        let report =
            self.execute_request_reported_in(provider, request, control, &mut collected, account);
        let mut observations = report.observations;
        let timings = &mut observations.statistics.timings;
        timings.result_sort_time = collected.sorting;
        timings.eval_total_time += collected.sorting;
        timings.exec_total_time += collected.sorting;
        ExecutionReport {
            result: report.result.map(|()| collected),
            observations,
            annotations: report.annotations,
        }
    }
}

/// A selector alone, without an expression around it, for a search of series.
#[derive(Clone, Debug)]
pub struct Selector {
    matchers: Vec<Option<Matcher>>,
}

impl Selector {
    /// Checks a text such as `up{job="a"}`.
    pub fn new(source: impl AsRef<[u8]>, options: ParserOptions) -> Result<Self, Error> {
        let source = source.as_ref();
        let mut parsed = parse_metric_selector_in(source, options, None);
        if !parsed.errors.is_empty() {
            return Err(Error::parse(&parsed.errors, source));
        }
        let root = parsed.root.expect("a selector without errors has a root");
        let Expr::Selector(selector) = &mut parsed.arena[root].expression else {
            unreachable!("the grammar of a metric selector");
        };
        Ok(Self {
            matchers: std::mem::take(&mut selector.matchers),
        })
    }

    /// Whether a series with these labels belongs to the selector. A selector that matches no labels at all matches too
    /// much for most uses, and Prometheus refuses it.
    pub fn matches(&self, labels: LabelsRef<'_>) -> bool {
        matches_checked(labels, &self.matchers, None)
    }

    /// What a data source gets for the selector.
    pub fn request(&self, bounds: TimeBounds) -> SelectionRequest<'_> {
        SelectionRequest {
            matchers: &self.matchers,
            bounds,
        }
    }
}

/// Visits the labels of the series that any of the selectors matches, or of all series when there is no selector. A series
/// that several selectors match comes several times. No samples are read.
pub fn visit_series(
    provider: &impl Provider,
    selectors: &[Selector],
    bounds: TimeBounds,
    control: &Control,
    mut visit: impl FnMut(LabelsRef<'_>) -> ControlFlow<()>,
) -> Result<(), Error> {
    let account = QueryAccounting::default();
    let query = provider.open(bounds, control)?;
    let all = [Selector {
        matchers: Vec::new(),
    }];
    let selectors = if selectors.is_empty() {
        &all
    } else {
        selectors
    };
    for selector in selectors {
        let mut selection = bounded::select(&query, selector.request(bounds), control)?;
        while let Some(series) = selection.next(control)? {
            let labels = series.accept_labels(&account)?;
            if selector.matches(&labels) && visit(&labels).is_break() {
                return Ok(());
            }
        }
    }
    Ok(())
}

/// Visits the samples of one series that a data source opened, as a query reads them.
pub fn visit_samples(
    series: &impl Series,
    bounds: TimeBounds,
    control: &Control,
    mut visit: impl FnMut(SampleRef<'_>),
) -> Result<(), StorageError> {
    let account = QueryAccounting::default();
    let mut row = Row::new(control, &account);
    let mut cursor = series.vector_cursor(bounds, control)?;
    while let CursorNext::Point(sample) = cursor.next(bounds.end_ms, &mut row)? {
        visit(sample);
    }
    Ok(())
}

/// A duration as PromQL writes it, such as `1h30m`. None when the text is not one or when it is too long for the engine.
pub fn parse_duration(text: &[u8]) -> Option<Duration> {
    let nanoseconds = number::duration_in(text, Work::default()).ok()?;
    u64::try_from(nanoseconds).ok().map(Duration::from_nanos)
}
