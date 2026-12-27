// SPDX-License-Identifier: GPL-3.0-or-later
//! The descriptions of the metrics.
use super::request::{request, text};
use crate::agent::Description;
use netdata_agent::fake::{Fake, HostState};
use netdata_promql_engine::storage::{Interrupted, StorageError};
use std::{
    sync::atomic::Ordering,
    time::{Duration, Instant},
};

/// `name type help unit` of each description.
fn describe(fake: &Fake, host: &str, metric: &str) -> Result<Vec<String>, StorageError> {
    request(fake, host, |request| {
        let mut rows = Vec::new();
        let control = request.control();
        request
            .store
            .describe(metric.as_bytes(), &control, &mut |row| {
                rows.push([row.name, row.kind, row.help, row.unit].map(text).join(" "));
            })?;
        Ok(rows)
    })
}

fn agent() -> Fake {
    let fake = Fake::start();
    let context = fake.host("guid-1").context("system.io");
    let chart = context.instance("sda").set_title("Disk").set_units("KiB/s");
    chart.metric("reads").set_counter(true);
    chart.metric("depth");
    context.instance("sdb").set_title("Other").metric("depth");
    fake.host("guid-2")
        .context("up")
        .instance("i")
        .set_title("Up")
        .metric("d")
        .set_counter(true);
    fake
}

#[test]
fn a_description_has_both_names_and_each_type_of_a_chart() {
    let fake = agent();
    let io = [
        "system.io counter Disk KiB/s",
        "system.io gauge Disk KiB/s",
        "system_io counter Disk KiB/s",
        "system_io gauge Disk KiB/s",
        "system.io gauge Other ",
        "system_io gauge Other ",
    ];
    let up = "up counter Up ";
    let all: Vec<_> = io.into_iter().chain([up]).collect();
    assert_eq!(describe(&fake, "", "").unwrap(), all);
    assert_eq!(describe(&fake, "guid-1", "").unwrap(), io);
    assert_eq!(describe(&fake, "", "up").unwrap(), [up]);
    assert_eq!(
        describe(&fake, "", "system.io").unwrap(),
        [io[0], io[1], io[4]]
    );
    assert_eq!(
        describe(&fake, "", "system_io").unwrap(),
        [io[2], io[3], io[5]]
    );
    assert_eq!(describe(&fake, "", "none").unwrap(), [""; 0]);
    assert_eq!(describe(&fake, "guid-3", "").unwrap(), [""; 0]);
    // No labels, and nothing of a metric but its type.
    assert_eq!(fake.calls("nd_agent_instance_read"), 0);
    assert_eq!(fake.calls("nd_agent_metric_read"), 0);
}

#[test]
fn charts_with_the_same_description_give_it_once() {
    let fake = Fake::start();
    let context = fake.host("guid").context("up");
    for (id, title, units, counter) in [
        ("1", "Up", "s", true),
        ("2", "Up", "s", true),
        ("3", "Up", "s", false),
        ("4", "Up", "ms", false),
        ("5", "Down", "ms", false),
        ("6", "Down", "ms", false),
        ("7", "Up", "s", true),
    ] {
        let chart = context.instance(id).set_title(title).set_units(units);
        chart.metric("d").set_counter(counter);
    }
    fake.host("guid")
        .context("up_2")
        .instance("1")
        .set_title("Up")
        .set_units("s")
        .metric("d")
        .set_counter(true);
    assert_eq!(
        describe(&fake, "", "").unwrap(),
        [
            "up counter Up s",
            "up gauge Up s",
            "up gauge Up ms",
            "up gauge Down ms",
            "up counter Up s",
            "up_2 counter Up s",
        ]
    );
}

#[test]
fn a_wanted_name_costs_little_in_other_contexts() {
    let fake = agent();
    let costs = |metric: &str| {
        let functions = [
            "nd_agent_context_next",
            "prometheus_rrdlabels_sanitize_name",
        ];
        let before = functions.map(|function| fake.calls(function));
        let rows = describe(&fake, "", metric).unwrap().len();
        let [walked, named] = functions.map(|function| fake.calls(function));
        (rows, walked - before[0], named - before[1])
    };
    // Only an exact name has a dot, so there is nothing to walk over.
    assert_eq!(costs("system.io").1, 0);
    assert_eq!(costs("none.such"), (0, 0, 0));
    // A context of each host, and the two ends.
    assert_eq!(costs("system_io"), (3, 4, 1));
    assert_eq!(costs("up"), (1, 4, 1));
    assert_eq!(costs("none"), (0, 4, 0));
}

#[test]
fn what_was_seen_without_data_has_no_description() {
    let fake = agent();
    let context = fake.host("guid-1").context("system.io");
    let (first, second) = (context.instance("sda"), context.instance("sdb"));
    let rows = |count| assert_eq!(describe(&fake, "guid-1", "system.io").unwrap().len(), count);
    rows(3);
    first.metric("reads").set_seen_without_data(true);
    rows(2);
    first.metric("depth").set_uuid(None);
    rows(1);
    second.set_seen_without_data(true);
    rows(0);
    second.set_seen_without_data(false);
    context.set_seen_without_data(true);
    rows(0);
}

#[test]
fn hosts_delay_and_fail_the_descriptions() {
    let fake = agent();
    let host = fake.host("guid-1").set_state(HostState::Loading);
    fake.before("nd_agent_host_pin", 3, move || {
        host.set_state(HostState::Ready);
    });
    assert_eq!(describe(&fake, "", "").unwrap().len(), 7);
    let host = fake.host("guid-1");
    fake.before("nd_agent_host_pin", 1, move || assert!(host.remove()));
    assert_eq!(describe(&fake, "", "").unwrap().len(), 1);
    fake.host("guid-2").set_state(HostState::LoadFailed);
    let error = StorageError::Provider(b"initial host metadata load is unavailable".into());
    assert_eq!(describe(&fake, "", "none"), Err(error));
}

#[test]
fn a_stop_ends_the_descriptions_at_every_level() {
    let levels = [
        "nd_agent_host_entry_next",
        "nd_agent_context_next",
        "nd_agent_instance_next",
        "nd_agent_metric_next",
        "nd_agent_instance_info",
    ];
    for (level, function) in levels.into_iter().enumerate() {
        let fake = agent();
        let result = request(&fake, "", |request| {
            let stop = std::ptr::from_ref(request.stop);
            // SAFETY: the action runs during this request, or never.
            fake.before(function, 1, move || {
                unsafe { &*stop }.store(true, Ordering::Relaxed)
            });
            let visit = &mut |_: Description<'_>| panic!("{function}");
            request.store.describe(b"", &request.control(), visit)
        });
        let stopped = Err(StorageError::Interrupted(Interrupted::Cancelled));
        assert_eq!(result, stopped, "{function}");
        for deeper in &levels[level + 1..] {
            assert_eq!(fake.calls(deeper), 0, "{function}: {deeper}");
        }
    }
}

#[test]
fn the_time_of_the_request_ends_the_descriptions() {
    let fake = agent();
    fake.host("guid-1").set_state(HostState::Busy);
    let result = request(&fake, "", |request| {
        let mut control = request.control();
        control.deadline = Some(Instant::now() + Duration::from_millis(20));
        request.store.describe(b"", &control, &mut |_| ())
    });
    assert_eq!(
        result,
        Err(StorageError::Interrupted(Interrupted::Deadline))
    );
}
