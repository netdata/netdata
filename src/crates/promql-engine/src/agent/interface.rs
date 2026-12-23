// SPDX-License-Identifier: GPL-3.0-or-later
//! Everything the Agent's C code and this crate share. `build.rs` makes `netdata-promql.h` from `src/agent/interface.rs`,
//! with all of its comments.
//!
//! The rules for both sides:
//! - One request is one call of `netdata_promql_respond`, on the caller's thread. Nothing outlives the call.
//! - Every pointer is valid for the call that receives it, unless its comment says more. A length may be 0, and then
//!   the pointer may be null.
//! - An enum has only the values that its type lists. Rust does not check what C gives it.
//! - The functions of the reader and the response return normally: no exceptions, no `longjmp`.
use std::ffi::c_void;

/// Bytes of any content, without a terminator.
#[repr(C)]
#[derive(Clone, Copy, Debug)]
pub struct Bytes {
    pub data: *const u8,
    pub len: usize,
}

/// What a function of the reader did.
#[cfg_attr(not(test), expect(dead_code, reason = "C makes the values"))]
#[repr(C)]
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum Status {
    /// It did what was asked.
    Ok,
    /// There is nothing more to read.
    End,
    /// The next point is later than the asked time. It stays unread.
    BeforeNext,
    /// The stop flag is set.
    Cancelled,
    /// The time given to `open` is over.
    Deadline,
    /// The read failed, and `failure` returns the reason.
    Failed,
}

/// What a request asks for. The names are those of the paths after `/api/v1/`.
#[cfg_attr(not(test), expect(dead_code, reason = "C makes the values"))]
#[repr(C)]
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum Endpoint {
    /// `query`: the value of an expression at one time.
    Query,
    /// `query_range`: the values of an expression at each step of a time range.
    QueryRange,
    /// `labels`: the names of the labels.
    Labels,
    /// `label/<name>/values`: the values of one label.
    LabelValues,
    /// `series`: the labels of each series.
    Series,
    /// `metadata`: the type, the help text and the unit of the metrics.
    Metadata,
}

/// The HTTP method of a request.
#[cfg_attr(not(test), expect(dead_code, reason = "C makes the values"))]
#[repr(C)]
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum Method {
    /// The parameters are in the query string.
    Get,
    /// The body may have parameters too. Not every endpoint accepts it.
    Post,
    /// Any other method, which gets an error.
    Other,
}

/// The `[promql]` section of the Agent's configuration.
#[repr(C)]
#[derive(Clone, Copy, Debug)]
pub struct Settings {
    /// Positive.
    pub lookback_ms: i64,
    /// The step of a subquery that has none. Positive.
    pub subquery_step_ms: i64,
    pub experimental_functions: bool,
    pub binary_fill_modifiers: bool,
    pub extended_range_selectors: bool,
    pub start_timestamps: bool,
    pub delayed_name_removal: bool,
}

/// One HTTP request, not decoded.
#[repr(C)]
pub struct Request {
    pub endpoint: Endpoint,
    pub method: Method,
    /// The path and the query string.
    pub url: Bytes,
    pub content_type: Bytes,
    pub body: Bytes,
    pub settings: Settings,
    /// The number of configured storage tiers.
    pub tiers: u32,
    /// The time that the client still allows: 0 when it is over, the largest value for no limit.
    pub timeout_us: u64,
    /// Set by another thread to end the request early. Both languages access it atomically.
    pub stop: *const bool,
}

/// Inclusive on both ends.
#[repr(C)]
#[derive(Clone, Copy, Debug)]
pub struct Bounds {
    pub start_ms: i64,
    pub end_ms: i64,
}

/// What the request reads, known before the first read.
#[repr(C)]
pub struct Read {
    /// All the time that a query reads. The metric descriptions have no time.
    pub bounds: Bounds,
    /// The time left for the request, the largest value for no limit.
    pub timeout_us: u64,
    /// The only storage tier to read, or -1.
    pub tier: i32,
    /// Remove the sign that a chart gives a counter for its presentation.
    pub absolute: bool,
    /// Only metric names matter, so one series of a metric is enough.
    pub names_only: bool,
    /// Fill `Usage::selection`.
    pub count_selection: bool,
}

/// How coarse the samples of a range query may be.
#[repr(C)]
pub struct TierPlan {
    pub coarsest_ms: i64,
    pub last_evaluation_ms: i64,
    pub counter: bool,
    pub average: bool,
}

/// How a condition compares the value of its label. A regex must match the whole value.
#[repr(C)]
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum MatchKind {
    /// `=`
    Equal,
    /// `!=`
    NotEqual,
    /// `=~`
    Regex,
    /// `!~`
    NotRegex,
}

/// One condition of a selector. The engine checks all of them again, so the reader may ignore any.
#[repr(C)]
#[derive(Clone, Copy, Debug)]
pub struct Matcher {
    pub kind: MatchKind,
    pub name: Bytes,
    pub value: Bytes,
}

#[repr(C)]
#[derive(Clone, Copy, Debug)]
pub struct Label {
    pub name: Bytes,
    pub value: Bytes,
}

/// One series, valid until `series_close`. The label names are unique and sorted.
#[repr(C)]
#[derive(Clone, Copy, Debug)]
pub struct Series {
    pub handle: *mut c_void,
    pub labels: *const Label,
    pub label_count: usize,
}

#[repr(C)]
#[derive(Clone, Copy, Debug, Default)]
pub struct Sample {
    pub time_ms: i64,
    /// The bits of a double. A signalling NaN marks a stale series and must not pass through a register that changes it.
    pub value_bits: u64,
}

/// One metric description for the `metadata` endpoint.
#[repr(C)]
pub struct Description {
    pub name: Bytes,
    pub kind: Bytes,
    pub help: Bytes,
    pub unit: Bytes,
}

/// Takes one description. The reader stops with `OK` when it returns false.
pub type Describe =
    unsafe extern "C" fn(data: *mut c_void, description: *const Description) -> bool;

/// What the selection of series and the reads did.
#[repr(C)]
#[derive(Clone, Copy, Debug, Default)]
pub struct SelectionUsage {
    pub contexts_visited: u64,
    pub contexts_admitted: u64,
    pub contexts_selected: u64,
    pub instances_visited: u64,
    pub instances_selected: u64,
    pub metrics_visited: u64,
    pub metrics_selected: u64,
    pub aliases_emitted: u64,
    pub cursors_opened: u64,
    pub readers_opened: u64,
    pub cache_lookups: u64,
    pub acquired_pages: u64,
    pub replay_points: u64,
    pub codec_prefix: u64,
    pub counter_prefix: u64,
}

/// The largest number of storage tiers.
pub const MAX_TIERS: usize = 5;

/// What the request used so far. The query statistics report it.
#[repr(C)]
#[derive(Clone, Copy, Debug, Default)]
pub struct Usage {
    pub pages: [u64; MAX_TIERS],
    pub points: [u64; MAX_TIERS],
    pub reconstruction_points: u64,
    /// A count reached its maximum and stopped there.
    pub overflowed: bool,
    pub selection: SelectionUsage,
}

/// How the engine reads the Agent's data. The engine closes once what it opened, also when it fails: a cursor before
/// its series, and the reader last. A series may stay open after its selection.
///
/// Any function that returns a status may return `CANCELLED`, `DEADLINE` or `FAILED`; then the others of its outputs
/// are not used, and an open did not open anything.
#[repr(C)]
pub struct Reader {
    /// Given to `open`, `close`, `tier_plan`, `selection_open`, `describe`, `failure` and `usage`.
    pub context: *mut c_void,
    /// Called once, before any other function.
    pub open: unsafe extern "C" fn(context: *mut c_void, read: *const Read) -> Status,
    pub close: unsafe extern "C" fn(context: *mut c_void),
    pub tier_plan: unsafe extern "C" fn(context: *mut c_void, plan: *const TierPlan),
    pub selection_open: unsafe extern "C" fn(
        context: *mut c_void,
        matchers: *const Matcher,
        count: usize,
        selection: *mut *mut c_void,
    ) -> Status,
    pub selection_close: unsafe extern "C" fn(selection: *mut c_void),
    /// The next series, or `END`.
    pub selection_next: unsafe extern "C" fn(selection: *mut c_void, series: *mut Series) -> Status,
    pub series_close: unsafe extern "C" fn(series: *mut c_void),
    pub cursor_open: unsafe extern "C" fn(
        series: *mut c_void,
        bounds: Bounds,
        cursor: *mut *mut c_void,
    ) -> Status,
    pub cursor_close: unsafe extern "C" fn(cursor: *mut c_void),
    /// The next sample up to `until_ms`, `BEFORE_NEXT` or `END`.
    ///
    /// With `released`, the engine reads nothing again and needs no stale marker: the cursor skips the ones before
    /// `until_ms`, may release what it passed, and then stores the time through which it did. The engine gives a
    /// `released` that holds 0 or a time from an earlier call.
    pub cursor_next: unsafe extern "C" fn(
        cursor: *mut c_void,
        until_ms: i64,
        released: *mut i64,
        sample: *mut Sample,
    ) -> Status,
    /// The engine does not need the samples before `from_ms` again.
    pub cursor_release: unsafe extern "C" fn(cursor: *mut c_void, from_ms: i64) -> Status,
    /// Start to read again, at `first_ms`, what `cursor_next` returned and `cursor_release` kept.
    pub cursor_window: unsafe extern "C" fn(cursor: *mut c_void, first_ms: i64) -> Status,
    /// The next sample of that window up to `until_ms`, or `END`.
    pub cursor_window_next:
        unsafe extern "C" fn(cursor: *mut c_void, until_ms: i64, sample: *mut Sample) -> Status,
    /// Gives the descriptions of one metric, or of all metrics when the name is empty, to `describe`.
    pub describe: unsafe extern "C" fn(
        context: *mut c_void,
        metric: Bytes,
        describe: Describe,
        data: *mut c_void,
    ) -> Status,
    /// The reason of the last `FAILED`, valid until the next call of any function.
    pub failure: unsafe extern "C" fn(context: *mut c_void) -> Bytes,
    pub usage: unsafe extern "C" fn(context: *mut c_void) -> *const Usage,
}

/// Takes the body of the HTTP response, which is always JSON.
#[repr(C)]
pub struct Response {
    pub context: *mut c_void,
    /// Takes a copy of the complete body. The last thing that a request calls, at most once. Returns false when it
    /// cannot. When the work takes long, it looks at `Request::stop` and at the time left for the request, which is the
    /// largest value for no limit.
    pub write: unsafe extern "C" fn(context: *mut c_void, text: Bytes, timeout_us: u64) -> bool,
}

/// Answers one request of the Prometheus HTTP API and returns the HTTP status code.
///
/// Returns 0 when there is no body: `Response::write` returned false or was not called.
///
/// # Safety
/// The arguments must follow the rules of this file.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn netdata_promql_respond(
    request: *const Request,
    reader: *const Reader,
    response: *const Response,
) -> u32 {
    unsafe { super::respond(&*request, &*reader, &*response) }
}
