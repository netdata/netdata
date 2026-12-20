// SPDX-License-Identifier: GPL-3.0-or-later
//! Synchronous query ownership, incremental output and ordinary-panic containment.
#[cfg(test)]
use crate::plan::evaluator::metadata;
pub use crate::plan::query_time::{PreciseQueryRequest, Timestamp};
use crate::{
    base::accounting::{
        AccountedBox, AccountedVec, AllocationContext, EngineAccounting, MemoryKind,
        QueryAccounting, QueryObservations,
    },
    frontend::{
        ast::{Expr, NodeId, ParseError, ParsedExpression, ParserOptions, ValueType},
        parser,
        selector::Selector,
        token as tokens,
    },
    functions::label_functions::{self, LabelOperation},
    functions::range::reduce::RangeFunction,
    model::annotations::{AnnotationBuilder, Annotations},
    model::result::{
        CollectedResult, Collector, OutputChunk, OutputError, OutputHeader, OutputSink,
    },
    model::value::SampleRef,
    plan::evaluator::{EvaluationError, EvaluationOptions},
    plan::evaluator_roster::MergeGuard,
    plan::query_catalog::Catalog,
    plan::query_preparation::Prepared,
    plan::query_time::{Request as TimedRequest, Timing},
    storage::observed::ObservedQuery,
    storage::{Control, Interrupted, Provider, QueryProvider, Series, StorageError, TimeBounds},
};
use std::panic::{AssertUnwindSafe, catch_unwind};
use tokens::TokenKind;

fn emit_series_point<S: OutputSink>(
    sink: &mut S,
    series_id: usize,
    labels: &[crate::storage::LabelRef<'_>],
    point: SampleRef<'_>,
    control: &Control,
    account: &QueryAccounting,
) -> Result<(), ExecutionError> {
    sink.chunk_checked(
        OutputChunk::Series {
            series_id,
            labels,
            points: &[point],
        },
        control,
        account,
    )
    .map_err(|error| ExecutionError::output(error, account))
}

mod query;

mod scalar;

#[cfg(test)]
mod lookup_tests;

#[cfg(test)]
mod computed_group_tests;

#[derive(Clone, Copy, Debug)]
pub struct EngineOptions {
    pub parser: ParserOptions,
    pub lookback_ms: i64,
    /// Default step for a subquery without an explicit resolution, in positive milliseconds.
    pub no_step_subquery_interval_ms: i64,
    pub start_timestamps: bool,
    pub delayed_name_removal: bool,
}
impl EngineOptions {
    pub(crate) fn validate(&self) -> Result<(), &'static str> {
        if self.no_step_subquery_interval_ms < 1 {
            return Err("default subquery interval must be at least 1 ms");
        }
        Ok(())
    }
}
impl Default for EngineOptions {
    fn default() -> Self {
        Self {
            parser: ParserOptions::default(),
            lookback_ms: 300_000,
            no_step_subquery_interval_ms: 60_000,
            start_timestamps: false,
            delayed_name_removal: false,
        }
    }
}

#[derive(Clone, Debug, Default)]
pub struct Engine {
    pub accounting: EngineAccounting,
}

#[derive(Debug)]
pub enum CompileError {
    InvalidOption(&'static str),
    Interrupted(crate::storage::Interrupted),
    Parse(AccountedVec<ParseError>),
    Internal,
}

#[derive(Debug)]
pub enum ExecutionError {
    Evaluation(EvaluationError),
    Sink(AccountedVec<u8>),
    Internal,
}
impl ExecutionError {
    pub(crate) fn output(error: OutputError, account: &QueryAccounting) -> Self {
        match error {
            OutputError::Failure(bytes) => Self::sink(bytes, account),
            OutputError::DuplicateSeries => {
                EvaluationError::Invalid(crate::histogram::call::DUPLICATE_LABELSET).into()
            }
            OutputError::FinalIdentityUnavailable => {
                EvaluationError::Unsupported("output sink lacks final series identity support")
                    .into()
            }
            OutputError::Interrupted(error) => error.into(),
        }
    }
    fn sink(mut bytes: AccountedVec<u8>, account: &QueryAccounting) -> Self {
        bytes.account_if_unobserved(&AllocationContext::new(account, MemoryKind::Workspace));
        Self::Sink(bytes)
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
    pub annotations: Annotations,
}
#[cfg(test)]
impl<T> ExecutionReport<T> {
    pub(crate) fn assert_retained_callback_error_memory(&self) {
        let bytes = match &self.result {
            Err(ExecutionError::Sink(bytes))
            | Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(
                bytes,
            )))) => {
                assert!(bytes.context().is_some());
                bytes.capacity() as u64
            }
            _ => 0,
        };
        self.observations.assert_retained_error_memory(bytes);
    }
}

#[derive(Clone, Copy, Debug)]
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

pub struct CompiledQuery {
    expression: ParsedExpression,
    preprocessing: crate::plan::evaluator_order::Preprocessing,
    timestamp_selectors: AccountedVec<bool>,
    options: EngineOptions,
    engine: EngineAccounting,
    accounting: QueryAccounting,
}

#[derive(Clone, Copy)]
struct EvaluationScope<'a> {
    prepared: &'a Prepared<'a>,
    data_bounds: TimeBounds,
}

impl Engine {
    /// The token retains this engine's physical accounting ownership across all aliases.
    pub fn cancellation(&self) -> crate::storage::Cancellation {
        crate::storage::Cancellation::new_for_engine(&self.accounting)
    }
    pub fn compile(
        &self,
        source: &[u8],
        options: EngineOptions,
        control: &Control,
    ) -> Result<CompiledQuery, CompileError> {
        catch_unwind(AssertUnwindSafe(|| {
            let account = self.accounting.query();
            self.compile_accounted(source, options, control, &account)
        }))
        .unwrap_or(Err(CompileError::Internal))
    }
    pub(crate) fn compile_accounted(
        &self,
        source: &[u8],
        mut options: EngineOptions,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<CompiledQuery, CompileError> {
        let _compilation = account.compilation();
        catch_unwind(AssertUnwindSafe(|| {
            let _control_observation = control.observe(account);
            control.check().map_err(CompileError::Interrupted)?;
            if options.lookback_ms == 0 {
                options.lookback_ms = EngineOptions::default().lookback_ms;
            }
            options.validate().map_err(CompileError::InvalidOption)?;
            let context = AllocationContext::new(account, MemoryKind::Compiled);
            let output = parser::parse_in(
                source,
                options.parser,
                |pattern| Selector::compile_checked(pattern, Some(&context), Some(control)),
                Some(account),
                Some(control),
            )
            .map_err(CompileError::Interrupted)?;
            control.check().map_err(CompileError::Interrupted)?;
            if !output.errors.is_empty() {
                return Err(CompileError::Parse(output.errors));
            }
            let mut owned_source = AccountedVec::with_capacity_in(source.len(), Some(&context));
            crate::model::result::append_bytes_checked(&mut owned_source, source, account, control)
                .map_err(CompileError::Interrupted)?;
            let mut expression = ParsedExpression {
                source: owned_source,
                arena: output.arena,
                root: output.root.expect("valid expression has a root"),
            };
            crate::histogram::stats::configure(&mut expression, control, account)
                .map_err(CompileError::Interrupted)?;
            let preprocessing = crate::plan::evaluator_order::preprocess(
                &expression,
                MemoryKind::Compiled,
                control,
                account,
            )
            .map_err(CompileError::Interrupted)?;
            let timestamp_selectors = crate::histogram::stats::timestamp_selectors(
                &expression,
                &preprocessing,
                control,
                account,
            )
            .map_err(CompileError::Interrupted)?;
            Ok(CompiledQuery {
                expression,
                preprocessing,
                timestamp_selectors,
                options,
                engine: self.accounting.clone(),
                accounting: account.clone(),
            })
        }))
        .unwrap_or(Err(CompileError::Internal))
    }
}

impl CompiledQuery {
    pub(crate) fn compilation_accounting(&self) -> &QueryAccounting {
        &self.accounting
    }
    pub(crate) fn engine_accounting(&self) -> &EngineAccounting {
        &self.engine
    }
    pub(crate) fn execution_accounting(&self) -> QueryAccounting {
        self.engine.query()
    }
    pub fn source(&self) -> &[u8] {
        &self.expression.source
    }
    pub fn value_type(&self) -> ValueType {
        self.expression.arena[self.expression.root].value_type
    }
    pub fn compiled_buffer_bytes(&self) -> u64 {
        self.accounting.snapshot().memory[MemoryKind::Compiled as usize].current
    }
    /// Test-only projection of preprocessing, including matrix roots in range contexts.
    #[cfg(feature = "fixtures")]
    pub fn preparation_fixture(
        &self,
        request: QueryRequest,
        control: &Control,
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
        let account = self.engine.query();
        let _control_observation = control.observe(&account);
        let prepared = Prepared::new(
            &self.expression,
            &self.preprocessing,
            header,
            self.options.no_step_subquery_interval_ms,
            control,
            &account,
        )?;
        let bounds = crate::plan::query_bounds::find(
            &self.expression,
            self.evaluation_options(header, header.start_ms, &prepared),
            &prepared,
            control,
            &account,
        )?;
        let mut snapshot = prepared.snapshot(&self.expression);
        snapshot["bounds"] = serde_json::json!([bounds.start_ms, bounds.end_ms]);
        Ok(snapshot)
    }
    /// Test-only transport projection before metadata expansion or evaluation.
    #[cfg(feature = "fixtures")]
    pub fn selection_fixture(
        &self,
        request: QueryRequest,
        control: &Control,
    ) -> Result<serde_json::Value, EvaluationError> {
        use serde_json::json;
        let account = self.engine.query();
        let _control_observation = control.observe(&account);
        let header = self.header(request)?;
        let prepared = Prepared::new(
            &self.expression,
            &self.preprocessing,
            header,
            self.options.no_step_subquery_interval_ms,
            control,
            &account,
        )?;
        let options = self.evaluation_options(header, header.start_ms, &prepared);
        let bounds = crate::plan::query_bounds::find(
            &self.expression,
            options,
            &prepared,
            control,
            &account,
        )?;
        let sites = crate::plan::query_bounds::selection_sites(
            &self.expression,
            options,
            &prepared,
            self.options.no_step_subquery_interval_ms,
            control,
            &account,
        )?;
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
    pub fn execute_reported<P: Provider, S: OutputSink>(
        &self,
        provider: &P,
        request: QueryRequest,
        control: &Control,
        sink: &mut S,
    ) -> ExecutionReport<()> {
        let account = self.execution_accounting();
        self.execute_reported_in(provider, request, control, sink, &account)
    }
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
    pub fn execute_precise<P: Provider, S: OutputSink>(
        &self,
        provider: &P,
        request: PreciseQueryRequest,
        control: &Control,
        sink: &mut S,
    ) -> Result<QueryObservations, ExecutionError> {
        let report = self.execute_precise_reported(provider, request, control, sink);
        report.result.map(|()| report.observations)
    }
    pub fn execute_precise_reported<P: Provider, S: OutputSink>(
        &self,
        provider: &P,
        request: PreciseQueryRequest,
        control: &Control,
        sink: &mut S,
    ) -> ExecutionReport<()> {
        let account = self.execution_accounting();
        self.execute_precise_reported_in(provider, request, control, sink, &account)
    }
    pub(crate) fn execute_precise_reported_in<P: Provider, S: OutputSink>(
        &self,
        provider: &P,
        request: PreciseQueryRequest,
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
    pub fn collect<P: Provider>(
        &self,
        provider: &P,
        request: QueryRequest,
        control: &Control,
    ) -> Result<(CollectedResult, QueryObservations), ExecutionError> {
        let report = self.collect_reported(provider, request, control);
        report.result.map(|result| (result, report.observations))
    }
    pub fn collect_reported<P: Provider>(
        &self,
        provider: &P,
        request: QueryRequest,
        control: &Control,
    ) -> ExecutionReport<CollectedResult> {
        let account = self.execution_accounting();
        self.collect_reported_in(provider, request, control, &account)
    }
    pub(crate) fn collect_reported_in<P: Provider>(
        &self,
        provider: &P,
        request: QueryRequest,
        control: &Control,
        account: &QueryAccounting,
    ) -> ExecutionReport<CollectedResult> {
        self.collect_request_reported_in(provider, request.into(), control, account)
    }
    pub fn collect_precise<P: Provider>(
        &self,
        provider: &P,
        request: PreciseQueryRequest,
        control: &Control,
    ) -> Result<(CollectedResult, QueryObservations), ExecutionError> {
        let report = self.collect_precise_reported(provider, request, control);
        report.result.map(|result| (result, report.observations))
    }
    pub fn collect_precise_reported<P: Provider>(
        &self,
        provider: &P,
        request: PreciseQueryRequest,
        control: &Control,
    ) -> ExecutionReport<CollectedResult> {
        let account = self.execution_accounting();
        self.collect_precise_reported_in(provider, request, control, &account)
    }
    pub(crate) fn collect_precise_reported_in<P: Provider>(
        &self,
        provider: &P,
        request: PreciseQueryRequest,
        control: &Control,
        account: &QueryAccounting,
    ) -> ExecutionReport<CollectedResult> {
        self.collect_request_reported_in(provider, request.into(), control, account)
    }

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
        let control_observation = control.observe(account);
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
                self.options.no_step_subquery_interval_ms,
                control,
                account,
            )?;
            let data_bounds = crate::plan::query_bounds::find(
                &self.expression,
                self.evaluation_options(prepared.header, prepared.header.start_ms, &prepared),
                &prepared,
                control,
                account,
            )?;
            let plan = query::PreparedQuery::prepare(self, &prepared, control, account)?;
            sink.begin_checked(prepared.header, control, account)
                .map_err(|error| ExecutionError::output(error, account))?;
            {
                account.provider_call();
                let query = provider
                    .open(data_bounds, control)
                    .map_err(|error| error.accounted(account))
                    .map_err(EvaluationError::from)?;
                let query = ObservedQuery::new(query, account);
                let catalog = Catalog::new(
                    &query,
                    &self.expression,
                    &prepared,
                    self.evaluation_options(prepared.header, prepared.header.start_ms, &prepared),
                    self.options.no_step_subquery_interval_ms,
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
            control.check().map_err(EvaluationError::from)?;
            if !annotations.is_empty() {
                sink.chunk_checked(OutputChunk::Annotations(annotations), control, account)
                    .map_err(|error| ExecutionError::output(error, account))?;
            }
            drop(execution_phase);
            let mut observations = account.snapshot();
            observations.elapsed = observations.elapsed.saturating_add(observation.elapsed());
            sink.commit_checked(&observations, control, account)
                .map_err(|error| ExecutionError::output(error, account))?;
            Ok(())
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
        if outcome.is_err() && catch_unwind(AssertUnwindSafe(|| sink.abort())).is_err() {
            return Err(ExecutionError::Internal);
        }
        drop(observation);
        drop(control_observation);
        outcome.map(|()| account.snapshot())
    }
    fn request_timing(
        &self,
        request: TimedRequest,
    ) -> Result<(OutputHeader, Timing), EvaluationError> {
        match request {
            TimedRequest::Milliseconds(request) => {
                let header = self.header(request)?;
                Ok((header, Timing::milliseconds(header)))
            }
            TimedRequest::Precise(request) => {
                let timing = Timing::precise(request)?;
                let value_type = self.value_type();
                let range = matches!(request, PreciseQueryRequest::Range { .. });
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
        grouping: Option<&[AccountedVec<u8>]>,
        without: bool,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<bool, Interrupted> {
        for name in [b"__name__".as_slice(), b"__type__", b"__unit__"] {
            if crate::functions::binary::labels::keep_name(
                name, grouping, without, control, account,
            )? {
                return Ok(false);
            }
        }
        Ok(true)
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
            lookback_ms: prepared.lookback_ms(self.options.lookback_ms),
            start_timestamps: self.options.start_timestamps,
            delayed_name_removal: self.options.delayed_name_removal,
        }
    }
}

#[cfg(test)]
mod tests;
