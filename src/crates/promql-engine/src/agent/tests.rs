// SPDX-License-Identifier: GPL-3.0-or-later
use super::{
    interface::{self as c, netdata_promql_respond},
    reader::Reader,
    *,
};
use crate::http::Store;
use std::{
    cell::{Cell, RefCell},
    ffi::c_void,
    sync::atomic::{AtomicBool, Ordering},
};

/// Two series, `m{i="0"}` and `m{i="1"}`, with the values 1 to 20 at the seconds of the same number.
#[derive(Default)]
struct Agent {
    /// The functions called, in order.
    calls: RefCell<Vec<&'static str>>,
    /// The handles that are open, by the function that opened them.
    open: RefCell<Vec<(&'static str, *mut c_void)>>,
    /// What is wrong with the calls. A panic cannot leave a C function.
    broken: RefCell<Vec<String>>,
    /// The function that gives another status than `OK`.
    fail: Option<(&'static str, c::Status)>,
    /// The function during which another thread stops the request.
    stop_in: Option<&'static str>,
    stop: AtomicBool,
    read: RefCell<Vec<(c::Bounds, u64, i32, [bool; 3])>>,
    plans: RefCell<Vec<(i64, i64, bool, bool)>>,
    matchers: RefCell<Vec<(c::MatchKind, Vec<u8>, Vec<u8>)>>,
    body: RefCell<Vec<u8>>,
    refuses_the_body: Cell<bool>,
    /// The time for the last body.
    delivery_us: Cell<u64>,
}

struct Selection<'a> {
    agent: &'a Agent,
    next: Cell<usize>,
}

struct Series<'a> {
    agent: &'a Agent,
    labels: [c::Label; 2],
}

struct Cursor<'a> {
    agent: &'a Agent,
    end_ms: i64,
    next_ms: Cell<i64>,
    window_ms: Cell<i64>,
}

fn label(name: &'static str, value: &'static str) -> c::Label {
    c::Label {
        name: c::Bytes::of(name.as_bytes()),
        value: c::Bytes::of(value.as_bytes()),
    }
}

impl Agent {
    fn call(&self, name: &'static str) -> c::Status {
        self.calls.borrow_mut().push(name);
        if self.stop_in == Some(name) {
            self.stop.store(true, Ordering::Relaxed);
        }
        match self.fail {
            Some((failing, status)) if failing == name => status,
            _ => c::Status::Ok,
        }
    }

    fn opened<T>(&self, name: &'static str, value: T) -> *mut c_void {
        let handle = Box::into_raw(Box::new(value)).cast();
        self.open.borrow_mut().push((name, handle));
        handle
    }

    fn closed(&self, name: &'static str, handle: *mut c_void) {
        let mut open = self.open.borrow_mut();
        match open.iter().position(|entry| *entry == (name, handle)) {
            Some(index) => {
                open.remove(index);
            }
            None => self.broken.borrow_mut().push(format!("{name}: not open")),
        }
    }

    fn table(&self) -> c::Reader {
        c::Reader {
            context: std::ptr::from_ref(self).cast_mut().cast(),
            open,
            close,
            tier_plan,
            selection_open,
            selection_close,
            selection_next,
            series_close,
            cursor_open,
            cursor_close,
            cursor_next,
            cursor_release,
            cursor_window,
            cursor_window_next,
            describe,
            failure,
            usage,
        }
    }

    fn request<'a>(&'a self, url: &'a str) -> c::Request {
        c::Request {
            endpoint: if url.starts_with("/api/v1/query_range") {
                c::Endpoint::QueryRange
            } else if url.starts_with("/api/v1/query") {
                c::Endpoint::Query
            } else if url.starts_with("/api/v1/series") {
                c::Endpoint::Series
            } else if url.starts_with("/api/v1/metadata") {
                c::Endpoint::Metadata
            } else {
                c::Endpoint::Labels
            },
            method: c::Method::Get,
            url: c::Bytes::of(url.as_bytes()),
            content_type: c::Bytes::of(b""),
            body: c::Bytes {
                data: std::ptr::null(),
                len: 0,
            },
            settings: c::Settings {
                lookback_ms: 300_000,
                subquery_step_ms: 60_000,
                experimental_functions: false,
                binary_fill_modifiers: false,
                extended_range_selectors: false,
                start_timestamps: false,
                delayed_name_removal: false,
            },
            tiers: 3,
            timeout_us: u64::MAX,
            stop: self.stop.as_ptr(),
        }
    }

    fn respond(&self, request: &c::Request) -> (u32, String) {
        let response = c::Response {
            context: std::ptr::from_ref(self).cast_mut().cast(),
            write,
        };
        let code = unsafe { netdata_promql_respond(request, &self.table(), &response) };
        assert_eq!(*self.broken.borrow(), [""; 0]);
        assert_eq!(*self.open.borrow(), []);
        (code, String::from_utf8(self.body.take()).unwrap())
    }

    fn get(&self, url: &str) -> (u32, String) {
        self.respond(&self.request(url))
    }
}

unsafe fn agent<'a>(context: *mut c_void) -> &'a Agent {
    unsafe { &*context.cast::<Agent>() }
}

unsafe extern "C" fn open(context: *mut c_void, read: *const c::Read) -> c::Status {
    let (agent, read) = unsafe { (agent(context), &*read) };
    agent.read.borrow_mut().push((
        read.bounds,
        read.timeout_us,
        read.tier,
        [read.absolute, read.names_only, read.count_selection],
    ));
    let status = agent.call("open");
    if status == c::Status::Ok {
        agent.open.borrow_mut().push(("open", context));
    }
    status
}

unsafe extern "C" fn close(context: *mut c_void) {
    let agent = unsafe { agent(context) };
    agent.call("close");
    if agent.open.borrow().len() != 1 {
        agent.broken.borrow_mut().push("close: not last".into());
    }
    agent.closed("open", context);
}

unsafe extern "C" fn tier_plan(context: *mut c_void, plan: *const c::TierPlan) {
    let (agent, plan) = unsafe { (agent(context), &*plan) };
    agent.call("tier_plan");
    agent.plans.borrow_mut().push((
        plan.coarsest_ms,
        plan.last_evaluation_ms,
        plan.counter,
        plan.average,
    ));
}

unsafe extern "C" fn selection_open(
    context: *mut c_void,
    matchers: *const c::Matcher,
    count: usize,
    selection: *mut *mut c_void,
) -> c::Status {
    let agent = unsafe { agent(context) };
    for index in 0..count {
        let matcher = unsafe { *matchers.add(index) };
        agent.matchers.borrow_mut().push(unsafe {
            (
                matcher.kind,
                matcher.name.get().to_vec(),
                matcher.value.get().to_vec(),
            )
        });
    }
    let status = agent.call("selection_open");
    if status == c::Status::Ok {
        let next = Cell::new(0);
        unsafe { selection.write(agent.opened("selection", Selection { agent, next })) };
    }
    status
}

unsafe extern "C" fn selection_close(selection: *mut c_void) {
    let value = unsafe { Box::from_raw(selection.cast::<Selection<'_>>()) };
    value.agent.closed("selection", selection);
}

unsafe extern "C" fn selection_next(selection: *mut c_void, series: *mut c::Series) -> c::Status {
    let selection = unsafe { &*selection.cast::<Selection<'_>>() };
    let status = selection.agent.call("selection_next");
    if status != c::Status::Ok {
        return status;
    }
    let instance = match selection.next.replace(selection.next.get() + 1) {
        0 => "0",
        1 => "1",
        _ => return c::Status::End,
    };
    let handle = selection.agent.opened(
        "series",
        Series {
            agent: selection.agent,
            labels: [label("__name__", "m"), label("i", instance)],
        },
    );
    let labels = unsafe { &(*handle.cast::<Series<'_>>()).labels };
    unsafe {
        series.write(c::Series {
            handle,
            labels: labels.as_ptr(),
            label_count: labels.len(),
        })
    };
    c::Status::Ok
}

unsafe extern "C" fn series_close(series: *mut c_void) {
    let value = unsafe { Box::from_raw(series.cast::<Series<'_>>()) };
    value.agent.closed("series", series);
}

unsafe extern "C" fn cursor_open(
    series: *mut c_void,
    bounds: c::Bounds,
    cursor: *mut *mut c_void,
) -> c::Status {
    let agent = unsafe { (*series.cast::<Series<'_>>()).agent };
    let status = agent.call("cursor_open");
    if status == c::Status::Ok {
        let first_ms = (bounds.start_ms.max(1000) + 999) / 1000 * 1000;
        let value = Cursor {
            agent,
            end_ms: bounds.end_ms.min(20_000),
            next_ms: Cell::new(first_ms),
            window_ms: Cell::new(first_ms),
        };
        unsafe { cursor.write(agent.opened("cursor", value)) };
    }
    status
}

unsafe extern "C" fn cursor_close(cursor: *mut c_void) {
    let value = unsafe { Box::from_raw(cursor.cast::<Cursor<'_>>()) };
    value.agent.closed("cursor", cursor);
}

fn read(position: &Cell<i64>, sample: *mut c::Sample) -> c::Status {
    let time_ms = position.get();
    position.set(time_ms + 1000);
    let value_bits = (time_ms as f64 / 1000.0).to_bits();
    unsafe {
        sample.write(c::Sample {
            time_ms,
            value_bits,
        })
    };
    c::Status::Ok
}

unsafe extern "C" fn cursor_next(
    cursor: *mut c_void,
    until_ms: i64,
    _: *mut i64,
    sample: *mut c::Sample,
) -> c::Status {
    let cursor = unsafe { &*cursor.cast::<Cursor<'_>>() };
    match cursor.agent.call("cursor_next") {
        c::Status::Ok if cursor.next_ms.get() > cursor.end_ms => c::Status::End,
        c::Status::Ok if cursor.next_ms.get() > until_ms => c::Status::BeforeNext,
        c::Status::Ok => read(&cursor.next_ms, sample),
        status => status,
    }
}

unsafe extern "C" fn cursor_release(cursor: *mut c_void, from_ms: i64) -> c::Status {
    let cursor = unsafe { &*cursor.cast::<Cursor<'_>>() };
    let from_ms = (from_ms + 999).div_euclid(1000) * 1000;
    cursor.next_ms.set(cursor.next_ms.get().max(from_ms));
    cursor.agent.call("cursor_release")
}

unsafe extern "C" fn cursor_window(cursor: *mut c_void, first_ms: i64) -> c::Status {
    let cursor = unsafe { &*cursor.cast::<Cursor<'_>>() };
    cursor
        .window_ms
        .set((first_ms.max(1000) + 999) / 1000 * 1000);
    cursor.agent.call("cursor_window")
}

unsafe extern "C" fn cursor_window_next(
    cursor: *mut c_void,
    until_ms: i64,
    sample: *mut c::Sample,
) -> c::Status {
    let cursor = unsafe { &*cursor.cast::<Cursor<'_>>() };
    match cursor.agent.call("cursor_window_next") {
        c::Status::Ok if cursor.window_ms.get() > until_ms.min(cursor.next_ms.get() - 1000) => {
            c::Status::End
        }
        c::Status::Ok => read(&cursor.window_ms, sample),
        status => status,
    }
}

unsafe extern "C" fn describe(
    context: *mut c_void,
    metric: c::Bytes,
    describe: c::Describe,
    data: *mut c_void,
) -> c::Status {
    let agent = unsafe { agent(context) };
    let metric = unsafe { metric.get() };
    for name in ["a", "b"] {
        let description = c::Description {
            name: c::Bytes::of(name.as_bytes()),
            kind: c::Bytes::of(b"gauge"),
            help: c::Bytes::of(b"h"),
            unit: c::Bytes::of(b""),
        };
        agent.calls.borrow_mut().push("description");
        if (metric.is_empty() || metric == name.as_bytes())
            && unsafe { !describe(data, &description) }
        {
            return c::Status::Ok;
        }
    }
    agent.call("describe")
}

unsafe extern "C" fn failure(_: *mut c_void) -> c::Bytes {
    c::Bytes::of(b"the disk is gone")
}

unsafe extern "C" fn usage(_: *mut c_void) -> *const c::Usage {
    static USAGE: c::Usage = c::Usage {
        pages: [7, 0, 0, 0, 0],
        points: [70, 0, 0, 0, 0],
        reconstruction_points: 0,
        overflowed: false,
        selection: c::SelectionUsage {
            contexts_visited: 9,
            contexts_admitted: 0,
            contexts_selected: 0,
            instances_visited: 0,
            instances_selected: 0,
            metrics_visited: 0,
            metrics_selected: 0,
            aliases_emitted: 0,
            cursors_opened: 0,
            readers_opened: 0,
            cache_lookups: 0,
            acquired_pages: 0,
            replay_points: 0,
            codec_prefix: 0,
            counter_prefix: 0,
        },
    };
    &USAGE
}

unsafe extern "C" fn write(context: *mut c_void, text: c::Bytes, timeout_us: u64) -> bool {
    let agent = unsafe { agent(context) };
    agent.delivery_us.set(timeout_us);
    if !agent.body.borrow().is_empty() {
        agent.broken.borrow_mut().push("a second body".into());
    }
    if !agent.open.borrow().is_empty() {
        agent
            .broken
            .borrow_mut()
            .push("the body before the last close".into());
    }
    agent
        .body
        .borrow_mut()
        .extend_from_slice(unsafe { text.get() });
    !agent.refuses_the_body.get()
}

/// Reads through every function of a cursor.
const WINDOWS: &str =
    "/api/v1/query_range?query=quantile_over_time(0.5,m[4s])&start=6&end=18&step=2";

const SERIES: &str = "/api/v1/series?match[]=m";

/// Every function that can fail, and a request that calls it.
const FALLIBLE: [(&str, &str); 12] = [
    ("open", WINDOWS),
    ("selection_open", WINDOWS),
    ("selection_next", WINDOWS),
    ("cursor_open", WINDOWS),
    ("cursor_next", WINDOWS),
    ("cursor_release", WINDOWS),
    ("cursor_window", WINDOWS),
    ("cursor_window_next", WINDOWS),
    ("open", SERIES),
    ("selection_open", SERIES),
    ("selection_next", SERIES),
    ("describe", "/api/v1/metadata"),
];

#[test]
fn a_query_reads_the_samples_of_the_agent() {
    let agent = Agent::default();
    assert_eq!(
        agent.get("/api/v1/query?query=m%2B1&time=5"),
        (
            200,
            r#"{"status":"success","data":{"resultType":"vector","result":[{"metric":{"i":"0"},"value":[5,"6"]},{"metric":{"i":"1"},"value":[5,"6"]}]}}"#
                .into()
        )
    );
    assert_eq!(
        agent.get("/api/v1/series?match[]=m{i=\"1\"}"),
        (
            200,
            r#"{"status":"success","data":[{"__name__":"m","i":"1"}]}"#.into()
        )
    );
    assert_eq!(
        agent.get("/api/v1/metadata?metric=b"),
        (
            200,
            r#"{"status":"success","data":{"b":[{"type":"gauge","help":"h","unit":""}]}}"#.into()
        )
    );
}

#[test]
fn every_status_of_every_function_ends_the_request() {
    let calls = Agent::default();
    assert_eq!(calls.get(WINDOWS).0, 200);
    for (function, url) in FALLIBLE {
        for (status, code, kind, text) in [
            (c::Status::Cancelled, 499, "canceled", "query cancelled"),
            (
                c::Status::Deadline,
                503,
                "timeout",
                "query deadline exceeded",
            ),
            (c::Status::Failed, 500, "internal", "the disk is gone"),
        ] {
            // Prometheus calls a failed selection an error of the query.
            let (code, kind, text) = if status == c::Status::Failed
                && url == WINDOWS
                && function.starts_with("selection")
            {
                (422, "execution", "expanding series: the disk is gone")
            } else {
                (code, kind, text)
            };
            let agent = Agent {
                fail: Some((function, status)),
                ..Agent::default()
            };
            assert_eq!(
                agent.get(url),
                (
                    code,
                    format!(r#"{{"status":"error","errorType":"{kind}","error":"{text}"}}"#)
                ),
                "{function}"
            );
            assert!(agent.calls.borrow().contains(&function), "{function}");
        }
        // A status that only the functions of a cursor's points have.
        if !["cursor_next", "cursor_window_next"].contains(&function) {
            let agent = Agent {
                fail: Some((function, c::Status::BeforeNext)),
                ..Agent::default()
            };
            assert_eq!(agent.get(url).0, 422, "{function}");
        }
    }
}

#[test]
fn a_failed_read_wins_over_a_stop_at_the_same_time() {
    for (function, url) in FALLIBLE {
        let agent = Agent {
            fail: Some((function, c::Status::Failed)),
            stop_in: Some(function),
            ..Agent::default()
        };
        let (_, body) = agent.get(url);
        // A query looks at the control before it takes the result of a selection.
        let text = if (function, url) == ("selection_open", WINDOWS) {
            "query cancelled"
        } else {
            "the disk is gone"
        };
        assert!(body.contains(text), "{function}, {url}: {body}");
    }
}

#[test]
fn the_flag_and_the_time_of_the_agent_stop_a_request() {
    for (function, url) in FALLIBLE {
        let agent = Agent {
            stop_in: Some(function),
            ..Agent::default()
        };
        assert_eq!(agent.get(url).0, 499, "{function}");
    }
    // The time is over before anything else is wrong.
    let agent = Agent::default();
    for url in [WINDOWS, "/api/v1/query?time=5", "/api/v1/series"] {
        let mut request = agent.request(url);
        request.timeout_us = 0;
        assert_eq!(agent.respond(&request).0, 503, "{url}");
    }
}

#[test]
fn the_reader_learns_what_the_request_needs() {
    let agent = Agent::default();
    let mut request = agent.request(
        "/api/v1/query_range?query=rate(m{i!=\"x\",i=~\".%2B\",i!~\"y\"}[10s])&start=10&end=20&step=5",
    );
    request.timeout_us = 60_000_000;
    assert_eq!(agent.respond(&request).0, 200);
    let (bounds, timeout_us, tier, flags) = agent.read.borrow()[0];
    // The window is open at its start.
    assert_eq!((bounds.start_ms, bounds.end_ms), (1, 20_000));
    assert!((1..=60_000_000).contains(&timeout_us), "{timeout_us}");
    assert_eq!((tier, flags), (-1, [false; 3]));
    let plans = agent.plans.take();
    assert_eq!(plans.len(), 1);
    assert_eq!((plans[0].1, plans[0].2), (20_000, true));
    let kind = |kind, name: &str, value: &str| (kind, name.into(), value.into());
    let mut matchers = agent.matchers.take();
    matchers.sort_by_key(|(kind, ..)| *kind as u32);
    assert_eq!(
        matchers,
        [
            kind(c::MatchKind::Equal, "__name__", "m"),
            kind(c::MatchKind::NotEqual, "i", "x"),
            kind(c::MatchKind::Regex, "i", ".+"),
            kind(c::MatchKind::NotRegex, "i", "y"),
        ]
    );

    // A forced tier needs no plan, and an instant query has none.
    agent.get(
        "/api/v1/query_range?query=m&start=10&end=20&step=5&tier=2&options=absolute&stats=all",
    );
    agent.get("/api/v1/query?query=m&time=5");
    agent.get("/api/v1/labels");
    assert_eq!(*agent.plans.borrow(), []);
    let read = agent.read.borrow();
    assert_eq!((read[1].2, read[1].3), (2, [true, false, true]));
    assert_eq!((read[2].2, read[2].3), (-1, [false; 3]));
    // A query without a limit gets the one of Prometheus, the others none.
    assert!((1..=120_000_000).contains(&read[2].1), "{}", read[2].1);
    assert_eq!(read[3].1, u64::MAX);
}

#[test]
fn the_statistics_show_the_figures_of_the_agent() {
    let (code, body) = Agent::default().get("/api/v1/query?query=m&time=5&stats=all");
    assert_eq!(code, 200);
    for part in [
        r#""resultSortTime":0,"#,
        // One sample of each series.
        r#""samplesRead":2,"providerCalls":"#,
        r#","samplesFetched":10,"#,
        r#""tiers":[{"pageEncounters":7,"points":70},"#,
        r#""contextsVisited":9,"#,
    ] {
        assert!(body.contains(part), "{body}");
    }
}

#[test]
fn the_body_gets_the_time_that_is_left() {
    let agent = Agent::default();
    let time_for = |url, timeout_us| {
        let mut request = agent.request(url);
        request.timeout_us = timeout_us;
        let code = agent.respond(&request).0;
        (code, agent.delivery_us.get())
    };
    let (query, labels) = ("/api/v1/query?query=m&time=5", "/api/v1/labels");
    let (code, left) = time_for(query, 60_000_000);
    assert!(code == 200 && (1..=60_000_000).contains(&left), "{left}");
    // The default of a query, and its own limit.
    let (code, left) = time_for(query, u64::MAX);
    assert!(code == 200 && (60_000_000..=120_000_000).contains(&left));
    let (code, left) = time_for("/api/v1/query?query=m&time=5&timeout=5s", u64::MAX);
    assert!(code == 200 && (1..=5_000_000).contains(&left), "{left}");
    assert_eq!(time_for(labels, u64::MAX), (200, u64::MAX));
    // An error is delivered also when the time is over.
    assert_eq!(time_for(query, 0), (503, u64::MAX));
}

#[test]
fn a_body_that_fails_gives_zero() {
    let agent = Agent::default();
    agent.refuses_the_body.set(true);
    assert_eq!(agent.get("/api/v1/query?query=m&time=5").0, 0);
}

#[test]
fn a_panic_stays_inside() {
    struct Again(u32);

    impl Drop for Again {
        fn drop(&mut self) {
            if self.0 > 0 {
                std::panic::panic_any(Again(self.0 - 1));
            }
        }
    }

    assert_eq!(contain(|| 200), 200);
    assert_eq!(contain(|| panic!("text")), 0);
    assert_eq!(contain(|| std::panic::panic_any(Again(3))), 0);
}

#[test]
fn a_panic_does_not_cross_the_c_frames_of_a_description() {
    let agent = Agent::default();
    let table = agent.table();
    let result = catch_unwind(AssertUnwindSafe(|| {
        Reader(&table).describe(b"", &Control::default(), &mut |_| panic!("text"))
    }));
    assert_eq!(result.err().unwrap().downcast_ref::<&str>(), Some(&"text"));
    assert_eq!(*agent.open.borrow(), []);
    // The second description was not asked for.
    assert_eq!(*agent.calls.borrow(), ["open", "description", "close"]);
}
