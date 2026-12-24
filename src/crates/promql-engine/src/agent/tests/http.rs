// SPDX-License-Identifier: GPL-3.0-or-later
//! Complete requests over the data of a fake Agent.
use super::{
    query::StoredMetric,
    request::{TestRequest, request},
};
use crate::{
    agent::interface::{Endpoint, Method, Settings},
    http,
};
use netdata_agent::{
    ReadCause, ReadError,
    fake::{Fake, HostState, LabelState},
};
use std::sync::atomic::Ordering;

fn agent() -> Fake {
    let fake = Fake::start();
    let context = fake.host("guid").set_name("box").context("system.cpu");
    for id in ["cpu0", "cpu1"] {
        let chart = context.instance(id).set_labels(&[("core", id)]);
        chart.set_title("CPU").stored_metric("user");
        chart.stored_metric("system");
    }
    fake
}

fn get(request: &TestRequest<'_>, url: &str) -> (u32, String) {
    let paths = [
        ("/api/v1/query_range?", Endpoint::QueryRange),
        ("/api/v1/query?", Endpoint::Query),
        ("/api/v1/series?", Endpoint::Series),
        ("/api/v1/labels?", Endpoint::Labels),
        ("/api/v1/label/", Endpoint::LabelValues),
        ("/api/v1/metadata?", Endpoint::Metadata),
    ];
    let path = paths.into_iter().find(|(path, _)| url.starts_with(path));
    let http = http::Request {
        endpoint: path.unwrap().1,
        method: Method::Get,
        url: url.as_bytes(),
        content_type: b"",
        body: b"",
        settings: Settings {
            lookback_ms: 300_000,
            subquery_step_ms: 60_000,
            experimental_functions: false,
            binary_fill_modifiers: false,
            extended_range_selectors: true,
            start_timestamps: false,
            delayed_name_removal: false,
            pin_window_pages: false,
        },
        tiers: 3,
    };
    let answer = http::respond(&http, &request.store, &request.control());
    (answer.code, String::from_utf8(answer.text).unwrap())
}

fn ask(fake: &Fake, url: &str) -> (u32, String) {
    request(fake, "", |request| get(request, url))
}

const QUERY: &str = "/api/v1/query?query=sum(avg_over_time(system_cpu[5s]))&time=10";

#[test]
fn a_query_reads_the_samples_of_the_agent() {
    let fake = agent();
    let result = |value| {
        let data = format!(r#""data":{{"resultType":"vector","result":[{value}]}}"#);
        (200, format!(r#"{{"status":"success",{data}}}"#))
    };
    assert_eq!(
        ask(&fake, QUERY),
        result(r#"{"metric":{},"value":[10,"32"]}"#)
    );
    let url = "/api/v1/query?query=sum(quantile_over_time(0.5,system_cpu[4s]))&time=10";
    assert_eq!(
        ask(&fake, url),
        result(r#"{"metric":{},"value":[10,"34"]}"#)
    );
    let url = "/api/v1/query?query=count(system_cpu-system_cpu==0)&time=10";
    assert_eq!(ask(&fake, url), result(r#"{"metric":{},"value":[10,"4"]}"#));
}

/// The value of a sample is its second. The extended selectors ask a cursor first up to the end of the query, and then only
/// up to each step.
#[test]
fn a_range_query_reads_the_samples_of_the_agent() {
    let fake = agent();
    let time = ["5", "9", "13", "17"];
    for (query, values) in [
        ("system_cpu", time),
        ("system_cpu%20smoothed", time),
        ("rate(system_cpu[3s])", ["1"; 4]),
        ("rate(system_cpu[3s]%20anchored)", ["1"; 4]),
        ("increase(system_cpu[3s]%20smoothed)", ["3"; 4]),
        ("changes(system_cpu[4s]%20anchored)", ["4"; 4]),
        ("sum(rate(system_cpu[3s]%20anchored))", ["4"; 4]),
    ] {
        let url = format!("/api/v1/query_range?query={query}&start=5&end=17&step=4");
        let (code, text) = ask(&fake, &url);
        let points =
            std::iter::zip(time, values).map(|(time, value)| format!(r#"[{time},"{value}"]"#));
        let values = format!(r#""values":[{}]"#, points.collect::<Vec<_>>().join(","));
        let series = if query.starts_with("sum") { 1 } else { 4 };
        assert_eq!(code, 200, "{query}: {text}");
        assert_eq!(text.matches(&values).count(), series, "{query}: {text}");
        assert_eq!(text.matches("values").count(), series, "{query}: {text}");
    }
}

#[test]
fn the_other_endpoints_answer_from_the_agent() {
    let fake = agent();
    for (url, data) in [
        (
            "/api/v1/label/__name__/values?",
            r#"["system.cpu","system_cpu"]"#,
        ),
        (
            "/api/v1/label/core/values?match[]=system_cpu",
            r#"["cpu0","cpu1"]"#,
        ),
        ("/api/v1/series?match[]={core=\"none\"}", "[]"),
        (
            "/api/v1/metadata?metric=system_cpu",
            r#"{"system_cpu":[{"type":"gauge","help":"CPU","unit":""}]}"#,
        ),
        // The empty units are no label.
        (
            "/api/v1/labels?match[]=system_cpu",
            r#"["__name__","core","netdata_chart_id","netdata_chart_name","netdata_context","netdata_dimension_id","netdata_dimension_name","netdata_host_id","netdata_host_name"]"#,
        ),
    ] {
        let expected = format!(r#"{{"status":"success","data":{data}}}"#);
        assert_eq!(ask(&fake, url), (200, expected), "{url}");
    }
}

#[test]
fn a_label_that_changes_between_two_selectors_loses_no_series() {
    let fake = agent();
    let chart = fake.host("guid").context("system.cpu").instance("cpu0");
    // The first call of the second selector.
    fake.before("nd_agent_host_entry_next", 3, move || {
        chart.set_labels(&[("core", "other")]);
    });
    let selector = "system_cpu{core=\"cpu0\"}";
    let url = format!("/api/v1/query?query=count({selector}-{selector})&time=10");
    let (code, body) = ask(&fake, &url);
    assert_eq!(code, 200);
    assert!(body.contains(r#""value":[10,"2"]"#), "{body}");
    assert!(fake.calls("nd_agent_host_entry_next") >= 4);
}

#[test]
fn a_chart_that_moves_during_the_search_counts_once() {
    let selector = "{netdata_chart_id=\"i\"}";
    for (query, value) in [
        (selector.to_string(), "10"),
        (format!("sum({selector})"), "10"),
        (format!("count({selector})"), "1"),
        (format!("sum(rate({selector}[5s]))"), "1"),
    ] {
        let fake = Fake::start();
        let host = fake.host("guid");
        let old = host.context("a").instance("i").metric("d");
        let samples: Vec<_> = (1..=20)
            .map(|second| (second, Some(f64::from(second as i32))))
            .collect();
        old.set_uuid(Some([7; 16])).set_samples(&samples);
        let new = host.context("b");
        let moves = move || {
            old.set_uuid(None);
            new.instance("i").metric("d").set_uuid(Some([7; 16]));
        };
        // After the search found the dimension in the old context.
        fake.before("nd_agent_metric_next", 2, moves);
        for _ in 0..2 {
            let (code, text) = ask(&fake, &format!("/api/v1/query?time=10&query={query}"));
            assert_eq!(code, 200, "{query}: {text}");
            let results = text.matches("\"value\":").count();
            assert_eq!(results, 1, "{query}: {text}");
            assert!(
                text.contains(&format!("[10,\"{value}\"]")),
                "{query}: {text}"
            );
        }
    }
}

#[test]
fn lists_of_labels_have_both_contexts_of_a_chart_that_moves() {
    let selector = "match[]={netdata_chart_id=\"i\"}";
    for (list, has_both) in [
        ("label/__name__/values?match[]={__name__!=\"\"}", true),
        (&format!("label/netdata_context/values?{selector}"), true),
        // The series is there once.
        (&format!("series?{selector}"), false),
    ] {
        let fake = Fake::start();
        let host = fake.host("guid");
        let old = host.context("a").instance("i").metric("d");
        old.set_uuid(Some([7; 16])).set_samples(&[(1, Some(1.0))]);
        let new = host.context("b");
        fake.before("nd_agent_context_next", 2, move || {
            old.set_uuid(None);
            new.instance("i").metric("d").set_uuid(Some([7; 16]));
        });
        let (code, text) = ask(&fake, &format!("/api/v1/{list}"));
        assert_eq!(code, 200, "{list}: {text}");
        assert!(text.contains("\"a\""), "{list}: {text}");
        assert_eq!(text.contains("\"b\""), has_both, "{list}: {text}");
    }
}

#[test]
fn the_statistics_show_the_figures_of_the_search() {
    let fake = agent();
    let (code, body) = ask(&fake, &format!("{QUERY}&stats=all"));
    assert_eq!(code, 200);
    let figures = r#""contextsVisited":1,"contextsAdmitted":1,"candidateContexts":1,"instancesVisited":2,"candidateInstances":2,"metricsVisited":4,"candidateMetrics":4,"aliasesEmitted":4,"#;
    assert!(body.contains(figures), "{body}");
    for part in [
        r#""cursorsOpened":4,"#,
        // Five samples of each of the four series.
        r#""samplesFetched":20,"#,
        r#""tiers":[{"pageEncounters":4,"points":20},"#,
    ] {
        assert!(body.contains(part), "{body}");
    }
}

const IO: ReadError = ReadError {
    cause: ReadCause::Io,
    system_errno: 4,
    file: 1,
    block: 2,
    slot: 3,
};

/// The code of a failure depends on the function that failed.
#[test]
fn every_failure_of_the_agent_ends_the_request() {
    let (range, series) = (
        "/api/v1/query_range?query=system_cpu&start=6&end=18&step=2",
        "/api/v1/series?match[]=system_cpu",
    );
    let metadata = "/api/v1/metadata?";
    let error = |code, kind: &str, text: &str| {
        let body = format!(r#"{{"status":"error","errorType":"{kind}","error":"{text}"}}"#);
        (code, body)
    };
    let failed = |url, text: &str| match url {
        _ if url == range || url == QUERY => {
            error(422, "execution", &format!("expanding series: {text}"))
        }
        _ => error(500, "internal", text),
    };
    for url in [QUERY, range, series, metadata] {
        let fake = agent();
        fake.host("guid").set_state(HostState::LoadFailed);
        let text = "initial host metadata load is unavailable";
        assert_eq!(ask(&fake, url), failed(url, text), "{url}");
    }
    for url in [QUERY, range, series] {
        let fake = agent();
        let chart = fake.host("guid").context("system.cpu").instance("cpu1");
        chart.set_label_state(LabelState::LoadFails);
        let text = "cannot load archived chart labels into contexts";
        assert_eq!(ask(&fake, url), failed(url, text), "{url}");
    }
    for url in [QUERY, range, series] {
        let fake = agent();
        let answer = request(&fake, "", |request| {
            fake.fail_open(Some(IO));
            let answer = get(request, url);
            fake.fail_open(None);
            answer
        });
        let text = "dbengine I/O error (file 1, block 2, slot 3, errno 4)";
        assert_eq!(answer, failed(url, text), "{url}");
    }
    for url in [QUERY, range] {
        let fake = agent();
        fake.fail_read(Some(IO));
        let text = "dbengine I/O error (file 1, block 2, slot 3, errno 4)";
        assert_eq!(ask(&fake, url), error(500, "internal", text), "{url}");
    }
    for url in [QUERY, range, series, metadata] {
        let fake = agent();
        let answer = request(&fake, "", |request| {
            let stop = std::ptr::from_ref(request.stop);
            // SAFETY: the action runs during this request, or never.
            fake.before("nd_agent_instance_next", 2, move || {
                unsafe { &*stop }.store(true, Ordering::Relaxed);
            });
            get(request, url)
        });
        assert_eq!(answer, error(499, "canceled", "query cancelled"), "{url}");
    }
}
