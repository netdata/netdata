// SPDX-License-Identifier: GPL-3.0-or-later
//! The Prometheus HTTP API: from the bytes of a request to the JSON of its answer.
mod discovery;
mod form;
pub(crate) mod json;
mod output;
pub(crate) mod parameters;
#[cfg(test)]
mod tests;

use crate::{
    CompiledQuery, EngineOptions, Error, ErrorKind, ParserOptions, QueryObservations, QueryTime,
    Timestamp, ValueType,
    storage::{Control, Interrupted, Provider, StorageError},
};
pub(crate) use crate::{
    agent::{Description, Reading, usage::Usage},
    interface::{Endpoint, Method, Settings},
};
use form::Form;
use json::Writer;
use std::{
    fmt::Write,
    panic::{AssertUnwindSafe, catch_unwind},
    time::{Duration, Instant, SystemTime},
};

/// The default of Prometheus (`--query.timeout`).
const DEFAULT_TIMEOUT: Duration = Duration::from_secs(120);

/// Where the answers come from.
pub(crate) trait Store {
    type Provider<'a>: Provider
    where
        Self: 'a;

    fn provider(&self, reading: Reading) -> Self::Provider<'_>;

    /// Visits the descriptions of one metric, or of all metrics when the name is empty.
    fn describe(
        &self,
        metric: &[u8],
        control: &Control,
        visit: &mut dyn FnMut(Description<'_>),
    ) -> Result<(), StorageError>;

    fn usage(&self) -> Usage;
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

impl From<Error> for Failure {
    fn from(error: Error) -> Self {
        let (code, kind) = match error.kind() {
            ErrorKind::Cancelled => (499, "canceled"),
            ErrorKind::TimedOut => (503, "timeout"),
            ErrorKind::Expression => (400, "bad_data"),
            ErrorKind::Request
            | ErrorKind::Evaluation
            | ErrorKind::Select
            | ErrorKind::Contract => (422, "execution"),
            _ => (500, "internal"),
        };
        Self::new(code, kind, error.message())
    }
}

impl From<Interrupted> for Failure {
    fn from(why: Interrupted) -> Self {
        Error::from(why).into()
    }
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
    .unwrap_or_else(|_| Err(Failure::new(500, "internal", "internal PromQL error")));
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

/// C gives no negative time.
fn milliseconds(milliseconds: i64) -> Duration {
    Duration::from_millis(u64::try_from(milliseconds).unwrap_or(0))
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
            lookback: milliseconds(settings.lookback_ms),
            no_step_subquery_interval: milliseconds(settings.subquery_step_ms),
            start_timestamps: settings.start_timestamps,
            delayed_name_removal: settings.delayed_name_removal,
        }
    }
}

/// `limit`: 0 for none.
fn limit(form: &Form) -> Result<usize, Failure> {
    parameters::parse_limit(form.value("limit"))
        .map(|limit| usize::try_from(limit).unwrap_or(usize::MAX))
        .map_err(|error| Failure::parameter("limit", error))
}

fn time(form: &Form, name: &str) -> Result<Timestamp, Failure> {
    parameters::parse_time(form.value(name)).map_err(|error| Failure::parameter(name, error))
}

fn optional_time(form: &Form, name: &str, default: Timestamp) -> Result<Timestamp, Failure> {
    let value = form.value(name);
    if value.is_empty() {
        return Ok(default);
    }
    parameters::parse_time(value).map_err(|error| {
        let mut message = format!("invalid time value for '{name}': ").into_bytes();
        message.extend_from_slice(&error);
        Failure::parameter(name, message)
    })
}

fn duration(form: &Form, name: &str) -> Result<i64, Failure> {
    parameters::parse_duration(form.value(name)).map_err(|error| Failure::parameter(name, error))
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

fn tier(form: &Form, tiers: u32) -> Result<Option<u32>, Failure> {
    let Some(value) = form.get("tier") else {
        return Ok(None);
    };
    // The parser of `limit` also accepts a sign.
    value
        .first()
        .filter(|byte| byte.is_ascii_digit())
        .and_then(|_| parameters::parse_limit(value).ok())
        .and_then(|tier| u32::try_from(tier).ok())
        .filter(|tier| *tier < tiers)
        .map(Some)
        .ok_or_else(|| Failure::parameter("tier", "expected a configured storage tier index"))
}

/// The limit in time of a query: the caller's or the one of the form, whichever ends first.
fn deadline(form: &Form, caller: Option<Instant>) -> Result<Option<Instant>, Failure> {
    if form.value("timeout").is_empty() {
        return Ok(caller.or_else(|| Instant::now().checked_add(DEFAULT_TIMEOUT)));
    }
    let timeout = u64::try_from(duration(form, "timeout")?).unwrap_or(0);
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
    let limit = limit(form)?;
    let range = request.endpoint == Endpoint::QueryRange;
    let now = Timestamp::from(SystemTime::now());
    let (mut start, mut end, mut interval_ns) = (now, now, 0);
    if range {
        start = time(form, "start")?;
        end = time(form, "end")?;
        if end.before(start) {
            let message = "end timestamp must not be before start time";
            return Err(Failure::parameter("end", message));
        }
        interval_ns = duration(form, "step")?;
        if interval_ns <= 0 {
            let message = "zero or negative query resolution step widths are not accepted. Try a positive integer";
            return Err(Failure::parameter("step", message));
        }
    } else {
        start = optional_time(form, "time", start)?;
    }
    let deadline = deadline(form, control.deadline)?;
    writer.deadline = deadline;
    let mut options = EngineOptions::from(request.settings);
    if !form.value("lookback_delta").is_empty() {
        let value = parameters::parse_duration(form.value("lookback_delta")).map_err(|error| {
            Failure::bad_data(error).before("error parsing lookback delta duration: ")
        })?;
        if value > 0 {
            options.lookback = Duration::from_nanos(value as u64);
        }
    }
    let tier = tier(form, request.tiers)?;
    let source = form.value("query");
    control.check()?;
    let compiled = CompiledQuery::new(source, options).map_err(|error| {
        let expression = error.kind() == ErrorKind::Expression;
        let failure = Failure::from(error);
        if expression {
            failure.before("invalid parameter \"query\": ")
        } else {
            failure
        }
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
        may_repeat: false,
        count_selection: stats == b"all",
    };
    let time = if range {
        let step = Duration::from_nanos(interval_ns as u64);
        QueryTime::Range { start, end, step }
    } else {
        QueryTime::Instant(start)
    };
    let control = Control {
        deadline,
        ..control.clone()
    };
    let provider = store.provider(reading);
    let report = compiled.evaluate_as(&output::Json, &provider, time, &control);
    let observations = &report.observations;
    let written = report.result.map_err(Failure::from).and_then(|answer| {
        let usage = || store.usage();
        output::write(writer, answer, limit, stats, observations, &usage, &control)
    });
    written.map_err(|mut failure| {
        failure.used = (stats == b"all").then(|| (report.observations.clone(), store.usage()));
        failure
    })
}
