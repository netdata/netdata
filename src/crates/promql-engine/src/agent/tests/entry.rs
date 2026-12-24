// SPDX-License-Identifier: GPL-3.0-or-later
//! The call that the Agent makes, with a fake Agent.
use super::query::StoredMetric;
use crate::agent::{
    contain,
    interface::{Bytes, Endpoint, Method, Request, Response, Settings, netdata_promql_respond},
};
use netdata_agent::{Poll, fake::Fake};
use std::{
    cell::RefCell,
    ffi::c_void,
    sync::atomic::{AtomicBool, Ordering},
    time::{Duration, Instant},
};

const QUERY: &str = "/api/v1/query?query=sum(m)&time=5";
const LABELS: &str = "/api/v1/labels";

/// Gets the check whether the work goes on, and says whether the body is taken.
type Take<'a> = Box<dyn Fn(&Caller<'_>, &dyn Fn() -> bool) -> bool + 'a>;

/// The side of C: one request, and what happens to its body.
struct Caller<'a> {
    host: &'a str,
    timeout_us: u64,
    pin_window_pages: bool,
    stop: AtomicBool,
    take: Take<'a>,
    bodies: RefCell<Vec<String>>,
}

impl Default for Caller<'_> {
    fn default() -> Self {
        Self {
            host: "",
            timeout_us: u64::MAX,
            pin_window_pages: false,
            stop: AtomicBool::new(false),
            take: Box::new(|_, _| true),
            bodies: RefCell::default(),
        }
    }
}

impl Caller<'_> {
    /// The code, and the body that was offered.
    fn get(&self, url: &str) -> (u32, String) {
        let request = Request {
            endpoint: if url.starts_with(LABELS) {
                Endpoint::Labels
            } else {
                Endpoint::Query
            },
            method: Method::Get,
            url: Bytes::of(url.as_bytes()),
            content_type: Bytes::of(b""),
            body: Bytes {
                data: std::ptr::null(),
                len: 0,
            },
            settings: Settings {
                lookback_ms: 300_000,
                subquery_step_ms: 60_000,
                experimental_functions: false,
                binary_fill_modifiers: false,
                extended_range_selectors: false,
                start_timestamps: false,
                delayed_name_removal: false,
                pin_window_pages: self.pin_window_pages,
            },
            host: Bytes::of(self.host.as_bytes()),
            tiers: 3,
            timeout_us: self.timeout_us,
            stop: self.stop.as_ptr(),
        };
        let response = Response {
            context: std::ptr::from_ref(self).cast_mut().cast(),
            write,
        };
        // SAFETY: all pointers are valid for the call, and the functions of the Agent are those of the fake.
        let code = unsafe { netdata_promql_respond(&request, &response) };
        let mut bodies = self.bodies.take();
        assert_eq!(bodies.len(), 1, "{bodies:?}");
        (code, bodies.remove(0))
    }
}

unsafe extern "C" fn write(context: *mut c_void, text: Bytes, poll: *const Poll<'_>) -> bool {
    // SAFETY: `get` gives itself, and the text and the poll are valid for this call.
    let (caller, text, poll) = unsafe { (&*context.cast::<Caller<'_>>(), text.get(), &*poll) };
    let text = String::from_utf8_lossy(text).into_owned();
    caller.bodies.borrow_mut().push(text);
    // SAFETY: the context is that of this poll.
    (caller.take)(caller, &|| unsafe { (poll.go_on)(poll.context) })
}

fn agent() -> Fake {
    let fake = Fake::start();
    for host in ["guid-1", "guid-2"] {
        let chart = fake.host(host).context("m").instance("i");
        chart.stored_metric("d");
    }
    fake
}

fn sum(value: u32) -> (u32, String) {
    let data =
        format!(r#"{{"resultType":"vector","result":[{{"metric":{{}},"value":[5,"{value}"]}}]}}"#);
    (200, format!(r#"{{"status":"success","data":{data}}}"#))
}

fn error(code: u32, kind: &str, text: &str) -> (u32, String) {
    let body = format!(r#"{{"status":"error","errorType":"{kind}","error":"{text}"}}"#);
    (code, body)
}

#[test]
fn a_request_reads_all_hosts_or_the_one_that_it_names() {
    let _fake = agent();
    for (host, value) in [("", 10), ("guid-2", 5)] {
        let caller = Caller {
            host,
            ..Caller::default()
        };
        assert_eq!(caller.get(QUERY), sum(value), "{host}");
    }
}

#[test]
fn the_setting_says_which_pages_a_window_keeps() {
    for pin_window_pages in [false, true] {
        let fake = agent();
        let caller = Caller {
            pin_window_pages,
            ..Caller::default()
        };
        let url = "/api/v1/query?query=quantile_over_time(0.5,m[3s])&time=5";
        assert_eq!(caller.get(url).0, 200);
        // Only a cursor that keeps the ends of its window has to say where they are.
        let says_ends = fake.calls("nd_agent_series_cursor_ends") > 0;
        assert_eq!(says_ends, !pin_window_pages);
    }
}

#[test]
fn the_flag_and_the_time_of_the_request_end_it() {
    let _fake = agent();
    for url in [QUERY, LABELS] {
        // The error is delivered all the same when only the time is over.
        let late = Caller {
            timeout_us: 0,
            take: Box::new(|_, go_on| go_on()),
            ..Caller::default()
        };
        let expected = error(503, "timeout", "query deadline exceeded");
        assert_eq!(late.get(url), expected, "{url}");

        let stopped = Caller::default();
        stopped.stop.store(true, Ordering::Relaxed);
        let expected = error(499, "canceled", "query cancelled");
        assert_eq!(stopped.get(url), expected, "{url}");
    }
}

#[test]
fn the_code_says_why_there_is_no_body() {
    let _fake = agent();
    let no_memory = Caller {
        take: Box::new(|_, go_on| {
            assert!(go_on());
            false
        }),
        ..Caller::default()
    };
    assert_eq!(no_memory.get(QUERY).0, 500);

    let stopped = Caller {
        take: Box::new(|caller, go_on| {
            caller.stop.store(true, Ordering::Relaxed);
            go_on()
        }),
        ..Caller::default()
    };
    assert_eq!(stopped.get(QUERY).0, 499);

    // The body has the time that is left of the query.
    let slow = Caller {
        take: Box::new(|_, go_on| {
            let begun = Instant::now();
            while go_on() {
                assert!(begun.elapsed() < Duration::from_secs(60), "no time limit");
                std::thread::sleep(Duration::from_millis(1));
            }
            false
        }),
        timeout_us: 500_000,
        ..Caller::default()
    };
    assert_eq!((slow.get(QUERY)), (503, sum(10).1));
}

/// A body can take long, and what is still open would stay in memory.
#[test]
fn nothing_of_the_agent_is_open_when_the_body_is_made() {
    let fake = agent();
    let caller = Caller {
        take: Box::new(|_, _| fake.host("guid-1").remove() && fake.host("guid-2").remove()),
        ..Caller::default()
    };
    assert_eq!(caller.get(QUERY), sum(10));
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

    assert_eq!(contain(|| 200), Some(200));
    assert_eq!(contain(|| -> u32 { panic!("text") }), None);
    assert_eq!(contain(|| -> u32 { std::panic::panic_any(Again(3)) }), None);
}
