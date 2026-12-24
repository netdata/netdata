// SPDX-License-Identifier: GPL-3.0-or-later
//! The search for series.
use super::{query::*, random::Random, request::*};
use crate::{
    agent::{labels::NAME, usage::SelectionUsage},
    base::accounting::QueryAccounting,
    http::Reading,
    storage::{
        Interrupted, LabelRef, Provider, QueryProvider, SelectionRequest, Series, SeriesSelection,
        StorageError, TimeBounds, matches_checked,
    },
};
use netdata_agent::fake::{Fake, HostState, LabelState};
use std::{
    sync::atomic::Ordering,
    time::{Duration, Instant},
};

/// Two hosts. The first has `system.cpu` with two charts and `disk_io` with one, the second has `system.cpu` with one.
fn two_hosts() -> Fake {
    let fake = Fake::start();
    let first = fake.host("guid-1").set_name("first");
    first.set_labels(&[("os", "linux"), ("zone", "a")]);
    let cpu = first.context("system.cpu");
    for id in ["cpu0", "cpu1"] {
        let chart = cpu.instance(id).set_units("%");
        chart.set_labels(&[("core", id), ("vendor", "x")]);
        chart.stored_metric("user").set_name("User");
        chart.stored_metric("system");
    }
    first
        .context("disk_io")
        .instance("sda")
        .stored_metric("reads")
        .set_counter(true);
    let second = fake.host("guid-2").set_name("second");
    second
        .context("system.cpu")
        .instance("cpu0")
        .stored_metric("user");
    fake
}

fn failure(text: &str) -> StorageError {
    StorageError::Provider(text.into())
}

fn find_in(fake: &Fake, host: &str, selector: &str) -> Result<Vec<String>, StorageError> {
    request(fake, host, |request| {
        request.find(COUNTING, selector, short)
    })
}

#[test]
fn series_come_in_the_order_of_the_agent_under_both_names() {
    let fake = two_hosts();
    assert_eq!(
        found(&fake, "{netdata_dimension_id!=\"\"}"),
        "system.cpu/cpu0/user system_cpu/cpu0/user system.cpu/cpu0/system system_cpu/cpu0/system \
         system.cpu/cpu1/user system_cpu/cpu1/user system.cpu/cpu1/system system_cpu/cpu1/system \
         disk_io/sda/reads system.cpu/cpu0/user system_cpu/cpu0/user"
    );
}

#[test]
fn a_series_has_the_labels_of_its_chart_its_host_and_its_dimension() {
    let fake = Fake::start();
    let host = fake.host("guid").set_name("box");
    host.set_labels(&[
        ("os", "linux"),
        ("netdata_x", "1"),
        ("__name__", "2"),
        ("empty", ""),
    ]);
    let chart = host
        .context("a.b")
        .instance("id")
        .set_name("name")
        .set_units("KiB/s");
    chart.set_labels(&[
        ("zone", "z"),
        ("Zone", "Z"),
        ("netdata_y", "3"),
        ("__name__", "4"),
        ("netdatax", "5"),
    ]);
    chart.stored_metric("dim").set_name("Dim");
    let labels = |name| {
        format!(
            "Zone=Z,__name__={name},netdata_chart_id=id,netdata_chart_label___name__=4,\
             netdata_chart_label_netdata_y=3,netdata_chart_name=name,netdata_context=a.b,\
             netdata_dimension_id=dim,netdata_dimension_name=Dim,netdata_host_id=guid,\
             netdata_host_label___name__=2,netdata_host_label_empty=,netdata_host_label_netdata_x=1,\
             netdata_host_label_os=linux,netdata_host_name=box,netdata_units=KiB/s,netdatax=5,zone=z"
        )
    };
    let series = request(&fake, "", |request| {
        request.find(COUNTING, "{netdata_context=\"a.b\"}", all_labels)
    });
    assert_eq!(series.unwrap(), [labels("a.b"), labels("a_b")]);
}

#[test]
fn each_matcher_decides_at_its_level() {
    let fake = two_hosts();
    for (selector, expected) in [
        (
            "{netdata_host_id=\"guid-2\"}",
            "system.cpu/cpu0/user system_cpu/cpu0/user",
        ),
        (
            "{netdata_host_name=\"second\"}",
            "system.cpu/cpu0/user system_cpu/cpu0/user",
        ),
        (
            "{netdata_host_label_os=\"linux\",__name__=\"disk_io\"}",
            "disk_io/sda/reads",
        ),
        // The second host does not have the label.
        (
            "{netdata_host_label_os=\"\",__name__=\"system_cpu\"}",
            "system_cpu/cpu0/user",
        ),
        ("{netdata_context=\"disk_io\"}", "disk_io/sda/reads"),
        ("{netdata_context!=\"system.cpu\"}", "disk_io/sda/reads"),
        (
            "{netdata_chart_id=\"cpu1\",netdata_dimension_name=\"User\"}",
            "system.cpu/cpu1/user system_cpu/cpu1/user",
        ),
        (
            "{core=\"cpu1\",netdata_dimension_id=\"system\"}",
            "system.cpu/cpu1/system system_cpu/cpu1/system",
        ),
        (
            "{core=\"\",__name__=\"system.cpu\"}",
            "system.cpu/cpu0/user",
        ),
        (
            "{netdata_units!=\"\",netdata_dimension_name!=\"User\",__name__=~\"system_.*\"}",
            "system_cpu/cpu0/system system_cpu/cpu1/system",
        ),
        ("{netdata_unknown=\"x\"}", ""),
        (
            "{netdata_unknown=\"\",__name__=\"disk_io\"}",
            "disk_io/sda/reads",
        ),
        ("{netdata_chart_label_core=\"cpu0\"}", ""),
    ] {
        assert_eq!(found(&fake, selector), expected, "{selector}");
    }
}

#[test]
fn all_matchers_on_the_metric_name_must_accept_the_same_name() {
    let fake = two_hosts();
    let selector =
        |name: &str| format!("{{{name},netdata_chart_id=\"cpu1\",netdata_dimension_id=\"user\"}}");
    for (name, expected) in [
        ("__name__=\"system.cpu\"", "system.cpu/cpu1/user"),
        ("__name__=\"system_cpu\"", "system_cpu/cpu1/user"),
        (
            "__name__=~\"system.cpu\"",
            "system.cpu/cpu1/user system_cpu/cpu1/user",
        ),
        (
            "__name__=~\"system.cpu\",__name__!=\"system.cpu\"",
            "system_cpu/cpu1/user",
        ),
        ("__name__!=\"system_cpu\",__name__!=\"system.cpu\"", ""),
    ] {
        assert_eq!(found(&fake, &selector(name)), expected, "{name}");
    }
}

#[test]
fn two_contexts_can_have_the_same_second_name() {
    let fake = Fake::start();
    let host = fake.host("guid");
    host.context("a.b").instance("i").stored_metric("d");
    host.context("a_b").instance("j").stored_metric("d");
    assert_eq!(found(&fake, "a_b"), "a_b/i/d a_b/j/d");
}

#[test]
fn a_name_of_which_nothing_is_left_gives_a_series_without_a_name() {
    let fake = Fake::start();
    fake.host("guid")
        .context("___")
        .instance("i")
        .stored_metric("d");
    assert_eq!(found(&fake, "{netdata_context=\"___\"}"), "___/i/d /i/d");
    assert_eq!(
        found(&fake, "{__name__=\"\",netdata_chart_id=\"i\"}"),
        "/i/d"
    );
}

#[test]
fn names_need_no_labels_and_one_series_of_each_context() {
    let fake = two_hosts();
    let cold = fake.host("guid-1").context("cold").instance("old");
    cold.set_label_state(LabelState::LoadFails)
        .stored_metric("d");
    let names = Reading {
        names_only: true,
        ..COUNTING
    };
    request(&fake, "guid-1", |request| {
        let found = request.find(names, "{__name__!=\"\"}", all_labels).unwrap();
        assert_eq!(
            found,
            [
                "__name__=system.cpu,netdata_context=system.cpu",
                "__name__=system_cpu,netdata_context=system.cpu",
                "__name__=disk_io,netdata_context=disk_io",
                "__name__=cold,netdata_context=cold",
            ]
        );
        assert_eq!(fake.calls("nd_agent_instance_read"), 0);
        assert_eq!(fake.calls("nd_agent_host_labels"), 0);
        // The rest of the first context is skipped.
        assert_eq!(request.store.usage.get().selection.metrics_visited, 3);

        // Any other matcher needs the labels.
        let found = request.find(names, "{__name__=\"disk_io\",x=\"\"}", short);
        assert_eq!(found.unwrap(), ["disk_io/sda/reads"]);
        assert_eq!(fake.calls("nd_agent_instance_read"), 1);
    });
}

#[test]
fn a_series_needs_data_in_the_time_of_the_query() {
    let fake = Fake::start();
    let chart = fake.host("guid").context("a").instance("i");
    chart.metric("empty");
    chart.stored_metric("full");
    fake.host("guid").context("b").instance("i").metric("empty");
    let names = Reading {
        names_only: true,
        ..COUNTING
    };
    for reading in [names, COUNTING] {
        let found = request(&fake, "", |request| {
            request.find(reading, "{__name__=~\"a|b\"}", |series| label(series, NAME))
        });
        assert_eq!(found.unwrap(), ["a"]);
    }
    // The time of the query counts, not that of the selector.
    let found = |start_ms, end_ms| {
        request(&fake, "", |request| {
            request.query(COUNTING, TimeBounds { start_ms, end_ms }, |query| {
                let control = request.control();
                let select = SelectionRequest {
                    matchers: &matchers("a"),
                    bounds: ALL_TIME,
                };
                let mut selection = query.select(select, &control).unwrap();
                selection.next(&control).unwrap().is_some()
            })
        })
    };
    assert_eq!([found(1000, 1000), found(20_000, 60_000)], [true; 2]);
    assert!(!found(20_001, 60_000));
    chart.metric("full").set_samples(&[(10, Some(1.0))]);
    assert_eq!([found(1000, 9999), found(1000, 10_000)], [false, true]);
}

#[test]
fn what_the_agent_saw_without_data_is_found_all_the_same() {
    let fake = Fake::start();
    let context = fake.host("guid").context("a").set_seen_without_data(true);
    let chart = context.instance("i").set_seen_without_data(true);
    chart.stored_metric("d").set_seen_without_data(true);
    assert_eq!(found(&fake, "a"), "a/i/d");
}

#[test]
fn a_metric_without_a_uuid_is_skipped() {
    let fake = Fake::start();
    let chart = fake.host("guid").context("a").instance("i");
    chart.stored_metric("moved").set_uuid(None);
    chart.stored_metric("d");
    assert_eq!(found(&fake, "a"), "a/i/d");
}

#[test]
fn one_possible_name_needs_no_walk_over_the_contexts() {
    let fake = two_hosts();
    let walks = |selector: &str| {
        let before = fake.calls("nd_agent_context_next");
        let result = found(&fake, selector);
        (result, fake.calls("nd_agent_context_next") - before)
    };
    assert_eq!(
        walks("{netdata_context=\"disk_io\"}"),
        ("disk_io/sda/reads".into(), 0)
    );
    assert_eq!(walks("{__name__=\"none.such\"}"), (String::new(), 0));
    // The Agent has no context with such an id.
    assert_eq!(
        walks("{netdata_context=\"disk_io\\x00\"}"),
        (String::new(), 0)
    );
    assert_eq!(
        walks("{netdata_context=\"\",__name__!=\"\"}"),
        (String::new(), 0)
    );
    // Two contexts of the first host and one of the second, and the two ends.
    assert_eq!(walks("disk_io"), ("disk_io/sda/reads".into(), 5));
    // The other matchers still hold.
    assert_eq!(
        walks("{netdata_context=\"disk_io\",__name__=\"disk.io\"}"),
        (String::new(), 0)
    );
}

#[test]
fn an_alias_is_made_only_when_it_can_match() {
    let fake = two_hosts();
    let made = |selector: &str| {
        let function = "prometheus_rrdlabels_sanitize_name";
        let before = fake.calls(function);
        found(&fake, selector);
        fake.calls(function) - before
    };
    assert_eq!(made("none"), 0);
    assert_eq!(made("{__name__=\"system_cpu\",__name__=\"none\"}"), 0);
    // Both hosts have this context.
    assert_eq!(made("system_cpu"), 2);
    // What these accept is not known before.
    assert_eq!(made("{__name__!=\"none\"}"), 3);
    assert_eq!(made("{__name__=~\"none\"}"), 3);
}

#[test]
fn labels_of_a_chart_are_read_only_for_a_dimension_that_can_match() {
    let fake = Fake::start();
    let context = fake.host("guid").context("a");
    let chart = context.instance("i").set_label_state(LabelState::Stored);
    chart.stored_metric("d").set_name("D");
    context
        .instance("empty")
        .set_label_state(LabelState::Stored);
    for selector in [
        "{netdata_dimension_id=\"x\",l=\"\"}",
        "{netdata_dimension_name=~\"x|y\",l=\"\"}",
        "{netdata_chart_id=\"x\",l=\"\"}",
        "{netdata_chart_id=\"empty\",l=\"\"}",
    ] {
        assert_eq!(found(&fake, selector), "", "{selector}");
    }
    assert_eq!(fake.calls("nd_agent_instance_read"), 0);
    assert_eq!(found(&fake, "a"), "a/i/d");
    assert_eq!(fake.calls("nd_agent_instance_load_labels"), 1);
}

#[test]
fn a_rejected_chart_does_not_ask_the_storage() {
    let fake = two_hosts();
    request(&fake, "guid-1", |request| {
        assert_eq!(
            request.find(COUNTING, "{core=\"x\"}", short).unwrap(),
            [""; 0]
        );
        assert_eq!(fake.calls("nd_agent_series_open"), 0);
        // One look at each chart that is not rejected before, whatever the number of its dimensions.
        assert_eq!(fake.calls("nd_agent_instance_label"), 3);
        assert_eq!(fake.calls("nd_agent_instance_read"), 0);
    });
}

#[test]
fn a_chart_is_asked_for_single_labels_after_a_rejected_one() {
    // The selector, the charts that it finds, and how often one label and all labels are read. Of the charts a to f, c
    // and d have the kind "x".
    for (selector, expected, looks, reads) in [
        ("{kind=\"x\"}", "c d", 4, 3),
        ("{kind=\"x\",chart=\"d\"}", "d", 7, 2),
        ("{kind=~\".+\"}", "a b c d e f", 1, 6),
        ("{kind=\"x\",netdata_units=\"no\"}", "", 6, 2),
        ("{netdata_units=\"no\"}", "", 0, 6),
        ("{netdata_context=\"k\"}", "a b c d e f", 0, 6),
    ] {
        let fake = Fake::start();
        let context = fake.host("guid").context("k");
        for id in ["a", "b", "c", "d", "e", "f"] {
            let kind = if "cd".contains(id) { "x" } else { "y" };
            let chart = context.instance(id);
            chart.set_labels(&[("kind", kind), ("chart", id)]);
            chart.stored_metric("m");
        }
        let expected: Vec<_> = expected.split_whitespace().collect();
        let expected: Vec<_> = expected.iter().map(|id| format!("k/{id}/m")).collect();
        assert_eq!(found(&fake, selector), expected.join(" "), "{selector}");
        let calls =
            ["nd_agent_instance_label", "nd_agent_instance_read"].map(|name| fake.calls(name));
        assert_eq!(calls, [looks, reads], "{selector}");
    }
}

#[test]
fn labels_that_change_after_the_look_at_one_count() {
    for (after, expected) in [("y", ""), ("x", "k/i/m")] {
        let fake = Fake::start();
        let chart = fake.host("guid").context("k").instance("i");
        chart.set_labels(&[("kind", "x")]).stored_metric("m");
        fake.before("nd_agent_instance_read", 1, move || {
            chart.set_labels(&[("kind", after)]);
        });
        assert_eq!(found(&fake, "{kind=\"x\"}"), expected);
        assert_eq!(fake.calls("nd_agent_instance_label"), 1);
    }
}

#[test]
fn labels_that_cannot_be_loaded_fail_the_request() {
    let fake = Fake::start();
    let chart = fake.host("guid").context("a").instance("i");
    chart
        .set_label_state(LabelState::LoadFails)
        .stored_metric("d");
    let expected = failure("cannot load archived chart labels into contexts");
    assert_eq!(find_in(&fake, "", "a"), Err(expected));
    assert_eq!(
        find_in(&fake, "", "{netdata_dimension_id=\"x\"}"),
        Ok(vec![])
    );
}

#[test]
fn a_stop_ends_the_load_of_labels() {
    let fake = Fake::start();
    let chart = fake.host("guid").context("a").instance("i");
    chart
        .set_label_state(LabelState::Stored)
        .set_labels(&[("x", "y")])
        .stored_metric("d");
    let stopped = Err(StorageError::Interrupted(Interrupted::Cancelled));
    assert_eq!(
        stopped_before(&fake, "", "nd_agent_instance_load_labels", "a"),
        stopped
    );
    // A later request loads them.
    assert_eq!(found(&fake, "{x=\"y\"}"), "a/i/d");
}

/// What a selector finds when another thread stops the request at this call.
fn stopped_before(
    fake: &Fake,
    host: &str,
    function: &str,
    selector: &str,
) -> Result<Vec<String>, StorageError> {
    request(fake, host, |request| {
        let stop = std::ptr::from_ref(request.stop);
        // SAFETY: the action runs during this request, or never.
        fake.before(function, 1, move || {
            unsafe { &*stop }.store(true, Ordering::Relaxed)
        });
        request.find(COUNTING, selector, short)
    })
}

#[test]
fn a_stop_ends_the_search_at_every_level() {
    for (host, function) in [
        ("", "nd_agent_host_entry_next"),
        ("guid-1", "nd_agent_host_pin"),
        ("guid-1", "nd_agent_context_next"),
        ("guid-1", "nd_agent_instance_next"),
        ("guid-1", "nd_agent_metric_next"),
    ] {
        let fake = two_hosts();
        let stopped = Err(StorageError::Interrupted(Interrupted::Cancelled));
        let found = stopped_before(&fake, host, function, "{core=\"none\"}");
        assert_eq!(found, stopped, "{function}");
    }
}

#[test]
fn the_time_of_the_request_ends_the_search() {
    let fake = two_hosts();
    request(&fake, "", |request| {
        let mut control = request.control();
        control.deadline = Some(Instant::now() + Duration::from_millis(20));
        let account = QueryAccounting::default();
        let provider = crate::http::Store::provider(&request.store, COUNTING, &account);
        let query = provider.open(ALL_TIME, &control).unwrap();
        fake.host("guid-2").set_state(HostState::Busy);
        let selection = SelectionRequest {
            matchers: &matchers("none_such"),
            bounds: ALL_TIME,
        };
        let mut selection = query.select(selection, &control).unwrap();
        // The search waits for the second host.
        let result = selection.next(&control).map(|series| series.is_some());
        assert_eq!(
            result,
            Err(StorageError::Interrupted(Interrupted::Deadline))
        );
        let result = provider.open(ALL_TIME, &control).map(|_| ());
        assert_eq!(
            result,
            Err(StorageError::Interrupted(Interrupted::Deadline))
        );
    });
}

#[test]
fn a_host_that_is_not_ready_is_awaited() {
    for state in [HostState::Busy, HostState::Loading] {
        for host in ["", "guid-1"] {
            let fake = two_hosts();
            let first = fake.host("guid-1").set_state(state);
            fake.before("nd_agent_host_pin", 4, move || {
                first.set_state(HostState::Ready);
            });
            assert_eq!(
                find_in(&fake, host, "disk_io").unwrap(),
                ["disk_io/sda/reads"]
            );
        }
    }
}

#[test]
fn a_host_that_could_not_load_fails_the_request_also_when_a_matcher_excludes_it() {
    let fake = two_hosts();
    fake.host("guid-2").set_state(HostState::LoadFailed);
    let expected = Err(failure("initial host metadata load is unavailable"));
    assert_eq!(find_in(&fake, "", "{netdata_host_id=\"guid-1\"}"), expected);
    assert_eq!(find_in(&fake, "guid-2", "disk_io"), expected);
    assert_eq!(
        find_in(&fake, "guid-1", "disk_io").unwrap(),
        ["disk_io/sda/reads"]
    );
}

#[test]
fn the_walk_goes_on_after_a_host_that_was_removed() {
    for state in [HostState::Ready, HostState::Busy] {
        for again in [false, true] {
            let fake = Fake::start();
            for guid in ["a", "b", "c"] {
                fake.host(guid)
                    .context("x")
                    .instance(guid)
                    .stored_metric("d");
            }
            let b = fake.host("b").set_state(state);
            let world = std::ptr::from_ref(&fake);
            // The second pin is that of `b`. When it is busy, the walk waits for it.
            fake.before(
                "nd_agent_host_pin",
                if state == HostState::Busy { 3 } else { 2 },
                move || {
                    assert!(b.remove());
                    if again {
                        // SAFETY: the action runs during the search below.
                        let fake = unsafe { &*world };
                        fake.host("b")
                            .context("x")
                            .instance("new")
                            .stored_metric("d");
                    }
                },
            );
            let expected = if again {
                "x/a/d x/c/d x/new/d"
            } else {
                "x/a/d x/c/d"
            };
            assert_eq!(found(&fake, "x"), expected, "{state:?}");
        }
    }
}

#[test]
fn the_only_host_of_a_request_is_looked_up_once_more_when_it_was_removed() {
    let fake = Fake::start();
    let old = fake.host("a");
    old.context("x").instance("old").stored_metric("d");
    let world = std::ptr::from_ref(&fake);
    fake.before("nd_agent_host_pin", 1, move || {
        assert!(old.remove());
        // SAFETY: the action runs during the search below.
        let fake = unsafe { &*world };
        fake.host("a")
            .context("x")
            .instance("new")
            .stored_metric("d");
    });
    assert_eq!(find_in(&fake, "a", "x").unwrap(), ["x/new/d"]);

    let host = fake.host("a");
    fake.before("nd_agent_host_pin", 1, move || assert!(host.remove()));
    assert_eq!(find_in(&fake, "a", "x").unwrap(), [""; 0]);
}

#[test]
fn an_unknown_host_has_no_series() {
    let fake = two_hosts();
    for guid in ["guid-3", "guid-1\0"] {
        assert_eq!(find_in(&fake, guid, "disk_io").unwrap(), [""; 0]);
    }
}

#[test]
fn a_time_range_without_a_second_has_no_series_and_no_walk() {
    let fake = two_hosts();
    let bounds = TimeBounds {
        start_ms: 1001,
        end_ms: 1999,
    };
    request(&fake, "", |request| {
        request.query(COUNTING, bounds, |query| {
            let request = SelectionRequest {
                matchers: &[],
                bounds,
            };
            let control = crate::storage::Control::default();
            let mut selection = query.select(request, &control).unwrap();
            assert!(selection.next(&control).unwrap().is_none());
        });
    });
    assert_eq!(fake.calls("nd_agent_host_entry_next"), 0);
}

#[test]
fn a_stop_ends_what_is_left_after_a_series_was_found() {
    let fake = two_hosts();
    let stopped = || Err::<(), _>(StorageError::Interrupted(Interrupted::Cancelled));
    request(&fake, "", |request| {
        request.query(COUNTING, ALL_TIME, |query| {
            let control = request.control();
            let select = SelectionRequest {
                matchers: &matchers("{netdata_context=\"system.cpu\"}"),
                bounds: ALL_TIME,
            };
            let mut selection = query.select(select, &control).unwrap();
            let series = selection.next(&control).unwrap().unwrap();
            assert!(series.vector_cursor(ALL_TIME, &control).is_ok());
            request.stop.store(true, Ordering::Relaxed);
            // Not even the same series under its second name.
            assert_eq!(selection.next(&control).map(|_| ()), stopped());
            assert_eq!(
                series.vector_cursor(ALL_TIME, &control).map(|_| ()),
                stopped()
            );
            assert_eq!(query.select(select, &control).map(|_| ()), stopped());
        });
    });
}

/// Selectors of one query, whose series all stay open. `then` runs after the first one.
fn one_after_the_other<const N: usize>(
    fake: &Fake,
    selectors: [&str; N],
    then: impl FnOnce(),
) -> [Vec<(String, String)>; N] {
    request(fake, "", |request| {
        request.query(COUNTING, ALL_TIME, |query| {
            let control = request.control();
            let select = |selector| {
                let request = SelectionRequest {
                    matchers: &matchers(selector),
                    bounds: ALL_TIME,
                };
                let mut selection = query.select(request, &control).unwrap();
                let mut found = Vec::new();
                while let Some(series) = selection.next(&control).unwrap() {
                    found.push(series);
                }
                found
            };
            let mut then = Some(then);
            let found = selectors.map(|selector| {
                let found = select(selector);
                if let Some(then) = then.take() {
                    then();
                }
                found
            });
            found.map(|found| {
                let show = |series: &_| (short(series), all_labels(series));
                found.iter().map(show).collect()
            })
        })
    })
}

#[test]
fn all_selectors_of_a_query_see_the_labels_of_the_first() {
    let fake = two_hosts();
    let host = fake.host("guid-1");
    let chart = host.context("system.cpu").instance("cpu1");
    let selector = "{__name__=\"system.cpu\",core=\"cpu1\",netdata_host_label_zone=\"a\",\
                    netdata_host_name=\"first\",netdata_units=\"%\",netdata_dimension_name=\"User\"}";
    let [first, second] = one_after_the_other(&fake, [selector; 2], move || {
        host.set_labels(&[("zone", "b")]).set_name("other");
        chart.set_labels(&[("core", "7")]).set_units("x");
        chart.metric("user").set_name("other").set_uuid(None);
    });
    assert_eq!(first.len(), 1);
    assert_eq!(first, second);
    // The next request sees the change.
    assert_eq!(found(&fake, selector), "");
    assert_eq!(
        found(&fake, "{core=\"7\",netdata_units=\"x\"}")
            .split(' ')
            .count(),
        2
    );
}

#[test]
fn a_later_selector_matches_what_the_query_remembers() {
    for (second, expected) in [
        (
            "{core=\"cpu0\",__name__=\"system.cpu\"}",
            vec!["user", "system"],
        ),
        ("{core=\"new\"}", vec![]),
        ("{netdata_dimension_name=\"new\"}", vec![]),
        (
            "{netdata_dimension_name=\"User\",core!=\"\",__name__=\"system.cpu\"}",
            vec!["user", "user"],
        ),
    ] {
        let fake = two_hosts();
        let chart = fake.host("guid-1").context("system.cpu").instance("cpu1");
        let [_, found] = one_after_the_other(&fake, ["system_cpu", second], move || {
            chart.set_labels(&[("core", "new")]);
            chart.metric("user").set_name("new");
        });
        let dimensions: Vec<_> = found
            .iter()
            .map(|(series, _)| series.rsplit('/').next().unwrap())
            .collect();
        assert_eq!(dimensions, expected, "{second}");
    }
}

#[test]
fn what_no_series_uses_any_more_is_not_remembered() {
    let fake = two_hosts();
    let chart = fake.host("guid-1").context("system.cpu").instance("cpu0");
    request(&fake, "", |request| {
        request.query(COUNTING, ALL_TIME, |query| {
            let control = request.control();
            let count = |selector| {
                let request = SelectionRequest {
                    matchers: &matchers(selector),
                    bounds: ALL_TIME,
                };
                let mut selection = query.select(request, &control).unwrap();
                let mut count = 0;
                while selection.next(&control).unwrap().is_some() {
                    count += 1;
                }
                count
            };
            assert_eq!(count("{core=\"cpu0\"}"), 4);
            chart.set_labels(&[("core", "7")]);
            assert_eq!((count("{core=\"cpu0\"}"), count("{core=\"7\"}")), (0, 4));
        });
    });
}

#[test]
fn a_search_keeps_no_dimension_that_it_has_passed() {
    let fake = Fake::start();
    let chart = fake.host("guid").context("a.b").instance("i");
    for id in 0..5 {
        chart.stored_metric(&id.to_string());
    }
    let open = || fake.calls("nd_agent_series_open") - fake.calls("nd_agent_series_close");
    let found = request(&fake, "", |request| {
        request.find(COUNTING, "{netdata_context=\"a.b\"}", |_| {
            open().to_string()
        })
    });
    assert_eq!(found.unwrap(), ["1"; 10]);
}

#[test]
fn a_chart_that_was_created_again_is_another_chart() {
    let fake = Fake::start();
    let context = fake.host("guid").context("a");
    context
        .instance("i")
        .set_labels(&[("age", "old")])
        .stored_metric("d");
    let [first, second] = one_after_the_other(&fake, ["a"; 2], move || {
        context.instance("i").delete();
        context
            .instance("i")
            .set_labels(&[("age", "new")])
            .stored_metric("d");
    });
    assert!(first[0].1.starts_with("__name__=a,age=old,"), "{first:?}");
    assert!(second[0].1.starts_with("__name__=a,age=new,"), "{second:?}");
}

/// A chart with these dimensions and the context to which it moves, which comes later in a search.
fn moving_chart(fake: &Fake, dimensions: &'static [&str]) -> impl Fn() + use<> {
    let uuid = |id: &str| Some([id.as_bytes()[0]; 16]);
    let host = fake.host("guid");
    let (old, new) = (host.context("a"), host.context("b"));
    let old = old.instance("i");
    for id in dimensions {
        old.metric(id).set_uuid(uuid(id));
        old.stored_metric(id);
    }
    move || {
        for id in dimensions {
            old.metric(id).set_uuid(None);
            new.instance("i").metric(id).set_uuid(uuid(id));
        }
    }
}

#[test]
fn a_chart_that_moves_during_a_search_is_found_once() {
    let selector = "{netdata_chart_id=\"i\"}";
    // It moves before the search gets the first dimension, before the second one, and before the end of the chart.
    for (step, expected) in [(1, "b/i/d b/i/e"), (2, "a/i/d b/i/e"), (3, "a/i/d a/i/e")] {
        let fake = Fake::start();
        let moves = moving_chart(&fake, &["d", "e"]);
        fake.before("nd_agent_metric_next", step, moves);
        assert_eq!(found(&fake, selector), expected, "{step}");
        assert_eq!(found(&fake, selector), "b/i/d b/i/e", "{step}");
    }
}

#[test]
fn the_same_uuid_on_another_host_is_another_series() {
    let fake = Fake::start();
    for host in ["guid-1", "guid-2"] {
        let metric = fake.host(host).context("a").instance("i").metric("d");
        metric.set_uuid(Some([7; 16]));
        fake.host(host)
            .context("a")
            .instance("i")
            .stored_metric("d");
    }
    assert_eq!(found(&fake, "a"), "a/i/d a/i/d");
}

#[test]
fn each_selector_finds_a_chart_that_moved_between_them() {
    let fake = Fake::start();
    let moves = moving_chart(&fake, &["d", "e"]);
    let [first, second] = one_after_the_other(&fake, ["{netdata_chart_id=\"i\"}"; 2], moves);
    assert_eq!(first.len(), 2);
    // Under its old context, because the query knows it so.
    assert_eq!(first, second);
}

#[test]
fn a_chart_that_a_query_knows_in_two_contexts_is_found_once() {
    let fake = Fake::start();
    let moves = moving_chart(&fake, &["d", "e"]);
    let selectors = [
        "{netdata_context=\"a\"}",
        "{netdata_context=\"b\"}",
        "{netdata_chart_id=\"i\"}",
    ];
    let [old, new, any] = one_after_the_other(&fake, selectors, moves);
    assert_eq!((old.len(), new.len()), (2, 2));
    assert_eq!(any, old);
}

#[test]
fn a_query_opens_a_host_once_while_its_series_live() {
    let fake = two_hosts();
    let host = fake.host("guid-1");
    let before = fake.calls("nd_agent_host_pin");
    let [first, second] = one_after_the_other(&fake, ["disk_io"; 2], move || {
        // A second pin would now have to wait.
        host.set_state(HostState::Busy);
    });
    assert_eq!(first, second);
    // The second host has no series, so it is opened by each selector.
    assert_eq!(fake.calls("nd_agent_host_pin") - before, 3);
}

#[test]
fn the_dimensions_of_a_chart_have_the_labels_of_one_moment() {
    let fake = Fake::start();
    let chart = fake
        .host("guid")
        .context("a")
        .instance("i")
        .set_labels(&[("v", "1")]);
    chart.stored_metric("d");
    chart.stored_metric("e");
    // The step to the second dimension.
    fake.before("nd_agent_metric_next", 2, move || {
        chart.set_labels(&[("v", "2")]).set_name("other");
    });
    let labels = request(&fake, "", |request| {
        request.find(COUNTING, "a", |series| {
            label(series, b"v") + &label(series, b"netdata_chart_name")
        })
    });
    assert_eq!(labels.unwrap(), ["1i", "1i"]);
}

#[test]
fn the_figures_count_what_the_search_looked_at() {
    let fake = two_hosts();
    // visited, admitted, selected contexts; visited, selected instances; visited, selected metrics; aliases
    for (selector, expected) in [
        ("{netdata_dimension_id!=\"\"}", [3, 3, 3, 4, 4, 6, 6, 5]),
        ("system_cpu", [3, 2, 2, 3, 3, 5, 5, 5]),
        ("{__name__=\"system.cpu\"}", [2, 2, 2, 3, 3, 5, 5, 0]),
        ("{__name__=\"none.such\"}", [0; 8]),
        // A host that does not match: nothing in it is looked at.
        ("{netdata_host_id=\"guid-2\"}", [1, 1, 1, 1, 1, 1, 1, 1]),
        // The id decides without a look at the dimensions, the labels need the first one.
        ("{netdata_chart_id=\"sda\"}", [3, 3, 1, 4, 1, 1, 1, 0]),
        ("{core=\"cpu1\"}", [3, 3, 1, 4, 1, 5, 2, 2]),
        ("{netdata_dimension_id=\"reads\"}", [3, 3, 1, 4, 1, 6, 1, 0]),
    ] {
        let usage = request(&fake, "", |request| {
            request.find(COUNTING, selector, short).unwrap();
            request.store.usage.get().selection
        });
        let [
            visited,
            admitted,
            selected,
            instances,
            charts,
            metrics,
            series,
            aliases,
        ] = expected;
        let expected = SelectionUsage {
            contexts_visited: visited,
            contexts_admitted: admitted,
            contexts_selected: selected,
            instances_visited: instances,
            instances_selected: charts,
            metrics_visited: metrics,
            metrics_selected: series,
            aliases_emitted: aliases,
            ..SelectionUsage::default()
        };
        assert_eq!(format!("{usage:?}"), format!("{expected:?}"), "{selector}");
    }
    let usage = request(&fake, "", |request| {
        request
            .find(Reading::default(), "system_cpu", short)
            .unwrap();
        request.store.usage.get().selection
    });
    assert_eq!(
        format!("{usage:?}"),
        format!("{:?}", SelectionUsage::default())
    );
}

/// Any selector finds, in the same order, what a check of all labels of all series finds.
#[test]
fn a_search_finds_what_a_check_of_all_series_finds() {
    let mut random = Random::new(7);
    let mut hits = 0;
    for round in 0..300 {
        let fake = Fake::start();
        let words = ["", "a", "b", "a.b", "a_b", "é", "___"];
        let ids = ["a", "b", "a.b", "a_b", "é", "___"];
        let keys = [
            "a",
            "b",
            "netdata_a",
            "netdata_host_label_a",
            "__name__",
            "netdata_context",
        ];
        let labels = |random: &mut Random| -> Vec<(&str, &str)> {
            let keys = keys.into_iter().filter(|_| random.below(2) == 0);
            let keys: Vec<_> = keys.collect();
            keys.into_iter()
                .map(|key| (key, random.pick(&words)))
                .collect()
        };
        for guid in ["a", "b"] {
            let host = fake.host(guid).set_name(random.pick(&words));
            host.set_labels(&labels(&mut random));
            for _ in 0..random.below(4) {
                let context = host.context(random.pick(&ids));
                for _ in 0..random.below(3) {
                    let chart = context.instance(random.pick(&ids));
                    chart.set_labels(&labels(&mut random));
                    chart
                        .set_name(random.pick(&words))
                        .set_units(random.pick(&words));
                    for _ in 0..random.below(3) {
                        chart
                            .stored_metric(random.pick(&ids))
                            .set_name(random.pick(&words));
                    }
                }
            }
        }
        for _ in 0..20 {
            let names = [
                "__name__",
                "netdata_context",
                "netdata_host_id",
                "netdata_host_name",
                "netdata_host_label_a",
                "netdata_host_label_netdata_a",
                "netdata_chart_id",
                "netdata_chart_name",
                "netdata_units",
                "netdata_dimension_id",
                "netdata_dimension_name",
                "netdata_chart_label_netdata_a",
                "netdata_chart_label___name__",
                "netdata_chart_label_a",
                "netdata_other",
                "a",
                "b",
            ];
            let mut parts = Vec::new();
            for _ in 0..random.below(4) {
                let (name, kind) = (random.pick(&names), random.pick(&["=", "!=", "=~", "!~"]));
                let value = if kind.contains('~') {
                    random.pick(&["", "a", ".*", ".+", "a.b", "a|b", "_+"])
                } else {
                    random.pick(&words)
                };
                parts.push(format!("{name}{kind}\"{value}\""));
            }
            // The parser wants a matcher that refuses the empty value.
            parts.push("netdata_context!=\"\"".into());
            let selector = format!("{{{}}}", parts.join(","));
            let actual = request(&fake, "", |request| {
                request.find(COUNTING, &selector, all_labels)
            });
            let matchers = matchers(&selector);
            let all = "{netdata_context!=\"\"}";
            let expected = request(&fake, "", |request| {
                request.find(COUNTING, all, |series| {
                    let labels: Vec<LabelRef<'_>> = (0..series.label_count())
                        .map(|at| series.label(at))
                        .collect();
                    let matches = matches_checked(&labels, &matchers, None);
                    if matches {
                        all_labels(series)
                    } else {
                        String::new()
                    }
                })
            });
            let expected: Vec<_> = expected
                .unwrap()
                .into_iter()
                .filter(|series| !series.is_empty())
                .collect();
            hits += expected.len();
            assert_eq!(actual.unwrap(), expected, "round {round}: {selector}");
        }
    }
    assert!(hits > 5_000, "{hits}");
}
