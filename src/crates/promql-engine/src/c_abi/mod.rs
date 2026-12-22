// SPDX-License-Identifier: GPL-3.0-or-later
//! Synchronous C embedding. See include/netdata-promql.h for pointer and paired-release contracts.
pub(crate) mod checked;
mod discovery;
#[cfg(any(test, feature = "fixtures"))]
pub use discovery::netdata_promql_discover;
mod getters;
mod histogram;
#[cfg(feature = "fixtures")]
pub use getters::{netdata_promql_report_error, netdata_promql_report_error_count};
#[cfg(feature = "fixtures")]
pub use histogram::netdata_promql_callback_histogram_buckets;
mod observations;
mod output;
mod protocol;
pub(crate) mod provider;
mod selection;
mod sort;
#[cfg(feature = "fixtures")]
pub use protocol::netdata_promql_api_float_text;
#[cfg(any(test, feature = "fixtures"))]
pub use protocol::{
    netdata_promql_api_parse_duration, netdata_promql_api_parse_limit,
    netdata_promql_api_parse_time, netdata_promql_api_rune_is_print,
    netdata_promql_api_scalar_float_text, netdata_promql_api_scalar_timestamp_text,
    netdata_promql_api_timestamp_text,
};
#[cfg(any(test, feature = "fixtures"))]
pub use selection::{
    netdata_promql_selector_compile, netdata_promql_selector_matcher,
    netdata_promql_selector_matcher_count, netdata_promql_selector_matches,
    netdata_promql_selector_nonempty, netdata_promql_selector_release,
};
#[cfg(feature = "fixtures")]
pub use sort::netdata_promql_callback_sort_indices;
#[cfg(test)]
mod tests;
pub mod types;

use crate::{
    base::accounting::{QueryAccounting, QueryObservations},
    eval::execution::{
        CompileError, CompiledQuery, Engine as CoreEngine, EngineOptions, ExecutionError,
        PreciseQueryRequest, QueryRequest, Timestamp,
    },
    frontend::ast::ParserOptions,
    model::annotations::Annotations,
    model::result::CollectedResult,
    plan::rules::EvaluationError,
    storage::{Control as CoreControl, Interrupted, StorageError},
};
use checked::Invalid;
use std::panic::{AssertUnwindSafe, catch_unwind};
use std::sync::Arc;

struct Engine {
    core: CoreEngine,
    options: EngineOptions,
}
enum Outcome {
    Compile(Result<(), CompileError>),
    Execute(Result<(), ExecutionError>),
    Protocol(Result<(), protocol::Error>),
}
struct Report {
    outcome: Outcome,
    observations: QueryObservations,
    annotations: Annotations,
}
impl Report {
    fn new(compile: bool) -> Arc<Self> {
        Arc::new(Self {
            outcome: if compile {
                Outcome::Compile(Ok(()))
            } else {
                Outcome::Execute(Ok(()))
            },
            observations: QueryObservations::default(),
            annotations: Annotations::default(),
        })
    }
}

fn contain(operation: impl FnOnce() -> Result<u32, Invalid>) -> u32 {
    match catch_unwind(AssertUnwindSafe(operation)) {
        Ok(Ok(status)) => status,
        Ok(Err(_)) => types::INVALID_ARGUMENT,
        Err(mut payload) => {
            // Payload destruction may panic; clean each replacement outside active unwinding.
            loop {
                match catch_unwind(AssertUnwindSafe(|| drop(payload))) {
                    Ok(()) => break,
                    Err(next) => payload = next,
                }
            }
            types::INTERNAL_ERROR
        }
    }
}
macro_rules! export {
    ($(fn $name:ident($($arg:ident: $ty:ty),* $(,)?) $body:block)*) => {$ (
        #[doc = "# Safety\nAll accessed pointers/handles must satisfy the live, initialized, nonracing, correct-type and paired-release contracts in include/netdata-promql.h."]
        #[unsafe(no_mangle)]
        pub unsafe extern "C" fn $name($($arg: $ty),*) -> u32 {
            contain(|| $body)
        }
    )*};
}
pub(super) use export;

// Private to Netdata's HTTP sink and synchronous cursor. Public callback tables stay unchanged.
#[cfg(feature = "netdata-provider")]
export! {
    fn netdata_promql_execute_http(
        query: *const types::Query,
        provider: *const types::Provider,
        request: *const types::PreciseRequest,
        control: *const types::Control,
        output: *const types::Output,
        report: *mut *mut types::Report,
        next_scalar: provider::NextScalar,
    ) {
        unsafe { execute(query, provider, RawRequest::Precise(request), control, output, report, Some(next_scalar)) }
    }

    fn netdata_promql_point_release(value: *const types::CallbackControl, out: *mut *mut i64) {
        let out = checked::object(out)?;
        let slot = unsafe { checked::callback(value) }?.release_slot();
        unsafe { out.write(slot) };
        Ok(types::OK)
    }
}

unsafe fn borrow<'a, T, H>(value: *const H) -> Result<&'a T, Invalid> {
    let value = checked::object(value.cast::<T>().cast_mut())?;
    Ok(unsafe { value.as_ref() })
}
unsafe fn release<T, H>(value: *mut H) -> Result<u32, Invalid> {
    let value = value.cast::<T>();
    checked::region(value, 1)?;
    drop(unsafe { Arc::<T>::from_raw(value) });
    Ok(types::OK)
}
enum CallControl<'a> {
    Borrowed(&'a CoreControl),
    Private(CoreControl),
}
impl std::ops::Deref for CallControl<'_> {
    type Target = CoreControl;
    fn deref(&self) -> &CoreControl {
        match self {
            Self::Borrowed(value) => value,
            Self::Private(value) => value,
        }
    }
}
unsafe fn control<'a>(value: *const types::Control) -> Result<CallControl<'a>, Invalid> {
    if value.is_null() {
        Ok(CallControl::Private(CoreControl::default()))
    } else {
        Ok(CallControl::Borrowed(unsafe {
            borrow::<CoreControl, _>(value)
        }?))
    }
}
fn control_state(value: &CoreControl) -> types::ControlState {
    let (status, remaining) = value.check_remaining();
    types::ControlState {
        status: status.map_or_else(interrupted_status, |()| types::OK),
        deadline_present: u32::from(remaining.is_some()),
        remaining: observations::duration(remaining.unwrap_or_default()),
    }
}
fn interrupted_status(value: Interrupted) -> u32 {
    match value {
        Interrupted::Cancelled => types::CANCELLED,
        Interrupted::Deadline => types::DEADLINE,
    }
}
fn compile_status(value: &Result<(), CompileError>) -> u32 {
    match value {
        Ok(()) => types::OK,
        Err(CompileError::InvalidOption(_)) => types::INVALID_ARGUMENT,
        Err(CompileError::Parse(_)) => types::PARSE_ERROR,
        Err(CompileError::Interrupted(value)) => interrupted_status(*value),
        Err(CompileError::Internal) => types::INTERNAL_ERROR,
    }
}
fn execution_status(value: &Result<(), ExecutionError>) -> u32 {
    match value {
        Ok(()) => types::OK,
        Err(ExecutionError::Internal) => types::INTERNAL_ERROR,
        Err(ExecutionError::Sink(_)) => types::OUTPUT_ERROR,
        Err(ExecutionError::Evaluation(error)) => match error {
            EvaluationError::Interrupted(value)
            | EvaluationError::Storage(StorageError::Interrupted(value)) => {
                interrupted_status(*value)
            }
            EvaluationError::Storage(StorageError::Provider(_)) => types::PROVIDER_ERROR,
            EvaluationError::Unsupported(_) => types::UNSUPPORTED,
            _ => types::EVALUATION_ERROR,
        },
    }
}
fn request(value: types::Request) -> Result<QueryRequest, Invalid> {
    if value.reserved != 0 {
        return Err(Invalid("nonzero reserved request field"));
    }
    match value.kind {
        types::REQUEST_INSTANT => Ok(QueryRequest::Instant {
            time_ms: value.start_ms,
        }),
        types::REQUEST_RANGE => Ok(QueryRequest::Range {
            start_ms: value.start_ms,
            end_ms: value.end_ms,
            step_ms: value.step_ms,
        }),
        _ => Err(Invalid("invalid request tag")),
    }
}
enum RawRequest {
    Milliseconds(*const types::Request),
    Precise(*const types::PreciseRequest),
}
impl RawRequest {
    unsafe fn read(self) -> Result<crate::plan::time::Request, Invalid> {
        match self {
            Self::Milliseconds(value) => Ok(request(unsafe { checked::versioned(value) }?)?.into()),
            Self::Precise(value) => {
                let value: types::PreciseRequest = unsafe { checked::versioned(value) }?;
                if value.reserved != 0 {
                    return Err(Invalid("nonzero reserved request field"));
                }
                let timestamp = |value: types::Timestamp| {
                    if value.reserved != 0 || value.nanoseconds >= 1_000_000_000 {
                        Err(Invalid("invalid normalized timestamp"))
                    } else {
                        Ok(Timestamp {
                            unix_seconds: value.unix_seconds,
                            nanoseconds: value.nanoseconds,
                        })
                    }
                };
                let start = timestamp(value.start)?;
                let end = timestamp(value.end)?;
                Ok(match value.kind {
                    types::REQUEST_INSTANT => PreciseQueryRequest::Instant {
                        time: start,
                        lookback_ns: value.lookback_ns,
                    },
                    types::REQUEST_RANGE => PreciseQueryRequest::Range {
                        start,
                        end,
                        interval_ns: value.interval_ns,
                        lookback_ns: value.lookback_ns,
                    },
                    _ => return Err(Invalid("invalid request tag")),
                }
                .into())
            }
        }
    }
}

fn engine_options(value: types::EngineOptions) -> Result<EngineOptions, Invalid> {
    if value.flags & !types::OPTION_FLAGS != 0 || value.reserved != 0 {
        return Err(Invalid("invalid engine flags"));
    }
    let options = EngineOptions {
        parser: ParserOptions {
            experimental_functions: value.flags & types::EXPERIMENTAL_FUNCTIONS != 0,
            binop_fill_modifiers: value.flags & types::BINOP_FILL_MODIFIERS != 0,
            extended_range_selectors: value.flags & types::EXTENDED_RANGE_SELECTORS != 0,
            duration_expressions: value.flags & types::DURATION_EXPRESSIONS != 0,
        },
        lookback_ms: value.lookback_ms,
        no_step_subquery_interval_ms: value.no_step_subquery_interval_ms,
        start_timestamps: value.flags & types::START_TIMESTAMPS != 0,
        delayed_name_removal: value.flags & types::DELAYED_NAME_REMOVAL != 0,
    };
    options.validate().map_err(Invalid)?;
    Ok(options)
}

unsafe fn execute(
    query: *const types::Query,
    raw_provider: *const types::Provider,
    raw_request: RawRequest,
    raw_control: *const types::Control,
    raw_output: *const types::Output,
    out_report: *mut *mut types::Report,
    http: Option<provider::NextScalar>,
) -> Result<u32, Invalid> {
    let out_report = checked::object(out_report)?;
    unsafe { out_report.write(std::ptr::null_mut()) };
    let mut sink = unsafe { output::Sink::new(raw_output) }?;
    sink.retains_series_labels = http.is_some();
    let query = unsafe { borrow::<CompiledQuery, _>(query) }?;
    let account = query.execution_accounting();
    let request = unsafe { raw_request.read() }?;
    let control = unsafe { control(raw_control) }?;
    let provider = unsafe { provider::Provider::new(raw_provider, &account) }?;
    #[cfg(feature = "netdata-provider")]
    let provider = {
        let mut provider = provider;
        provider.next_scalar = http;
        provider
    };
    let mut report = Report::new(false);
    let slot = Arc::get_mut(&mut report).expect("unpublished execution report");
    let completed =
        query.execute_request_reported_in(&provider, request, &control, &mut sink, &account);
    let status = execution_status(&completed.result);
    slot.outcome = Outcome::Execute(completed.result);
    slot.annotations = completed.annotations;
    slot.observations = completed.observations;
    unsafe { out_report.write(Arc::into_raw(report).cast_mut().cast()) };
    Ok(status)
}
unsafe fn collect(
    query: *const types::Query,
    raw_provider: *const types::Provider,
    raw_request: RawRequest,
    raw_control: *const types::Control,
    out_result: *mut *mut types::ResultHandle,
    out_report: *mut *mut types::Report,
) -> Result<u32, Invalid> {
    let (out_result, out_report) = checked::distinct_outputs(out_result, out_report)?;
    unsafe {
        out_result.write(std::ptr::null_mut());
        out_report.write(std::ptr::null_mut());
    }
    let query = unsafe { borrow::<CompiledQuery, _>(query) }?;
    let request = unsafe { raw_request.read() }?;
    let control = unsafe { control(raw_control) }?;
    let account = query.execution_accounting();
    let provider = unsafe { provider::Provider::new(raw_provider, &account) }?;
    let mut report = Report::new(false);
    let report_slot = Arc::get_mut(&mut report).expect("unpublished collection report");
    let completed = match request {
        crate::plan::time::Request::Milliseconds(request) => {
            query.collect_reported_in(&provider, request, &control, &account)
        }
        crate::plan::time::Request::Precise(request) => {
            query.collect_precise_reported_in(&provider, request, &control, &account)
        }
    };
    let (result, outcome) = match completed.result {
        Ok(value) => (Some(Arc::new(value)), Ok(())),
        Err(error) => (None, Err(error)),
    };
    let status = execution_status(&outcome);
    report_slot.outcome = Outcome::Execute(outcome);
    report_slot.annotations = completed.annotations;
    report_slot.observations = account.snapshot();
    if let Some(result) = result {
        unsafe { out_result.write(Arc::into_raw(result).cast_mut().cast()) };
    }
    unsafe { out_report.write(Arc::into_raw(report).cast_mut().cast()) };
    Ok(status)
}

export! {
    fn netdata_promql_abi_version() { Ok(types::ABI_VERSION) }
    fn netdata_promql_engine_options_default(out: *mut types::EngineOptions) {
        let out = checked::object(out)?;
        let options = EngineOptions::default();
        unsafe { out.write(types::EngineOptions { header: types::Header::of::<types::EngineOptions>(), flags: types::DURATION_EXPRESSIONS, reserved: 0, lookback_ms: options.lookback_ms, no_step_subquery_interval_ms: options.no_step_subquery_interval_ms }) };
        Ok(types::OK)
    }
    fn netdata_promql_control_options_default(out: *mut types::ControlOptions) {
        let out = checked::object(out)?;
        unsafe { out.write(types::ControlOptions { header: types::Header::of::<types::ControlOptions>(), ..types::ControlOptions::default() }) };
        Ok(types::OK)
    }
    fn netdata_promql_engine_create(options: *const types::EngineOptions, out: *mut *mut types::Engine) {
        let out = checked::object(out)?;
        unsafe { out.write(std::ptr::null_mut()) };
        let options = if options.is_null() { EngineOptions::default() } else { engine_options(unsafe { checked::versioned(options) }?)? };
        let core = CoreEngine::default();
        let engine = Arc::new(Engine { core, options });
        unsafe { out.write(Arc::into_raw(engine).cast_mut().cast()) };
        Ok(types::OK)
    }
    fn netdata_promql_engine_release(value: *mut types::Engine) { unsafe { release::<Engine, _>(value) } }
    fn netdata_promql_control_create(engine: *const types::Engine, options: *const types::ControlOptions, out: *mut *mut types::Control) {
        let out = checked::object(out)?;
        unsafe { out.write(std::ptr::null_mut()) };
        unsafe { borrow::<Engine, _>(engine) }?;
        let options = if options.is_null() { types::ControlOptions::default() } else { unsafe { checked::versioned(options) }? };
        let deadline = if checked::present(options.deadline_present)? {
            if options.nanoseconds >= 1_000_000_000 { return Err(Invalid("invalid deadline nanoseconds")); }
            Some(std::time::Instant::now().checked_add(std::time::Duration::new(options.seconds, options.nanoseconds)).ok_or(Invalid("unrepresentable deadline"))?)
        } else { None };
        let value = Arc::new(CoreControl { cancellation: Default::default(), deadline });
        unsafe { out.write(Arc::into_raw(value).cast_mut().cast()) };
        Ok(types::OK)
    }
    fn netdata_promql_control_cancel(value: *const types::Control) {
        unsafe { borrow::<CoreControl, _>(value) }?.cancellation.cancel();
        Ok(types::OK)
    }
    fn netdata_promql_control_state(value: *const types::Control, out: *mut types::ControlState) {
        let out = checked::object(out)?;
        let value = control_state(unsafe { borrow::<CoreControl, _>(value) }?);
        unsafe { out.write(value) };
        Ok(types::OK)
    }
    fn netdata_promql_callback_control_state(value: *const types::CallbackControl, out: *mut types::ControlState) {
        let out = checked::object(out)?;
        let value = control_state(unsafe { checked::callback(value) }?.control);
        unsafe { out.write(value) };
        Ok(types::OK)
    }
    fn netdata_promql_control_release(value: *mut types::Control) { unsafe { release::<CoreControl, _>(value) } }
    fn netdata_promql_compile(engine: *const types::Engine, source: types::Bytes, raw_control: *const types::Control, out_query: *mut *mut types::Query, out_report: *mut *mut types::Report) {
        let (out_query, out_report) = checked::distinct_outputs(out_query, out_report)?;
        unsafe { out_query.write(std::ptr::null_mut()); out_report.write(std::ptr::null_mut()); }
        let engine = unsafe { borrow::<Engine, _>(engine) }?;
        let source = unsafe { checked::bytes(source) }?;
        let control = unsafe { control(raw_control) }?;
        let account = engine.core.accounting.query();
        let mut report = Report::new(true);
        let slot = Arc::get_mut(&mut report).expect("unpublished compile report");
        let query = match engine.core.compile_accounted(source, engine.options, &control, &account) {
            Ok(query) => Some(Arc::new(query)),
            Err(error) => { slot.outcome = Outcome::Compile(Err(error)); None },
        };
        let Outcome::Compile(outcome) = &slot.outcome else { unreachable!() };
        let status = compile_status(outcome);
        slot.observations = account.snapshot();
        drop(control);
        if let Some(query) = query { unsafe { out_query.write(Arc::into_raw(query).cast_mut().cast()) }; }
        unsafe { out_report.write(Arc::into_raw(report).cast_mut().cast()) };
        Ok(status)
    }
    fn netdata_promql_query_release(value: *mut types::Query) { unsafe { release::<CompiledQuery, _>(value) } }
    fn netdata_promql_execute(query: *const types::Query, raw_provider: *const types::Provider, raw_request: *const types::Request, raw_control: *const types::Control, raw_output: *const types::Output, out_report: *mut *mut types::Report) {
        unsafe { execute(query, raw_provider, RawRequest::Milliseconds(raw_request), raw_control, raw_output, out_report, None) }
    }
    fn netdata_promql_execute_precise(query: *const types::Query, raw_provider: *const types::Provider, raw_request: *const types::PreciseRequest, raw_control: *const types::Control, raw_output: *const types::Output, out_report: *mut *mut types::Report) {
        unsafe { execute(query, raw_provider, RawRequest::Precise(raw_request), raw_control, raw_output, out_report, None) }
    }
    fn netdata_promql_collect(query: *const types::Query, raw_provider: *const types::Provider, raw_request: *const types::Request, raw_control: *const types::Control, out_result: *mut *mut types::ResultHandle, out_report: *mut *mut types::Report) {
        unsafe { collect(query, raw_provider, RawRequest::Milliseconds(raw_request), raw_control, out_result, out_report) }
    }
    fn netdata_promql_collect_precise(query: *const types::Query, raw_provider: *const types::Provider, raw_request: *const types::PreciseRequest, raw_control: *const types::Control, out_result: *mut *mut types::ResultHandle, out_report: *mut *mut types::Report) {
        unsafe { collect(query, raw_provider, RawRequest::Precise(raw_request), raw_control, out_result, out_report) }
    }
    fn netdata_promql_report_release(value: *mut types::Report) { unsafe { release::<Report, _>(value) } }
    fn netdata_promql_result_release(value: *mut types::ResultHandle) { unsafe { release::<CollectedResult, _>(value) } }
}
