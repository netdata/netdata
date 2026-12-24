// SPDX-License-Identifier: GPL-3.0-or-later
use super::{form::Form, *};
use crate::{
    base::accounting::QueryAccounting,
    histogram::{FloatHistogram, Span},
    storage::TimeBounds,
    testing::{
        samples::{Sample, SampleValue},
        test_storage::{FixtureProvider, counter},
    },
};
use std::{
    alloc::{GlobalAlloc, Layout, System},
    cell::Cell,
    sync::atomic::Ordering,
};

const SETTINGS: Settings = Settings {
    lookback_ms: 300_000,
    subquery_step_ms: 60_000,
    experimental_functions: false,
    binary_fill_modifiers: false,
    extended_range_selectors: false,
    start_timestamps: false,
    delayed_name_removal: false,
    pin_window_pages: false,
};

struct Stored {
    provider: FixtureProvider,
    descriptions: Vec<[&'static str; 4]>,
    /// Cancelled when the statistics ask for the usage.
    stop: Option<Control>,
}

struct Shared<'a>(&'a FixtureProvider);

impl Provider for Shared<'_> {
    type Query<'a>
        = <FixtureProvider as Provider>::Query<'a>
    where
        Self: 'a;

    fn open(&self, bounds: TimeBounds, control: &Control) -> Result<Self::Query<'_>, StorageError> {
        self.0.open(bounds, control)
    }
}

impl Store for Stored {
    type Provider<'a> = Shared<'a>;

    fn provider<'a>(&'a self, _: Reading, _: &'a QueryAccounting) -> Shared<'a> {
        Shared(&self.provider)
    }

    fn describe(
        &self,
        metric: &[u8],
        _: &Control,
        visit: &mut dyn FnMut(Description<'_>),
    ) -> Result<(), StorageError> {
        for [name, kind, help, unit] in &self.descriptions {
            if metric.is_empty() || metric == name.as_bytes() {
                visit(Description {
                    name: name.as_bytes(),
                    kind: kind.as_bytes(),
                    help: help.as_bytes(),
                    unit: unit.as_bytes(),
                });
            }
        }
        Ok(())
    }

    fn usage(&self) -> Usage {
        if let Some(control) = &self.stop {
            control.cancellation.cancel();
        }
        Usage::default()
    }
}

/// `counter_total`, 10 samples from 1 to 10 at the seconds of the same number.
fn stored(series: usize) -> Stored {
    let mut provider = FixtureProvider::new(10, 3, series);
    provider.filter_selectors = true;
    Stored {
        provider,
        descriptions: Vec::new(),
        stop: None,
    }
}

fn request(url: &str) -> Request<'_> {
    let path = url.split('?').next().unwrap();
    Request {
        endpoint: match path.strip_prefix("/api/v1/").unwrap() {
            "query" => Endpoint::Query,
            "query_range" => Endpoint::QueryRange,
            "labels" => Endpoint::Labels,
            "series" => Endpoint::Series,
            "metadata" => Endpoint::Metadata,
            _ => Endpoint::LabelValues,
        },
        method: Method::Get,
        url: url.as_bytes(),
        content_type: b"",
        body: b"",
        settings: SETTINGS,
        tiers: 3,
    }
}

fn answer_with(store: &Stored, request: &Request<'_>, control: &Control) -> (u32, String) {
    let answer = respond(request, store, control);
    store.provider.assert_closed();
    (answer.code, String::from_utf8(answer.text).unwrap())
}

fn get(store: &Stored, url: &str) -> (u32, String) {
    answer_with(store, &request(url), &Control::default())
}

fn error(kind: &str, message: &str) -> String {
    format!(r#"{{"status":"error","errorType":"{kind}","error":"{message}"}}"#)
}

#[test]
fn query_results_have_the_shape_of_prometheus() {
    let store = stored(2);
    for (url, data) in [
        (
            "query?query=counter_total&time=2.5",
            r#""resultType":"vector","result":[{"metric":{"__name__":"counter_total","instance":"0","job":"worker"},"value":[2.500,"2"]},{"metric":{"__name__":"counter_total","instance":"1","job":"worker"},"value":[2.500,"2"]}]"#,
        ),
        (
            "query?query=absent_total&time=2",
            r#""resultType":"vector","result":[]"#,
        ),
        // Less than a millisecond is no time to look back.
        (
            "query?query=counter_total&time=2&lookback_delta=0.0005",
            r#""resultType":"vector","result":[]"#,
        ),
        (
            r#"query?query=counter_total{instance="1"}[2s]&time=3"#,
            r#""resultType":"matrix","result":[{"metric":{"__name__":"counter_total","instance":"1","job":"worker"},"values":[[2,"2"],[3,"3"]]}]"#,
        ),
        (
            "query?query=1/3&time=0.1",
            r#""resultType":"scalar","result":[0.1,"0.3333333333333333"]"#,
        ),
        (
            r#"query?query="a<\b\u2028\""&time=1"#,
            r#""resultType":"string","result":[1,"a\u003c\b\u2028\""]"#,
        ),
        (
            "query_range?query=sum(counter_total)&start=1&end=2&step=0.5",
            r#""resultType":"matrix","result":[{"metric":{},"values":[[1,"2"],[1.500,"2"],[2,"4"]]}]"#,
        ),
    ] {
        let (code, body) = get(&store, &format!("/api/v1/{url}"));
        assert_eq!(
            (code, body),
            (200, format!(r#"{{"status":"success","data":{{{data}}}}}"#)),
            "{url}"
        );
    }
}

#[test]
fn a_matrix_is_sorted_and_its_limit_keeps_the_first_series() {
    let mut store = stored(3);
    store.provider.series.reverse();
    // The evaluation goes step by step, so the points of the series alternate.
    let url = "/api/v1/query_range?query=counter_total&start=1&end=2&step=1&limit=2";
    let row = |instance| {
        format!(
            r#"{{"metric":{{"__name__":"counter_total","instance":"{instance}","job":"worker"}},"values":[[1,"1"],[2,"2"]]}}"#
        )
    };
    let (code, body) = get(&store, url);
    assert_eq!(code, 200);
    assert_eq!(
        body,
        format!(
            r#"{{"status":"success","data":{{"resultType":"matrix","result":[{},{}]}},"warnings":["results truncated due to limit"]}}"#,
            row(0),
            row(1)
        )
    );
}

#[test]
fn a_histogram_shows_its_buckets_that_are_not_empty() {
    fn histogram(index: usize) -> Sample {
        Sample {
            value: SampleValue::FloatHistogram(FloatHistogram {
                count: 6.0,
                sum: 5.5,
                zero_count: 1.0,
                zero_threshold: 0.5,
                positive_spans: Some(vec![Span {
                    offset: 0,
                    length: 3,
                }]),
                positive_buckets: Some(vec![2.0, 0.0, 3.0]),
                ..FloatHistogram::default()
            }),
            ..counter(index)
        }
    }

    let mut store = stored(1);
    store.provider.series[0].source.sample = histogram;
    let (code, body) = get(&store, "/api/v1/query?query=counter_total&time=1");
    assert_eq!(code, 200);
    assert_eq!(
        body,
        r#"{"status":"success","data":{"resultType":"vector","result":[{"metric":{"__name__":"counter_total","instance":"0","job":"worker"},"histogram":[1,{"count":"6","sum":"5.5","buckets":[[3,"-0.5","0.5","1"],[0,"0.5","1","2"],[0,"2","4","3"]]}]}]}}"#
    );
}

#[test]
fn series_that_a_late_rename_joins_become_one() {
    fn around(index: usize) -> Sample {
        Sample {
            time_ms: [1000, 2000, 7000, 8000][index],
            ..counter(index)
        }
    }

    fn between(index: usize) -> Sample {
        counter(index + 3)
    }

    // The query knows only at its end whose name goes: a name written for instance 0 would stay for all that
    // have the same labels then. So it is the answer that joins the series.
    let url = r#"/api/v1/query_range?query=label_join(label_replace(sum_over_time({job="worker"}[1s]), "__name__", "counter_total", "instance", "0"), "instance", "", "none")&start=1&end=8&step=1&limit=1"#;
    let mut request = request(url);
    request.settings.delayed_name_removal = true;
    for (second, count, code, answer) in [
        (
            between as fn(usize) -> Sample,
            2,
            200,
            r#"{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"job":"worker"},"values":[[1,"1"],[2,"2"],[4,"4"],[5,"5"],[7,"3"],[8,"4"]]}]}}"#.to_owned(),
        ),
        (
            around,
            4,
            422,
            error("execution", "vector cannot contain metrics with the same labelset"),
        ),
    ] {
        let mut store = stored(3);
        store.provider.series[0].source.count = 0;
        store.provider.series[1].source.count = 4;
        store.provider.series[1].source.sample = around;
        store.provider.series[2].labels[0].1 = b"other_total".to_vec();
        store.provider.series[2].source.count = count;
        store.provider.series[2].source.sample = second;
        // The limit counts what is left after the join.
        assert_eq!(
            answer_with(&store, &request, &Control::default()),
            (code, answer)
        );
    }
}

#[test]
fn errors_name_the_parameter_and_the_position() {
    let store = stored(1);
    let long = |name: &str, message: &str| format!(r#"invalid parameter \"{name}\": {message}"#);
    for (url, code, kind, message) in [
        (
            "query?query=1%2B%2B&time=1",
            400,
            "bad_data",
            long("query", "1:4: parse error: unexpected end of input"),
        ),
        (
            "query?query=&time=1",
            400,
            "bad_data",
            long(
                "query",
                "unknown position: parse error: no expression found in input",
            ),
        ),
        (
            "query?query=1&time=x",
            400,
            "bad_data",
            long(
                "time",
                r#"invalid time value for 'time': cannot parse \"x\" to a valid timestamp"#,
            ),
        ),
        (
            "query_range?query=1&start=x&end=1&step=1",
            400,
            "bad_data",
            long("start", r#"cannot parse \"x\" to a valid timestamp"#),
        ),
        (
            "query_range?query=1&start=2&end=1&step=1",
            400,
            "bad_data",
            long("end", "end timestamp must not be before start time"),
        ),
        (
            "query_range?query=1&start=1&end=2&step=0",
            400,
            "bad_data",
            long(
                "step",
                "zero or negative query resolution step widths are not accepted. Try a positive integer",
            ),
        ),
        (
            "query_range?query=counter_total&start=1&end=2&step=0.0005",
            422,
            "execution",
            "unexpected error: runtime error: integer divide by zero".into(),
        ),
        (
            "query?query=1&limit=-1",
            400,
            "bad_data",
            long("limit", "limit must be non-negative"),
        ),
        (
            "labels?limit=9223372036854775808",
            400,
            "bad_data",
            long(
                "limit",
                r#"strconv.Atoi: parsing \"9223372036854775808\": value out of range"#,
            ),
        ),
        (
            "query_range?query=a[1s]&start=1&end=2&step=1",
            400,
            "bad_data",
            long(
                "query",
                r#"invalid expression type \"range vector\" for range query, must be Scalar or instant Vector"#,
            ),
        ),
        (
            "query?query=1&lookback_delta=x",
            400,
            "bad_data",
            r#"error parsing lookback delta duration: cannot parse \"x\" to a valid duration"#
                .into(),
        ),
        (
            "query?query=1&tier=3",
            400,
            "bad_data",
            long("tier", "expected a configured storage tier index"),
        ),
        (
            "query?query=1&options=relative",
            400,
            "bad_data",
            long(
                "options",
                "unsupported PromQL option; supported value is absolute",
            ),
        ),
        (
            "query?query=1&timeout=0",
            503,
            "timeout",
            "query deadline exceeded".into(),
        ),
        (
            "series",
            400,
            "bad_data",
            "no match[] parameter provided".into(),
        ),
        (
            "series?match[]=a&x=%zz",
            400,
            "bad_data",
            r#"error parsing form values: invalid URL escape \"%zz\""#.into(),
        ),
        (
            r#"series?match[]={a=~".*"}"#,
            400,
            "bad_data",
            long(
                "match[]",
                "match[] must contain at least one non-empty matcher",
            ),
        ),
        (
            r#"labels?match[]={a=~".*"}"#,
            400,
            "bad_data",
            "match[] must contain at least one non-empty matcher".into(),
        ),
        ("label/a/b/values", 404, "not_found", "not found".into()),
        (
            "label//values",
            400,
            "bad_data",
            r#"invalid label name: \"\""#.into(),
        ),
        (
            "metadata?limit=x",
            400,
            "bad_data",
            "limit must be a number".into(),
        ),
    ] {
        assert_eq!(
            get(&store, &format!("/api/v1/{url}")),
            (code, error(kind, &message)),
            "{url}"
        );
    }
}

#[test]
fn a_stopped_request_and_a_failed_read_have_their_own_codes() {
    let mut store = stored(1);
    let url = request("/api/v1/query?query=counter_total&time=2");
    let control = Control::default();
    control.cancellation.cancel();
    assert_eq!(
        answer_with(&store, &url, &control),
        (499, error("canceled", "query cancelled"))
    );
    let late = Control {
        deadline: Some(Instant::now()),
        ..Control::default()
    };
    assert_eq!(
        answer_with(&store, &url, &late),
        (503, error("timeout", "query deadline exceeded"))
    );
    store.provider.series[0].source.fail_page = Some(0);
    let (code, body) = answer_with(&store, &url, &Control::default());
    assert_eq!(code, 500);
    assert!(
        body.starts_with(r#"{"status":"error","errorType":"internal","error":""#),
        "{body}"
    );
}

#[test]
fn only_some_endpoints_take_a_post() {
    let store = stored(1);
    for (url, allowed) in [
        ("query?query=1&time=1", true),
        ("labels", true),
        ("label/job/values", false),
        ("metadata", false),
    ] {
        let url = format!("/api/v1/{url}");
        let mut request = request(&url);
        request.method = Method::Post;
        let (code, body) = answer_with(&store, &request, &Control::default());
        if allowed {
            assert_eq!(code, 200, "{url}: {body}");
        } else {
            assert_eq!(
                (code, body),
                (405, error("bad_data", "method not allowed")),
                "{url}"
            );
        }
        request.method = Method::Other;
        assert_eq!(answer_with(&store, &request, &Control::default()).0, 405);
    }
}

fn form(content_type: &str, body: &str, url: &str) -> Form {
    Form::new(&Request {
        method: Method::Post,
        content_type: content_type.as_bytes(),
        body: body.as_bytes(),
        url: url.as_bytes(),
        ..request("/api/v1/query")
    })
}

#[test]
fn form_fields_come_from_the_body_first() {
    let mime = "application/x-www-form-urlencoded";
    let both = form(
        mime,
        "qu%65ry=a%2Bb+c%3Bd&match[]=1",
        "/x?query=url&match%5B%5D=2&step=3",
    );
    assert_eq!(both.value("query"), b"a+b c;d");
    assert_eq!(both.value("step"), b"3");
    assert_eq!(both.all("match[]").collect::<Vec<_>>(), [b"1", b"2"]);
    assert_eq!(both.get("time"), None);
    assert_eq!(both.error, None);
    // A malformed field is dropped, the others stay.
    let bad = form(mime, "query=%2&step=1;2&time=3", "/x?query=%zz");
    assert_eq!(bad.get("query"), None);
    assert_eq!(bad.get("step"), None);
    assert_eq!(bad.value("time"), b"3");
    assert_eq!(
        bad.error.as_deref(),
        Some("invalid semicolon separator in query")
    );
}

#[test]
fn media_types_are_read_as_go_reads_them() {
    for (content_type, used, error) in [
        ("application/x-www-form-urlencoded", true, None),
        (
            " Application/X-WWW-Form-Urlencoded ; charset=utf-8;",
            true,
            None,
        ),
        (r#"application/x-www-form-urlencoded; a="b\"c""#, true, None),
        ("application/x-www-form-urlencoded; a=1; A=1", true, None),
        // Go's lower case makes ASCII letters of these two.
        ("APPL\u{130}CATION/X-WWW-FORM-URLENCODED", true, None),
        ("\u{212a}", false, None),
        ("application/json", false, None),
        ("", false, None),
        (
            "application/x-www-form-urlencoded; a",
            true,
            Some("mime: invalid media parameter"),
        ),
        (
            "application/x-www-form-urlencoded; a=1; A=2",
            false,
            Some("mime: duplicate parameter name"),
        ),
        ("/x", false, Some("mime: no media type")),
        ("a b", false, Some("mime: expected slash after first token")),
        ("a/", false, Some("mime: expected token after slash")),
        (
            "a/b c",
            false,
            Some("mime: unexpected content after media subtype"),
        ),
    ] {
        let form = form(content_type, "query=1", "/x");
        assert_eq!(form.get("query").is_some(), used, "{content_type}");
        assert_eq!(form.error.as_deref(), error, "{content_type}");
    }
}

#[test]
fn label_names_in_paths_are_unescaped_twice() {
    for (path, expected) in [
        ("job", Some("job")),
        ("a%2fb", Some("a/b")),
        ("a+b", Some("a+b")),
        ("U__a_2e_b__c", Some("a.b_c")),
        // Not a valid escaped name, so it is a name as it is.
        ("U__a_zz_b", Some("U__a_zz_b")),
        ("U__a_d800_", Some("U__a_d800_")),
        ("%ff", None),
        ("%f", None),
    ] {
        let url = format!("/api/v1/label/{path}/values?limit=1");
        assert_eq!(
            form::label_name(url.as_bytes()).ok().as_deref(),
            expected.map(str::as_bytes),
            "{path}"
        );
    }
}

#[test]
fn discovery_answers_are_sorted_and_limited() {
    let mut store = stored(3);
    store.provider.series.reverse();
    let row = |instance| {
        format!(r#"{{"__name__":"counter_total","instance":"{instance}","job":"worker"}}"#)
    };
    let truncated = r#","warnings":["results truncated due to limit"]"#;
    for (url, data, notes) in [
        ("labels", r#""__name__","instance","job""#.into(), ""),
        ("labels?limit=1", r#""__name__""#.into(), truncated),
        ("label/instance/values", r#""0","1","2""#.into(), ""),
        ("label/none/values", String::new(), ""),
        (
            "series?match[]=counter_total",
            [row(2), row(1), row(0)].join(","),
            "",
        ),
        (
            "series?match[]=counter_total&match[]=counter_total",
            [row(0), row(1), row(2)].join(","),
            "",
        ),
        // A series that two selectors match is one row.
        (
            r#"series?match[]={instance=~"0|1"}&match[]={instance=~"1|2"}"#,
            [row(0), row(1), row(2)].join(","),
            "",
        ),
        (
            r#"series?match[]={instance="2"}&match[]={instance="1"}&limit=1"#,
            row(1),
            truncated,
        ),
        (
            r#"label/instance/values?match[]={instance="0"}&match[]={instance="2"}"#,
            r#""0","2""#.into(),
            "",
        ),
        ("series?match[]=counter_total&limit=1", row(2), truncated),
        ("series?match[]=other", String::new(), ""),
    ] {
        assert_eq!(
            get(&store, &format!("/api/v1/{url}")),
            (
                200,
                format!(r#"{{"status":"success","data":[{data}]{notes}}}"#)
            ),
            "{url}"
        );
    }
    let cursors = &store.provider.series[0].source.counters;
    assert_eq!(cursors.opened.load(Ordering::Relaxed), 0);
}

#[test]
fn one_selector_reads_one_series_more_than_its_limit() {
    let store = stored(100);
    let opened = || store.provider.counts.series_opened.load(Ordering::Relaxed);
    for (url, expected) in [
        ("series?match[]=counter_total&limit=2", 3),
        ("series?match[]=counter_total&limit=100", 100),
        ("series?match[]=counter_total&match[]=b&limit=2", 100),
        ("labels?limit=1", 100),
    ] {
        let before = opened();
        assert_eq!(get(&store, &format!("/api/v1/{url}")).0, 200);
        assert_eq!(opened() - before, expected, "{url}");
    }
}

#[test]
fn a_label_without_a_value_is_not_there() {
    // Either the storage or the engine compares the series with the selector.
    for filter_selectors in [false, true] {
        let mut store = stored(1);
        store.provider.filter_selectors = filter_selectors;
        let labels = &mut store.provider.series[0].labels;
        labels.push((b"zone".to_vec(), Vec::new()));
        let row = r#"{"__name__":"counter_total","instance":"0","job":"worker"}"#;
        let vector = |series: &str| format!(r#"{{"resultType":"vector","result":[{series}]}}"#);
        let point = format!(r#"{{"metric":{row},"value":[1,"1"]}}"#);
        for (url, data) in [
            ("labels", r#"["__name__","instance","job"]"#.into()),
            ("label/zone/values", "[]".into()),
            (
                r#"series?match[]={job="worker",zone=""}"#,
                format!("[{row}]"),
            ),
            (r#"series?match[]={job="worker",zone!=""}"#, "[]".into()),
            (r#"series?match[]={job="worker",zone=~".%2B"}"#, "[]".into()),
            (
                r#"query?query=counter_total{zone=""}&time=1"#,
                vector(&point),
            ),
            (r#"query?query=counter_total{zone!=""}&time=1"#, vector("")),
        ] {
            assert_eq!(
                get(&store, &format!("/api/v1/{url}")),
                (200, format!(r#"{{"status":"success","data":{data}}}"#)),
                "{url}"
            );
        }
    }
}

#[test]
fn a_malformed_series_is_an_error_even_if_no_selector_wants_it() {
    let mut store = stored(2);
    store.provider.filter_selectors = false;
    let labels = &mut store.provider.series[1].labels;
    labels.push((b"job".to_vec(), b"again".to_vec()));
    for url in [
        r#"series?match[]={instance="0"}"#,
        r#"labels?match[]={instance="0"}"#,
        r#"query?query=counter_total{instance="0"}&time=1"#,
    ] {
        assert_eq!(
            get(&store, &format!("/api/v1/{url}")),
            (
                422,
                error("execution", "label names are not unique and sorted")
            ),
            "{url}"
        );
    }
}

#[test]
fn a_wide_series_keeps_all_its_labels() {
    let mut store = stored(1);
    let labels = &mut store.provider.series[0].labels;
    labels.extend((3..2048).map(|index| (format!("z{index:04}").into_bytes(), b"v".to_vec())));
    labels[2047].1 = vec![b'x'; 70_000];
    let text = |bytes: &[u8]| String::from_utf8(bytes.to_vec()).unwrap();
    let row: Vec<_> = labels
        .iter()
        .map(|(name, value)| format!(r#""{}":"{}""#, text(name), text(value)))
        .collect();
    let row = format!("{{{}}}", row.join(","));
    for (url, data) in [
        ("series?match[]=counter_total", format!("[{row}]")),
        (
            "query?query=counter_total&time=1",
            format!(r#"{{"resultType":"vector","result":[{{"metric":{row},"value":[1,"1"]}}]}}"#),
        ),
    ] {
        let (_, body) = get(&store, &format!("/api/v1/{url}"));
        // A failure would print it all.
        assert!(
            body == format!(r#"{{"status":"success","data":{data}}}"#),
            "{url}"
        );
    }
}

#[test]
fn descriptions_are_grouped_by_metric() {
    let mut store = stored(1);
    store.descriptions = vec![
        ["b", "gauge", "z", ""],
        ["b", "counter", "h&", "By"],
        ["a", "gauge", "h", ""],
        ["a", "gauge", "h", ""],
    ];
    let a = r#""a":[{"type":"gauge","help":"h","unit":""}]"#;
    let b = r#"{"type":"counter","help":"h\u0026","unit":"By"}"#;
    let both = format!(r#""b":[{b},{{"type":"gauge","help":"z","unit":""}}]"#);
    for (query, data) in [
        ("", format!("{a},{both}")),
        ("limit=1", a.into()),
        ("limit=0", String::new()),
        ("limit=-1&limit_per_metric=1", format!(r#"{a},"b":[{b}]"#)),
        ("limit_per_metric=0&metric=b", both.clone()),
    ] {
        assert_eq!(
            get(&store, &format!("/api/v1/metadata?{query}")),
            (200, format!(r#"{{"status":"success","data":{{{data}}}}}"#)),
            "{query}"
        );
    }
}

#[test]
fn statistics_come_on_request() {
    let store = stored(1);
    let url = |stats| format!("/api/v1/query?query=counter_total&time=2&stats={stats}");
    let (_, body) = get(&store, &url("true"));
    for part in [
        r#","stats":{"timings":{"evalTotalTime":"#,
        r#","samples":{"totalQueryableSamples":1,"peakSamples":1}}}}"#,
    ] {
        assert!(body.contains(part), "{body}");
    }
    let (_, body) = get(&store, &url("all"));
    for part in [
        r#","netdata":{"snapshot":"evaluation-before-output-commit","samplesRead":1,"#,
        r#","storage":{"tiers":[{"pageEncounters":0,"points":0},"#,
        r#","selection":{"contextsVisited":0,"#,
        r#","readersOpened":0}}}}}"#,
    ] {
        assert!(body.contains(part), "{body}");
    }
    let (_, body) = get(&store, &url("yes"));
    assert!(
        body.ends_with(r#"}},"warnings":["value \"yes\" for parameter \"stats\" is deprecated and will be rejected in the next major release, use \"true\" or \"all\""]}"#),
        "{body}"
    );
}

#[test]
fn a_failed_query_reports_what_it_used() {
    let mut store = stored(1);
    store.provider.series[0].source.fail_page = Some(0);
    let (code, body) = get(&store, "/api/v1/query?query=counter_total&time=2&stats=all");
    assert_eq!(code, 500);
    assert!(
        body.contains(
            r#"","stats":{"available":true,"netdata":{"snapshot":"execution-report","samplesRead":0,"#
        ) && body.ends_with("}}}}"),
        "{body}"
    );
}

#[test]
fn ten_notes_of_a_kind_are_shown() {
    let mut notes = json::Notes::default();
    for index in 0..12 {
        notes.warning(format!("w{index}").as_bytes());
    }
    notes.info(b"i");
    let mut text = Vec::new();
    notes.write(&mut text);
    assert_eq!(
        String::from_utf8(text).unwrap(),
        r#","infos":["i"],"warnings":["w0","w1","w2","w3","w4","w5","w6","w7","w8","w9","2 more warning annotations omitted"]"#
    );
}

#[test]
fn an_answer_that_fails_late_is_replaced_by_the_error() {
    // The statistics come after the series, and the last look at the flag after them.
    let control = Control::default();
    let store = Stored {
        stop: Some(control.clone()),
        ..stored(400)
    };
    let url = request("/api/v1/query?query=counter_total&time=2&stats=all");
    let (code, body) = answer_with(&store, &url, &control);
    assert_eq!(code, 499);
    assert!(
        body.starts_with(r#"{"status":"error","errorType":"canceled","error":"query cancelled","#),
        "{body}"
    );
}

#[test]
fn the_writer_looks_at_the_flag_after_each_window() {
    let control = Control::default();
    let mut writer = json::Writer::default();
    control.cancellation.cancel();
    for (length, stopped) in [(8191, false), (8192, true), (16383, false), (16384, true)] {
        writer.text.resize(length, b' ');
        assert_eq!(writer.step(&control).is_err(), stopped, "{length}");
    }
}

/// The memory of the tests. A thread can refuse its own large allocations.
struct Memory;

thread_local! {
    static LARGEST: Cell<usize> = const { Cell::new(usize::MAX) };
}

unsafe impl GlobalAlloc for Memory {
    unsafe fn alloc(&self, layout: Layout) -> *mut u8 {
        if layout.size() > LARGEST.get() {
            return std::ptr::null_mut();
        }
        unsafe { System.alloc(layout) }
    }

    unsafe fn dealloc(&self, pointer: *mut u8, layout: Layout) {
        unsafe { System.dealloc(pointer, layout) }
    }

    unsafe fn realloc(&self, pointer: *mut u8, layout: Layout, size: usize) -> *mut u8 {
        if size > LARGEST.get() {
            return std::ptr::null_mut();
        }
        unsafe { System.realloc(pointer, layout, size) }
    }
}

#[global_allocator]
static MEMORY: Memory = Memory;

#[test]
fn an_answer_without_memory_is_an_error_of_its_request() {
    const LIMIT: usize = 20_000;
    // A point takes 16 bytes, and its text here about 34.
    for (what, steps) in [("text", 1_000), ("points", 10_000)] {
        let store = stored(1);
        let url = format!(
            "/api/v1/query_range?query=vector(1/3)&start=1700000000&end={}&step=1",
            1_700_000_000 + steps
        );
        let (code, body) = get(&store, &url);
        assert_eq!((code, body.len() > LIMIT), (200, true), "{what}");
        LARGEST.set(LIMIT);
        let (code, body) = get(&store, &url);
        LARGEST.set(usize::MAX);
        assert_eq!(
            (code, body),
            (500, error("internal", "not enough memory for the answer")),
            "{what}"
        );
    }
}

#[test]
fn the_end_of_an_answer_without_memory_is_an_error_too() {
    // The text of 300 samples fits, and doubling it for the long warning at the end does not.
    let url = format!(
        "/api/v1/query_range?query=vector(1/3)&start=1700000000&end=1700000300&step=1&stats={}",
        "x".repeat(25_000)
    );
    let store = stored(1);
    assert_eq!(get(&store, &url).0, 200);
    LARGEST.set(60_000);
    let (code, body) = get(&store, &url);
    LARGEST.set(usize::MAX);
    assert_eq!(
        (code, body),
        (500, error("internal", "not enough memory for the answer"))
    );
}

#[test]
fn a_long_item_without_memory_is_an_error() {
    let mut writer = json::Writer::default();
    LARGEST.set(20_000);
    let (short, long) = (writer.room(1_000), writer.room(10_000));
    LARGEST.set(usize::MAX);
    assert!(short.is_ok() && long.is_err());
    // Every byte becomes six.
    assert!(writer.room(10_000).is_ok());
    let room = writer.text.capacity();
    json::string(&mut writer.text, &[1; 10_000]);
    assert_eq!(writer.text.capacity(), room);
}

#[test]
fn strings_are_escaped_as_the_three_encoders_of_prometheus_do() {
    let input = b"\"\\\n\r\t\x08\x0c\x01<>&\x7f\xe2\x80\xa8\xc3\xa9\xff";
    let mut standard = Vec::new();
    json::string(&mut standard, input);
    assert_eq!(
        String::from_utf8(standard).unwrap(),
        "\"\\\"\\\\\\n\\r\\t\\u0008\\u000c\\u0001\\u003c\\u003e\\u0026\x7f\\u2028é\\ufffd\""
    );
    let mut result = Vec::new();
    json::string_result(&mut result, b"\x08\x0c\x01");
    assert_eq!(result, b"\"\\b\\f\\u0001\"");
    let mut labels = Vec::new();
    let label = crate::storage::LabelRef {
        name: b"a\0",
        value: input,
    };
    json::LabelKey::write(&json::LabelKey::encode(&[label]), &mut labels);
    assert_eq!(
        labels,
        b"{\"a\\u0000\":\"\\\"\\\\\\n\\r\\t\\u0008\\u000c\\u0001<>&\x7f\xe2\x80\xa8\xc3\xa9\xff\"}"
    );
}

#[test]
fn label_keys_have_the_order_of_the_label_sets() {
    let label = |name: &'static str, value: &'static str| crate::storage::LabelRef {
        name: name.as_bytes(),
        value: value.as_bytes(),
    };
    let sets = [
        vec![],
        vec![label("a", "")],
        vec![label("a", ""), label("b", "")],
        vec![label("a", "1")],
        vec![label("a", "1"), label("b", "")],
        vec![label("a", "1\0")],
        vec![label("a", "1\0"), label("b", "")],
        vec![label("a", "1\x01")],
        vec![label("a", "11")],
        vec![label("a\0", "")],
        vec![label("b", "")],
    ];
    let keys: Vec<_> = sets
        .iter()
        .map(|labels| json::LabelKey::encode(labels))
        .collect();
    assert!(keys.is_sorted_by(|a, b| a < b));
}

#[test]
fn sample_times_have_no_or_three_decimals() {
    for (time_ms, expected) in [
        (0, "0"),
        (1000, "1"),
        (1, "0.001"),
        (-1500, "-1.500"),
        (1_700_000_000_010, "1700000000.010"),
        // As Go writes it, because the sign cannot be taken away.
        (i64::MIN, "--9223372036854775.00-808"),
    ] {
        let mut text = Vec::new();
        json::time(&mut text, time_ms);
        assert_eq!(text, expected.as_bytes());
    }
}

#[test]
fn sample_values_have_the_text_of_prometheus() {
    for (value, expected) in [
        (f64::INFINITY, r#""+Inf""#),
        (f64::NEG_INFINITY, r#""-Inf""#),
        (f64::NAN, r#""NaN""#),
        (-0.0, r#""-0""#),
        (5e-324, r#""5e-324""#),
    ] {
        let mut text = Vec::new();
        json::quoted_float(&mut text, value);
        assert_eq!(String::from_utf8(text).unwrap(), expected);
    }
}

#[test]
fn the_earlier_of_two_deadlines_counts() {
    let account = QueryAccounting::default();
    let deadline = |url: &str, caller| {
        let form = Form::new(&request(url));
        super::deadline(&form, caller, &account).unwrap().unwrap()
    };
    let now = Instant::now();
    let soon = now + Duration::from_secs(5);
    assert!(deadline("/api/v1/query", None) > now + Duration::from_secs(100));
    assert_eq!(deadline("/api/v1/query", Some(soon)), soon);
    assert_eq!(deadline("/api/v1/query?timeout=1h", Some(soon)), soon);
    assert!(deadline("/api/v1/query?timeout=1s", Some(soon)) < soon);
    // A step without its own limit gets the one of Prometheus.
    assert!(deadline("/api/v1/query?timeout=1h", None) > now + Duration::from_secs(3000));
}
