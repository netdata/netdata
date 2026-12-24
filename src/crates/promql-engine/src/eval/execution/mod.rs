// SPDX-License-Identifier: GPL-3.0-or-later
//! Synchronous query ownership, incremental output and ordinary-panic containment.
#[cfg(any(test, feature = "fixtures"))]
use crate::model::result::{CollectedResult, Collector};
#[cfg(test)]
use crate::plan::rules::metadata;
use crate::{
    base::accounting::{QueryAccounting, QueryObservations},
    frontend::{
        ast::{Expr, NodeId, ParseError, ParsedExpression, ParserOptions, ValueType},
        parser, token as tokens,
    },
    functions::label_functions::{self, LabelOperation},
    functions::range::reduce::RangeFunction,
    model::annotations::{AnnotationBuilder, Annotations},
    model::result::{OutputChunk, OutputHeader, OutputSink},
    model::value::SampleRef,
    plan::catalog::Catalog,
    plan::descriptors::MergeGuard,
    plan::preparation::Prepared,
    plan::rules::{EvaluationError, EvaluationOptions},
    plan::time::{QueryTime, Request as TimedRequest, Timing},
    storage::{Control, Interrupted, Provider, QueryProvider, Series, StorageError, TimeBounds},
};
use std::{
    panic::{AssertUnwindSafe, catch_unwind},
    time::Duration,
};
use tokens::TokenKind;

fn emit_series_point<S: OutputSink>(
    sink: &mut S,
    series_id: usize,
    labels: &[crate::storage::LabelRef<'_>],
    point: SampleRef<'_>,
    control: &Control,
) -> Result<(), ExecutionError> {
    control.check()?;
    sink.chunk(OutputChunk::Series {
        series_id,
        labels,
        points: &[point],
    })
}

mod operators;

mod scalar;

#[cfg(test)]
mod lookup_tests;
#[cfg(test)]
mod profile_tests;
#[cfg(test)]
mod selector_range_tests;
#[cfg(test)]
mod step_tests;

#[cfg(test)]
mod computed_group_tests;

/// How to compile and evaluate an expression. The default is that of Prometheus.
#[derive(Clone, Copy, Debug)]
pub struct EngineOptions {
    pub parser: ParserOptions,
    /// How long a sample stays the current value of its series. Not 0. The engine counts whole milliseconds, so with less
    /// than one nothing is found.
    pub lookback: Duration,
    /// The step of a subquery that gives none, such as `x[1h:]`. At least a millisecond.
    pub no_step_subquery_interval: Duration,
    /// Use the time at which a counter started, from the data source.
    pub start_timestamps: bool,
    /// Remove metric names at the end of the query, not in each function and operator.
    pub delayed_name_removal: bool,
}

/// The engine calculates in `i64`.
fn whole(units: u128) -> i64 {
    i64::try_from(units).unwrap_or(i64::MAX)
}

impl EngineOptions {
    pub(crate) fn validate(&self) -> Result<(), &'static str> {
        if self.lookback.is_zero() {
            return Err("lookback must not be 0");
        }
        if self.no_step_subquery_interval_ms() < 1 {
            return Err("default subquery interval must be at least 1 ms");
        }
        Ok(())
    }

    pub(crate) fn lookback_ns(&self) -> i64 {
        whole(self.lookback.as_nanos())
    }

    pub(crate) fn lookback_ms(&self) -> i64 {
        whole(self.lookback.as_millis())
    }

    pub(crate) fn no_step_subquery_interval_ms(&self) -> i64 {
        whole(self.no_step_subquery_interval.as_millis())
    }
}

impl Default for EngineOptions {
    fn default() -> Self {
        Self {
            parser: ParserOptions::default(),
            lookback: Duration::from_secs(300),
            no_step_subquery_interval: Duration::from_secs(60),
            start_timestamps: false,
            delayed_name_removal: false,
        }
    }
}

#[derive(Debug)]
pub enum CompileError {
    InvalidOption(&'static str),
    #[cfg(any(test, feature = "fixtures"))]
    Interrupted(crate::storage::Interrupted),
    Parse(Vec<ParseError>),
    Internal,
}

#[derive(Debug)]
pub enum ExecutionError {
    Evaluation(EvaluationError),
    Sink(Vec<u8>),
    Internal,
}

impl ExecutionError {
    /// Whether the query was cancelled or passed its deadline.
    pub(crate) fn is_interruption(&self) -> bool {
        matches!(
            self,
            Self::Evaluation(
                EvaluationError::Interrupted(_)
                    | EvaluationError::Storage(StorageError::Interrupted(_))
            )
        )
    }
}

impl From<EvaluationError> for ExecutionError {
    fn from(value: EvaluationError) -> Self {
        Self::Evaluation(value)
    }
}

impl From<StorageError> for ExecutionError {
    fn from(value: StorageError) -> Self {
        EvaluationError::from(value).into()
    }
}

impl From<Interrupted> for ExecutionError {
    fn from(value: Interrupted) -> Self {
        EvaluationError::from(value).into()
    }
}

#[derive(Debug)]
pub struct ExecutionReport<T> {
    pub result: Result<T, ExecutionError>,
    pub observations: QueryObservations,
    #[cfg_attr(
        not(any(test, feature = "fixtures")),
        expect(
            dead_code,
            reason = "read by tests and helpers; the sink gets the annotations of a result"
        )
    )]
    pub annotations: Annotations,
}

#[derive(Clone, Copy, Debug)]
#[cfg(any(test, feature = "fixtures"))]
pub enum QueryRequest {
    Instant {
        time_ms: i64,
    },
    Range {
        start_ms: i64,
        end_ms: i64,
        step_ms: i64,
    },
}

/// An expression that is ready for evaluation. Several threads can evaluate it at a time.
pub struct CompiledQuery {
    expression: ParsedExpression,
    preprocessing: crate::plan::preprocess::Preprocessing,
    timestamp_selectors: Vec<bool>,
    options: EngineOptions,
}

#[derive(Clone, Copy)]
struct EvaluationScope<'a> {
    prepared: &'a Prepared<'a>,
    data_bounds: TimeBounds,
}

impl CompiledQuery {
    pub(crate) fn compile_in(
        source: &[u8],
        options: EngineOptions,
        account: &QueryAccounting,
    ) -> Result<CompiledQuery, CompileError> {
        let _compilation = account.compilation();
        catch_unwind(AssertUnwindSafe(|| {
            options.validate().map_err(CompileError::InvalidOption)?;
            let output = parser::parse_in(source, options.parser, Some(account));
            if !output.errors.is_empty() {
                return Err(CompileError::Parse(output.errors));
            }
            let mut owned_source = Vec::with_capacity(source.len());
            crate::model::result::append_bytes_checked(&mut owned_source, source, account);
            let mut expression = ParsedExpression {
                source: owned_source,
                arena: output.arena,
                root: output.root.expect("valid expression has a root"),
            };
            crate::histogram::stats::configure(&mut expression, account);
            let preprocessing = crate::plan::preprocess::preprocess(&expression, account);
            let timestamp_selectors =
                crate::histogram::stats::timestamp_selectors(&expression, &preprocessing, account);
            Ok(CompiledQuery {
                expression,
                preprocessing,
                timestamp_selectors,
                options,
            })
        }))
        .unwrap_or(Err(CompileError::Internal))
    }

    #[cfg(any(test, feature = "fixtures"))]
    pub fn source(&self) -> &[u8] {
        &self.expression.source
    }

    /// What an evaluation at one time gives. Over a range, a scalar or a vector becomes a matrix, and the others are errors.
    pub fn value_type(&self) -> ValueType {
        self.expression.arena[self.expression.root].value_type
    }

    /// Test-only projection of preprocessing, including matrix roots in range contexts.
    #[cfg(feature = "fixtures")]
    pub fn preparation_fixture(
        &self,
        request: QueryRequest,
    ) -> Result<serde_json::Value, EvaluationError> {
        let header = match request {
            QueryRequest::Instant { time_ms } => OutputHeader {
                value_type: self.value_type(),
                start_ms: time_ms,
                end_ms: time_ms,
                step_ms: 0,
            },
            QueryRequest::Range {
                start_ms,
                end_ms,
                step_ms,
            } => OutputHeader {
                value_type: ValueType::Matrix,
                start_ms,
                end_ms,
                step_ms,
            },
        };
        let account = QueryAccounting::default();
        let prepared = Prepared::new(
            &self.expression,
            &self.preprocessing,
            header,
            self.options.no_step_subquery_interval_ms(),
            &account,
        )?;
        let bounds = crate::plan::bounds::find(
            &self.expression,
            self.evaluation_options(header, header.start_ms, &prepared),
            &prepared,
            &account,
        );
        let mut snapshot = prepared.snapshot(&self.expression);
        snapshot["bounds"] = serde_json::json!([bounds.start_ms, bounds.end_ms]);
        Ok(snapshot)
    }

    /// Test-only transport projection before metadata expansion or evaluation.
    #[cfg(feature = "fixtures")]
    pub fn selection_fixture(
        &self,
        request: QueryRequest,
    ) -> Result<serde_json::Value, EvaluationError> {
        use serde_json::json;
        let account = QueryAccounting::default();
        let header = self.header(request)?;
        let prepared = Prepared::new(
            &self.expression,
            &self.preprocessing,
            header,
            self.options.no_step_subquery_interval_ms(),
            &account,
        )?;
        let options = self.evaluation_options(header, header.start_ms, &prepared);
        let bounds = crate::plan::bounds::find(&self.expression, options, &prepared, &account);
        let sites = crate::plan::bounds::selection_sites(
            &self.expression,
            options,
            &prepared,
            self.options.no_step_subquery_interval_ms(),
            &account,
        );
        let bytes = |value: &[u8]| {
            value
                .iter()
                .map(|byte| format!("{byte:02x}"))
                .collect::<String>()
        };
        let selections: Vec<_> = sites.iter().map(|site| {
            let Expr::Selector(selector) = &self.expression.arena[site.node].expression else {
                unreachable!("selector site")
            };
            json!({
                "name": bytes(&selector.name),
                "start_ms": site.bounds.start_ms,
                "end_ms": site.bounds.end_ms,
                "step_ms": site.hints.step_ms,
                "range_ms": site.hints.range_ms,
                "function": site.hints.function,
                "by": site.hints.by,
                "grouping": site.hints.grouping.map(|group| group.iter().map(|label| bytes(label)).collect::<Vec<_>>()),
            })
        }).collect();
        Ok(json!({"bounds": [bounds.start_ms, bounds.end_ms], "selections": selections}))
    }

    #[cfg(test)]
    pub fn execute<P: Provider, S: OutputSink>(
        &self,
        provider: &P,
        request: QueryRequest,
        control: &Control,
        sink: &mut S,
    ) -> Result<QueryObservations, ExecutionError> {
        let report = self.execute_reported(provider, request, control, sink);
        report.result.map(|()| report.observations)
    }

    #[cfg(test)]
    pub fn execute_reported<P: Provider, S: OutputSink>(
        &self,
        provider: &P,
        request: QueryRequest,
        control: &Control,
        sink: &mut S,
    ) -> ExecutionReport<()> {
        let account = QueryAccounting::default();
        self.execute_reported_in(provider, request, control, sink, &account)
    }

    #[cfg(test)]
    pub(crate) fn execute_reported_in<P: Provider, S: OutputSink>(
        &self,
        provider: &P,
        request: QueryRequest,
        control: &Control,
        sink: &mut S,
        account: &QueryAccounting,
    ) -> ExecutionReport<()> {
        self.execute_request_reported_in(provider, request.into(), control, sink, account)
    }

    pub(crate) fn execute_request_reported_in<P: Provider, S: OutputSink>(
        &self,
        provider: &P,
        request: TimedRequest,
        control: &Control,
        sink: &mut S,
        account: &QueryAccounting,
    ) -> ExecutionReport<()> {
        let mut annotations = Annotations::default();
        let result = self
            .execute_accounted(provider, request, control, sink, account, &mut annotations)
            .map(|_| ());
        if matches!(&result, Err(ExecutionError::Internal)) {
            annotations = Annotations::default();
        }
        ExecutionReport {
            result,
            observations: account.snapshot(),
            annotations,
        }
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

    #[cfg(any(test, feature = "fixtures"))]
    pub(crate) fn collect_reported_in<P: Provider>(
        &self,
        provider: &P,
        request: QueryRequest,
        control: &Control,
        account: &QueryAccounting,
    ) -> ExecutionReport<CollectedResult> {
        self.collect_request_reported_in(provider, request.into(), control, account)
    }

    #[cfg(any(test, feature = "fixtures"))]
    pub(crate) fn collect_precise_reported_in<P: Provider>(
        &self,
        provider: &P,
        request: QueryTime,
        control: &Control,
        account: &QueryAccounting,
    ) -> ExecutionReport<CollectedResult> {
        self.collect_request_reported_in(provider, request.into(), control, account)
    }

    #[cfg(any(test, feature = "fixtures"))]
    fn collect_request_reported_in<P: Provider>(
        &self,
        provider: &P,
        request: TimedRequest,
        control: &Control,
        account: &QueryAccounting,
    ) -> ExecutionReport<CollectedResult> {
        let mut collector = Collector::new(account);
        let mut annotations = Annotations::default();
        let result = self
            .execute_accounted(
                provider,
                request,
                control,
                &mut collector,
                account,
                &mut annotations,
            )
            .map(|_| {
                collector
                    .take()
                    .expect("successful collector commits its result")
            });
        if matches!(&result, Err(ExecutionError::Internal)) {
            annotations = Annotations::default();
        }
        ExecutionReport {
            result,
            observations: account.snapshot(),
            annotations,
        }
    }

    #[allow(clippy::too_many_arguments)]
    fn execute_accounted<P: Provider, S: OutputSink>(
        &self,
        provider: &P,
        request: TimedRequest,
        control: &Control,
        sink: &mut S,
        account: &QueryAccounting,
        annotations: &mut Annotations,
    ) -> Result<QueryObservations, ExecutionError> {
        let observation = account.execution();
        let outcome = catch_unwind(AssertUnwindSafe(|| {
            let execution_phase = account.phase(crate::base::statistics::Phase::Execution);
            let evaluation_phase = account.phase(crate::base::statistics::Phase::Evaluation);
            let preparation_phase = account.phase(crate::base::statistics::Phase::Preparation);
            let (header, timing) = self.request_timing(request)?;
            control.check().map_err(EvaluationError::from)?;
            let prepared = Prepared::with_timing(
                &self.expression,
                &self.preprocessing,
                header,
                timing,
                self.options.no_step_subquery_interval_ms(),
                account,
            )?;
            let data_bounds = crate::plan::bounds::find(
                &self.expression,
                self.evaluation_options(prepared.header, prepared.header.start_ms, &prepared),
                &prepared,
                account,
            );
            let plan = operators::PreparedQuery::prepare(self, &prepared, account)?;
            sink.begin(prepared.header);
            {
                control.check().map_err(EvaluationError::from)?;
                account.provider_call();
                let query = provider
                    .open(data_bounds, control)
                    .map_err(EvaluationError::from)?;
                let catalog = Catalog::new(
                    &query,
                    &self.expression,
                    &prepared,
                    self.evaluation_options(prepared.header, prepared.header.start_ms, &prepared),
                    self.options.no_step_subquery_interval_ms(),
                    control,
                    account,
                )?;
                // Select may leave a deferred expansion error while cancelling the query.
                control.check().map_err(EvaluationError::from)?;
                drop(preparation_phase);
                let scope = EvaluationScope {
                    prepared: &prepared,
                    data_bounds,
                };
                plan.run(self, &catalog, scope, control, account, sink, annotations)?;
                drop(evaluation_phase);
            }
            if !annotations.is_empty() {
                control.check()?;
                sink.chunk(OutputChunk::Annotations(annotations))?;
            }
            drop(execution_phase);
            let mut observations = account.snapshot();
            observations.elapsed = observations.elapsed.saturating_add(observation.elapsed());
            control.check()?;
            sink.commit(&observations)
        }))
        .unwrap_or(Err(ExecutionError::Internal))
        .map_err(|error| match error {
            ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Runtime {
                wrapped,
                message,
            })) => {
                // Go's recovery discards the incomplete evaluator's annotation result.
                *annotations = Annotations::default();
                ExecutionError::Evaluation(if wrapped {
                    EvaluationError::WrappedRuntime(message)
                } else {
                    EvaluationError::Runtime(message)
                })
            }
            error => error,
        });
        drop(observation);
        outcome.map(|()| account.snapshot())
    }

    pub(crate) fn request_timing(
        &self,
        request: TimedRequest,
    ) -> Result<(OutputHeader, Timing), EvaluationError> {
        match request {
            #[cfg(any(test, feature = "fixtures"))]
            TimedRequest::Milliseconds(request) => {
                let header = self.header(request)?;
                Ok((header, Timing::milliseconds(header)))
            }
            TimedRequest::Precise(request) => {
                let timing = Timing::precise(request, self.options.lookback_ns())?;
                let value_type = self.value_type();
                let range = matches!(request, QueryTime::Range { .. });
                if range && !matches!(value_type, ValueType::Vector | ValueType::Scalar) {
                    return Err(EvaluationError::Invalid(
                        "range expression must be a scalar or instant vector",
                    ));
                }
                Ok((
                    OutputHeader {
                        value_type: if range { ValueType::Matrix } else { value_type },
                        start_ms: timing.start_ms,
                        end_ms: timing.end_ms,
                        step_ms: timing.interval_ns / 1_000_000,
                    },
                    timing,
                ))
            }
        }
    }

    #[cfg(any(test, feature = "fixtures"))]
    fn header(&self, request: QueryRequest) -> Result<OutputHeader, EvaluationError> {
        let value_type = self.expression.arena[self.expression.root].value_type;
        match request {
            QueryRequest::Instant { time_ms } => Ok(OutputHeader {
                value_type,
                start_ms: time_ms,
                end_ms: time_ms,
                step_ms: 0,
            }),
            QueryRequest::Range {
                start_ms,
                end_ms,
                step_ms,
            } => {
                if step_ms <= 0 || end_ms < start_ms {
                    return Err(EvaluationError::Invalid("invalid range query times"));
                }
                if !matches!(value_type, ValueType::Vector | ValueType::Scalar) {
                    return Err(EvaluationError::Invalid(
                        "range expression must be a scalar or instant vector",
                    ));
                }
                Ok(OutputHeader {
                    value_type: ValueType::Matrix,
                    start_ms,
                    end_ms,
                    step_ms,
                })
            }
        }
    }

    fn grouping_drops_metadata(
        grouping: Option<&[Vec<u8>]>,
        without: bool,
        account: &QueryAccounting,
    ) -> bool {
        for name in [b"__name__".as_slice(), b"__type__", b"__unit__"] {
            if crate::model::label_sets::keep_name(name, grouping, without, account) {
                return false;
            }
        }
        true
    }

    fn evaluation_options(
        &self,
        header: OutputHeader,
        time_ms: i64,
        prepared: &Prepared,
    ) -> EvaluationOptions {
        EvaluationOptions {
            time_ms,
            start_ms: header.start_ms,
            end_ms: header.end_ms,
            step_ms: header.step_ms,
            lookback_ms: prepared.lookback_ms(self.options.lookback_ms()),
            delayed_name_removal: self.options.delayed_name_removal,
        }
    }
}

#[cfg(test)]
mod tests;
