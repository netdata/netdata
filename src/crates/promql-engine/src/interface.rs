// SPDX-License-Identifier: GPL-3.0-or-later
//! The call with which the Agent's C code asks for the answer to a request. `build.rs` makes `netdata-promql.h` from
//! `src/interface.rs`, with all of its comments.
//!
//! The rules for both sides:
//! - One request is one call of `netdata_promql_respond`, on the caller's thread. Nothing outlives the call.
//! - Every pointer is valid for the call that receives it, unless its comment says more. A length may be 0, and then
//!   the pointer may be null.
//! - An enum has only the values that its type lists. Rust does not check what C gives it.
//! - `_ms` is milliseconds and `_us` is microseconds.
use netdata_agent::Poll;
use std::ffi::c_void;

/// Bytes of any content, without a terminator.
#[repr(C)]
#[derive(Clone, Copy, Debug)]
pub struct Bytes {
    pub data: *const u8,
    pub len: usize,
}

impl Bytes {
    pub(super) fn of(value: &[u8]) -> Self {
        Self {
            data: value.as_ptr(),
            len: value.len(),
        }
    }

    /// # Safety
    /// The bytes must stay valid and unchanged for `'a`.
    pub(super) unsafe fn get<'a>(self) -> &'a [u8] {
        if self.len == 0 {
            return &[];
        }
        // SAFETY: the pointer may be null only when the length is 0; the caller has the rest.
        unsafe { std::slice::from_raw_parts(self.data, self.len) }
    }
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

/// The options of the engine in the `[promql]` section of `netdata.conf`. Each comment starts with the name there.
#[repr(C)]
#[derive(Clone, Copy, Debug)]
pub struct Settings {
    /// `lookback delta`: how long a sample stays the current value of its series. Positive. A request may replace it.
    pub lookback_ms: i64,
    /// `default subquery step`: the step of a subquery that gives none, such as `x[1h:]`. Positive.
    pub subquery_step_ms: i64,
    /// `experimental functions`: accept the functions and aggregations that Prometheus calls experimental.
    pub experimental_functions: bool,
    /// `binary fill modifiers`: accept `fill`, `fill_left` and `fill_right`, which give a value to a series that has no
    /// match on the other side of a binary operation.
    pub binary_fill_modifiers: bool,
    /// `extended range selectors`: accept `anchored` and `smoothed`, which also use the samples next to a range.
    pub extended_range_selectors: bool,
    /// `start timestamps`: use the time at which a counter started. The Agent does not have it, so this changes only
    /// `start_timestamp()`, which returns 0 instead of nothing.
    pub start_timestamps: bool,
    /// `delayed metric name removal`: remove metric names at the end of the query, not in each function and operator.
    pub delayed_name_removal: bool,
    /// `pin window pages`: keep all pages of a range in memory that a query reads again, for speed. Without it, they come
    /// from the page cache or from the disk again.
    pub pin_window_pages: bool,
}

/// One HTTP request, not decoded.
#[repr(C)]
pub struct Request {
    /// What the path asks for. C has already matched the path.
    pub endpoint: Endpoint,
    pub method: Method,
    /// The path and the query string, as the client sent them.
    pub url: Bytes,
    /// The `Content-Type` header, empty when there is none. Only a form has parameters in its body.
    pub content_type: Bytes,
    /// The body, empty when there is none.
    pub body: Bytes,
    pub settings: Settings,
    /// The machine GUID of the only host to read, empty for all hosts.
    pub host: Bytes,
    /// The number of configured storage tiers. The parameter `tier` must be less.
    pub tiers: u32,
    /// The time that the client still allows: 0 when it is over, the largest value for no limit.
    pub timeout_us: u64,
    /// Set by another thread to end the request early. Both languages access it atomically.
    pub stop: *const bool,
}

/// Takes the body of the HTTP response, which is always JSON.
#[repr(C)]
pub struct Response {
    /// Given to `write`.
    pub context: *mut c_void,
    /// Takes a copy of the complete body. The last thing that a request calls, at most once. Returns false when it
    /// cannot. When the work takes long, it asks `poll` whether to go on, and returns false when that says no.
    ///
    /// It returns normally: no exceptions, no `longjmp`.
    pub write:
        unsafe extern "C" fn(context: *mut c_void, text: Bytes, poll: *const Poll<'_>) -> bool,
}

/// Answers one request of the Prometheus HTTP API and returns the HTTP status code.
///
/// The code is also right when there is no body, because `Response::write` returned false or was not called: 499 when the
/// request was stopped, 503 when its time was over, else 500.
///
/// # Safety
/// - The arguments must follow the rules of this file.
/// - The hosts and the storage engine are initialised, and neither is torn down before the call returns.
/// - The caller holds no lock of the Agent, and may wait for the lock of the hosts and for SQLite. The event loop of the
///   ACLK and the metadata thread may not.
#[unsafe(no_mangle)]
pub unsafe extern "C" fn netdata_promql_respond(
    request: *const Request,
    response: *const Response,
) -> u32 {
    // SAFETY: the caller follows the rules above.
    unsafe { crate::entry::respond(&*request, &*response) }
}
