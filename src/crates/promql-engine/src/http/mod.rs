// SPDX-License-Identifier: GPL-3.0-or-later
//! The Prometheus HTTP API: from the bytes of a request to the JSON of its answer.
mod discovery;
mod form;
pub(crate) mod json;
mod output;
#[cfg(test)]
mod tests;

pub(crate) use crate::agent::interface::{Settings, Usage};
use crate::{
    base::accounting::{QueryAccounting, QueryObservations},
    eval::execution::{
        CompileError, CompiledQuery, EngineOptions, ExecutionError, PreciseQueryRequest, Timestamp,
    },
    frontend::{
        ast::{ParseError, ParserOptions, ValueType},
        http,
    },
    plan::rules::EvaluationError,
    storage::{Control, Interrupted, Provider, StorageError},
};
use form::Form;
use json::Writer;
use std::{
    fmt::Write,
    panic::{AssertUnwindSafe, catch_unwind},
    time::{Duration, Instant, SystemTime, UNIX_EPOCH},
};

/// The default of Prometheus (`--query.timeout`).
const DEFAULT_TIMEOUT: Duration = Duration::from_secs(120);

/// What an endpoint reads, besides its time range.
#[derive(Clone, Copy, Default)]
pub(crate) struct Reading {
    pub(crate) tier: Option<u32>,
    /// The evaluator may choose how coarse the samples are.
    pub(crate) plans_tiers: bool,
    pub(crate) absolute: bool,
    pub(crate) names_only: bool,
    pub(crate) count_selection: bool,
}

/// The type, help text and unit of a metric.
#[derive(Clone, Copy)]
pub(crate) struct Description<'a> {
    pub(crate) name: &'a [u8],
    pub(crate) kind: &'a [u8],
    pub(crate) help: &'a [u8],
    pub(crate) unit: &'a [u8],
}

/// Where the answers come from.
pub(crate) trait Store {
    type Provider<'a>: Provider
    where
        Self: 'a;

    fn provider<'a>(&'a self, reading: Reading, account: &'a QueryAccounting)
    -> Self::Provider<'a>;

    /// Visits the descriptions of one metric, or of all metrics when the name is empty.
    fn describe(
        &self,
        metric: &[u8],
        control: &Control,
        visit: &mut dyn FnMut(Description<'_>),
    ) -> Result<(), StorageError>;

    fn usage(&self) -> Usage;
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(crate) enum Endpoint {
    Query,
    QueryRange,
    Labels,
    LabelValues,
    Series,
    Metadata,
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(crate) enum Method {
    Get,
    Post,
    Other,
}

pub(crate) struct Request<'a> {
    pub(crate) endpoint: Endpoint,
    pub(crate) method: Method,
    pub(crate) url: &'a [u8],
    pub(crate) content_type: &'a [u8],
    pub(crate) body: &'a [u8],
    pub(crate) settings: Settings,
    pub(crate) tiers: u32,
}

/// Why a request has no result. It becomes the JSON of the answer.
#[derive(Debug)]
struct Failure {
    code: u32,
    kind: &'static str,
    message: Vec<u8>,
    /// What a query used until it failed, when the request asked for it.
    used: Option<(QueryObservations, Usage)>,
}

impl Failure {
    fn new(code: u32, kind: &'static str, message: impl Into<Vec<u8>>) -> Self {
        Self {
            code,
            kind,
            message: message.into(),
            used: None,
        }
    }

    fn bad_data(message: impl Into<Vec<u8>>) -> Self {
        Self::new(400, "bad_data", message)
    }

    fn parameter(name: &str, message: impl Into<Vec<u8>>) -> Self {
        Self::bad_data(message).before(&format!("invalid parameter \"{name}\": "))
    }

    fn before(mut self, text: &str) -> Self {
        self.message.splice(..0, text.bytes());
        self
    }

    fn write(&self, text: &mut Vec<u8>) {
        text.extend_from_slice(b"{\"status\":\"error\",\"errorType\":");
        json::string(text, self.kind.as_bytes());
        text.extend_from_slice(b",\"error\":");
        json::string(text, &self.message);
        if let Some((observations, usage)) = &self.used {
            text.extend_from_slice(b",\"stats\":{\"available\":true");
            output::resources(text, observations, usage, "execution-report");
            text.push(b'}');
        }
        text.push(b'}');
    }
}

impl From<Interrupted> for Failure {
    fn from(value: Interrupted) -> Self {
        match value {
            Interrupted::Cancelled => Self::new(499, "canceled", "query cancelled"),
            Interrupted::Deadline => Self::new(503, "timeout", "query deadline exceeded"),
        }
    }
}

impl From<ExecutionError> for Failure {
    fn from(error: ExecutionError) -> Self {
        let error = match error {
            ExecutionError::Internal => {
                return Self::new(500, "internal", "internal PromQL error");
            }
            ExecutionError::Sink(message) => return Self::new(500, "internal", message),
            ExecutionError::Evaluation(error) => error,
        };
        let message = match error {
            EvaluationError::Interrupted(error)
            | EvaluationError::Storage(StorageError::Interrupted(error)) => return error.into(),
            EvaluationError::Storage(StorageError::Provider(message)) => {
                return Self::new(500, "internal", message);
            }
            EvaluationError::Storage(StorageError::Invalid(message))
            | EvaluationError::Invalid(message)
            | EvaluationError::Unsupported(message) => message.into(),
            EvaluationError::Storage(StorageError::Runtime { message, .. })
            | EvaluationError::Preparation(message)
            | EvaluationError::Runtime(message)
            | EvaluationError::WrappedRuntime(message)
            | EvaluationError::Regex(message)
            | EvaluationError::Expansion(message) => message,
        };
        Self::new(422, "execution", message)
    }
}

/// The first error of a parse, after its line and column as Prometheus prints them.
fn parse_failure(errors: &[ParseError], source: &[u8]) -> Failure {
    let error = &errors[0];
    let position = match source.get(..error.span.start) {
        _ if source.is_empty() => "unknown position".into(),
        None => "invalid position".into(),
        Some(before) => {
            let line = before.split(|&byte| byte == b'\n');
            let column = line.clone().next_back().map_or(0, <[u8]>::len) + 1;
            format!("{}:{column}", line.count())
        }
    };
    Failure::bad_data(&*error.message).before(&format!("{position}: parse error: "))
}

pub(crate) struct Answer {
    /// The HTTP status code.
    pub code: u32,
    /// The JSON.
    pub text: Vec<u8>,
    /// When the delivery must end. An error has none.
    pub deadline: Option<Instant>,
}

pub(crate) fn respond(request: &Request<'_>, store: &impl Store, control: &Control) -> Answer {
    let mut writer = Writer::default();
    writer.deadline = control.deadline;
    let result = catch_unwind(AssertUnwindSafe(|| {
        answer(request, store, control, &mut writer)
    }))
    .unwrap_or(Err(ExecutionError::Internal.into()));
    let code = match result {
        Ok(()) => 200,
        Err(failure) => {
            writer.text.clear();
            writer.deadline = None;
            failure.write(&mut writer.text);
            failure.code
        }
    };
    Answer {
        code,
        text: writer.text,
        deadline: writer.deadline,
    }
}

fn answer(
    request: &Request<'_>,
    store: &impl Store,
    control: &Control,
    writer: &mut Writer,
) -> Result<(), Failure> {
    control.check()?;
    let accepts_post = !matches!(request.endpoint, Endpoint::LabelValues | Endpoint::Metadata);
    if request.method != Method::Get && !(request.method == Method::Post && accepts_post) {
        return Err(Failure::new(405, "bad_data", "method not allowed"));
    }
    let form = Form::new(request);
    match request.endpoint {
        Endpoint::Query | Endpoint::QueryRange => query(request, &form, store, control, writer),
        Endpoint::Metadata => discovery::metadata(&form, store, control, writer),
        _ => discovery::labels(request, &form, store, control, writer),
    }
}

impl From<Settings> for EngineOptions {
    fn from(settings: Settings) -> Self {
        Self {
            parser: ParserOptions {
                experimental_functions: settings.experimental_functions,
                binop_fill_modifiers: settings.binary_fill_modifiers,
                extended_range_selectors: settings.extended_range_selectors,
                duration_expressions: true,
            },
            lookback_ms: settings.lookback_ms,
            no_step_subquery_interval_ms: settings.subquery_step_ms,
            start_timestamps: settings.start_timestamps,
            delayed_name_removal: settings.delayed_name_removal,
        }
    }
}

/// `limit`: 0 for none.
fn limit(form: &Form, account: &QueryAccounting) -> Result<usize, Failure> {
    http::parse_limit(form.value("limit"), account)
        .map(|limit| usize::try_from(limit).unwrap_or(usize::MAX))
        .map_err(|error| Failure::parameter("limit", error))
}

fn time(form: &Form, name: &str, account: &QueryAccounting) -> Result<Timestamp, Failure> {
    http::parse_time(form.value(name), account).map_err(|error| Failure::parameter(name, error))
}

fn optional_time(
    form: &Form,
    name: &str,
    default: Timestamp,
    account: &QueryAccounting,
) -> Result<Timestamp, Failure> {
    let value = form.value(name);
    if value.is_empty() {
        return Ok(default);
    }
    http::parse_time(value, account).map_err(|error| {
        let mut message = format!("invalid time value for '{name}': ").into_bytes();
        message.extend_from_slice(&error);
        Failure::parameter(name, message)
    })
}

fn duration(form: &Form, name: &str, account: &QueryAccounting) -> Result<i64, Failure> {
    http::parse_duration(form.value(name), account).map_err(|error| Failure::parameter(name, error))
}

/// `options`: whether it is `absolute`.
fn absolute(form: &Form) -> Result<bool, Failure> {
    match form.value("options") {
        b"" => Ok(false),
        b"absolute" => Ok(true),
        _ => Err(Failure::parameter(
            "options",
            "unsupported PromQL option; supported value is absolute",
        )),
    }
}

fn tier(form: &Form, tiers: u32, account: &QueryAccounting) -> Result<Option<u32>, Failure> {
    let Some(value) = form.get("tier") else {
        return Ok(None);
    };
    // The parser of `limit` also accepts a sign.
    value
        .first()
        .filter(|byte| byte.is_ascii_digit())
        .and_then(|_| http::parse_limit(value, account).ok())
        .and_then(|tier| u32::try_from(tier).ok())
        .filter(|tier| *tier < tiers)
        .map(Some)
        .ok_or_else(|| Failure::parameter("tier", "expected a configured storage tier index"))
}

fn now() -> Timestamp {
    let now = SystemTime::now()
        .duration_since(UNIX_EPOCH)
        .unwrap_or_default();
    Timestamp {
        unix_seconds: now.as_secs() as i64,
        nanoseconds: now.subsec_nanos(),
    }
}

/// The limit in time of a query: the caller's or the one of the form, whichever ends first.
fn deadline(
    form: &Form,
    caller: Option<Instant>,
    account: &QueryAccounting,
) -> Result<Option<Instant>, Failure> {
    if form.value("timeout").is_empty() {
        return Ok(caller.or_else(|| Instant::now().checked_add(DEFAULT_TIMEOUT)));
    }
    let timeout = u64::try_from(duration(form, "timeout", account)?).unwrap_or(0);
    let own = Instant::now().checked_add(Duration::from_nanos(timeout));
    Ok(caller.into_iter().chain(own).min())
}

fn query(
    request: &Request<'_>,
    form: &Form,
    store: &impl Store,
    control: &Control,
    writer: &mut Writer,
) -> Result<(), Failure> {
    let account = QueryAccounting::default();
    let limit = limit(form, &account)?;
    let range = request.endpoint == Endpoint::QueryRange;
    let (mut start, mut end, mut interval_ns) = (now(), now(), 0);
    if range {
        start = time(form, "start", &account)?;
        end = time(form, "end", &account)?;
        if end.before(start) {
            let message = "end timestamp must not be before start time";
            return Err(Failure::parameter("end", message));
        }
        interval_ns = duration(form, "step", &account)?;
        if interval_ns <= 0 {
            let message = "zero or negative query resolution step widths are not accepted. Try a positive integer";
            return Err(Failure::parameter("step", message));
        }
    } else {
        start = optional_time(form, "time", start, &account)?;
    }
    let deadline = deadline(form, control.deadline, &account)?;
    writer.deadline = deadline;
    let mut lookback_ns = request.settings.lookback_ms.saturating_mul(1_000_000);
    if !form.value("lookback_delta").is_empty() {
        let value =
            http::parse_duration(form.value("lookback_delta"), &account).map_err(|error| {
                Failure::bad_data(error).before("error parsing lookback delta duration: ")
            })?;
        if value > 0 {
            lookback_ns = value;
        }
    }
    let tier = tier(form, request.tiers, &account)?;
    let source = form.value("query");
    let compiled =
        CompiledQuery::compile_accounted(source, request.settings.into(), control, &account)
            .map_err(|error| match error {
                CompileError::Parse(errors) => {
                    parse_failure(&errors, source).before("invalid parameter \"query\": ")
                }
                CompileError::Interrupted(error) => error.into(),
                CompileError::InvalidOption(message) => Failure::new(500, "internal", message),
                CompileError::Internal => ExecutionError::Internal.into(),
            })?;
    if range && !matches!(compiled.value_type(), ValueType::Scalar | ValueType::Vector) {
        let found = match compiled.value_type() {
            ValueType::Matrix => "range vector",
            _ => "string",
        };
        let mut message = String::new();
        let _ = write!(
            message,
            "invalid expression type \"{found}\" for range query, must be Scalar or instant Vector"
        );
        return Err(Failure::parameter("query", message));
    }
    let stats = form.value("stats");
    let reading = Reading {
        tier,
        plans_tiers: range && tier.is_none(),
        absolute: absolute(form)?,
        names_only: false,
        count_selection: stats == b"all",
    };
    let time = if range {
        PreciseQueryRequest::Range {
            start,
            end,
            interval_ns,
            lookback_ns,
        }
    } else {
        PreciseQueryRequest::Instant {
            time: start,
            lookback_ns,
        }
    };
    let control = Control {
        deadline,
        ..control.clone()
    };
    let account = QueryAccounting::default();
    let provider = store.provider(reading, &account);
    let usage = || store.usage();
    let mut sink = output::Sink::new(writer, limit, stats, &usage, &control, &account);
    let report =
        compiled.execute_request_reported_in(&provider, time.into(), &control, &mut sink, &account);
    report.result.map_err(|error| {
        let mut failure = Failure::from(error);
        failure.used = (stats == b"all").then(|| (report.observations, store.usage()));
        failure
    })
}
