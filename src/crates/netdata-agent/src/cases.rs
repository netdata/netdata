// SPDX-License-Identifier: GPL-3.0-or-later
//! What the Agent and its fake must both do. `cargo test` runs these cases on the fake Agent, and a test inside the
//! real Agent runs the same ones on real data (feature `agent-tests`). A fake that differs from the Agent fails one of
//! the two.
//!
//! A case uses the public API only. What the API cannot do, such as deleting a chart, a case asks for with a step, and
//! the C side of the Agent's tests does it: see `CasesStep` in `sys/cases.rs`, which also describes the data.
//!
//! A case fails with a panic, whose message goes to the standard error as for each panic. [`run`] catches it and
//! returns the [`Outcome`], which the caller reports. During a panic the handles are given back, so the next case can
//! run.
pub(crate) mod storage;

use crate::{
    Agent, Context, Host, Instance, Interrupted, Labels, LabelsError, Metric, Stop, Text,
    Unavailable, prometheus_name,
    sys::cases::{CasesStep as Step, nd_agent_cases_step},
};
use std::{
    collections::HashSet,
    panic::{AssertUnwindSafe, catch_unwind},
    sync::atomic::AtomicBool,
    time::Instant,
};
use storage::*;

/// The GUID of the host that the cases make.
pub(crate) const GUID: &str = "ca5e0000-0000-4000-8000-000000000001";

/// How a case ended.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum Outcome {
    /// It is as it should be.
    Passed,
    /// It is not, and the standard error has the reason.
    Failed,
    /// There is no case with this name.
    Unknown,
}

type Case = fn(Agent);

macro_rules! cases {
    ($($(#[$about:meta])* $name:ident,)*) => {
        const CASES: &[(&str, Case)] = &[$((stringify!($name), $name as Case),)*];

        /// One test for each case, on the fake Agent.
        #[cfg(test)]
        mod on_the_fake {
            use super::*;

            $(#[test]
            fn $name() {
                let fake = crate::fake::Fake::start();
                assert_eq!(run(fake.agent(), stringify!($name)), Outcome::Passed);
            })*
        }
    };
}

cases! {
    a_walk_finds_the_host_once,
    a_host_is_found_by_its_guid,
    an_open_host_is_not_removed,
    a_host_that_is_removed_now_is_busy,
    a_host_opens_when_its_contexts_are_loaded,
    a_replaced_host_is_another_one,
    a_host_has_a_name_and_labels,
    walks_keep_the_order,
    a_context_is_found_by_its_id,
    a_walk_goes_on_from_a_deleted_metric,
    a_walk_meets_what_is_added,
    a_metric_alone_keeps_its_parents,
    keys_are_equal_for_the_same_instance,
    an_instance_has_texts,
    more_labels_than_expected_are_read,
    one_label_is_asked_by_its_name,
    a_text_stays_after_a_change,
    labels_are_loaded_when_they_are_read,
    labels_are_loaded_when_one_is_asked,
    a_stop_ends_the_load_of_labels,
    labels_can_fail_to_load,
    a_deleted_context_stays_for_who_holds_an_instance,
    a_metric_has_a_uuid_a_name_and_a_kind,
    a_metric_without_a_uuid_has_no_info,
    the_flag_for_no_data_is_seen_at_each_level,
    names_of_the_prometheus_exporter,
    a_new_counter_is_read_from_anywhere,
    an_old_counter_is_read_from_anywhere,
    a_series_has_two_cursors,
    a_group_has_two_series,
    cursors_of_a_new_counter_take_turns,
    cursors_of_an_old_counter_take_turns,
    a_cursor_of_a_new_counter_is_asked_far_then_near,
    a_cursor_of_an_old_counter_is_asked_far_then_near,
    a_new_counter_goes_on_after_a_skip,
    an_old_counter_goes_on_after_a_skip,
    a_counter_that_restarts_goes_on_after_a_skip,
    a_late_cursor_of_a_new_counter,
    a_late_cursor_of_an_old_counter,
    a_late_cursor_of_a_counter_that_restarts,
    a_late_cursor_of_a_counter_in_both_formats,
    a_new_counter_is_released_to_each_place,
    an_old_counter_is_released_to_each_place,
    a_counter_that_goes_down_is_released_to_each_place,
    a_counter_that_is_turned_up_is_released_to_each_place,
    a_counter_in_both_formats_is_released_to_each_place,
    a_counter_that_restarts_is_released_to_each_place,
    cursors_side_by_side_do_not_disturb_each_other,
    a_release_after_a_replay_goes_into_the_window,
    a_release_after_a_replay_goes_to_the_next_page,
    a_finer_tier_without_the_end_of_a_coarse_slot_keeps_its_interval,
    two_releases_before_a_hole_lose_nothing,
    a_page_goes_with_its_last_sample,
    a_page_goes_with_its_last_sample_when_only_the_ends_are_kept,
    samples_are_given_up_while_they_are_read,
    samples_are_given_up_while_only_the_ends_are_kept,
    a_stop_leaves_the_page_that_is_there,
    a_new_counter_ends_at_a_damaged_slot,
    an_old_counter_ends_at_a_damaged_slot,
    the_cost_of_a_new_counter,
    the_cost_of_an_old_counter,
    the_cost_of_a_gauge,
    one_tier_can_be_asked_for,
    a_coarse_tier_is_chosen_when_it_is_fine_enough,
    a_coarse_tier_is_chosen_until_it_is_too_old,
    a_fine_tier_serves_the_end_of_a_coarse_one,
    a_coarse_tier_with_another_cadence_before_is_not_chosen,
    a_window_holds_its_pages,
    a_window_holds_the_pages_of_its_ends,
    a_replay_goes_on_after_a_hole,
    an_empty_slot_ends_what_is_read_at_once,
    a_replay_goes_over_the_end_of_a_coarse_slot,
    a_counter_goes_over_three_tiers,
    a_sum_of_no_samples_is_not_an_empty_slot,
    random_calls_agree_with_one_plain_read,
}

/// The names of all cases.
pub fn names() -> impl Iterator<Item = &'static str> {
    CASES.iter().map(|(name, _)| *name)
}

/// Runs one case. It makes its own data before, and removes it afterwards.
pub fn run(agent: Agent, name: &str) -> Outcome {
    let Some((_, case)) = CASES.iter().find(|(known, _)| *known == name) else {
        return Outcome::Unknown;
    };
    let passed = catch_unwind(AssertUnwindSafe(|| {
        step(Step::Make);
        case(agent);
    }))
    .is_ok();
    // A handle that the case left open keeps the host, and this fails.
    let removed = catch_unwind(|| step(Step::Remove)).is_ok();
    if passed && removed {
        Outcome::Passed
    } else {
        Outcome::Failed
    }
}

fn can(step: Step) -> bool {
    // SAFETY: the cases are called with an `Agent`, so this thread may work on its data and holds no lock.
    unsafe { nd_agent_cases_step(step, 0) }
}

/// Takes a page of `native` out of the page cache, if no cursor holds it.
fn can_evict(page: u32) -> bool {
    // SAFETY: as in `can`.
    unsafe { nd_agent_cases_step(Step::EvictPage, page) }
}

#[track_caller]
fn step(step: Step) {
    assert!(can(step), "the step {step:?} is not possible");
}

#[track_caller]
fn open(agent: Agent) -> Host {
    let host = agent.host(GUID.as_bytes()).expect("the host is known");
    host.open().expect("the host opens")
}

#[track_caller]
fn main_context(agent: Agent) -> Context {
    let context = open(agent).context(b"cases.main");
    context.expect("the context is known")
}

#[track_caller]
fn instance(agent: Agent, id: &str) -> Instance {
    let mut instances = main_context(agent).instances();
    let found = instances.find(|instance| instance.id() == id.as_bytes());
    found.expect("the instance is known")
}

#[track_caller]
fn metric(agent: Agent, id: &str) -> Metric {
    let mut metrics = instance(agent, "cases.live").metrics();
    let found = metrics.find(|metric| metric.id() == id.as_bytes());
    found.expect("the metric is known")
}

fn ids<T>(items: impl Iterator<Item = T>, id: impl Fn(&T) -> &[u8]) -> Vec<String> {
    items.map(|item| text(id(&item))).collect()
}

fn text(bytes: &[u8]) -> String {
    String::from_utf8_lossy(bytes).into_owned()
}

fn value(labels: &Labels, name: &str) -> Option<String> {
    let label = labels
        .iter()
        .find(|label| label.name.as_bytes() == name.as_bytes());
    label.map(|label| text(label.value.as_bytes()))
}

#[track_caller]
fn assert_names_differ(labels: &Labels) {
    let names: HashSet<_> = labels.iter().map(|label| label.name.as_bytes()).collect();
    assert_eq!(names.len(), labels.len());
    assert!(!names.contains(&b""[..]));
}

fn a_walk_finds_the_host_once(agent: Agent) {
    let mut hosts = agent.hosts();
    let found = hosts.by_ref().filter(|host| host.guid() == GUID.as_bytes());
    assert_eq!(found.count(), 1);
    assert!(hosts.next().is_none(), "a walk does not begin again");
}

fn a_host_is_found_by_its_guid(agent: Agent) {
    let entry = agent.host(GUID.as_bytes()).expect("the host is known");
    assert_eq!(entry.guid(), GUID.as_bytes());
    assert_eq!(open(agent).guid(), GUID.as_bytes());

    let with_nul = format!("{GUID}\0");
    for unknown in [
        "",
        "ca5e",
        "ca5e0000-0000-4000-8000-000000000002",
        &with_nul,
    ] {
        assert!(agent.host(unknown.as_bytes()).is_none(), "{unknown:?}");
    }
}

fn an_open_host_is_not_removed(agent: Agent) {
    let first = open(agent);
    let second = open(agent);
    let clone = first.clone();
    drop(first);
    assert!(!can(Step::Remove));
    drop(second);
    assert!(!can(Step::Remove));
    assert_eq!(clone.guid(), GUID.as_bytes());
    let entry = agent.host(GUID.as_bytes()).expect("the host is known");
    drop(clone);
    step(Step::Remove);
    assert_eq!(entry.open().err(), Some(Unavailable::Gone));
    assert_eq!(entry.guid(), GUID.as_bytes());
    assert!(agent.host(GUID.as_bytes()).is_none());
}

fn a_host_that_is_removed_now_is_busy(agent: Agent) {
    let entry = agent.host(GUID.as_bytes()).expect("the host is known");
    step(Step::BeginRemoval);
    let busy = entry.open().err();
    step(Step::EndRemoval);
    assert_eq!(busy, Some(Unavailable::Busy));
    assert!(entry.open().is_ok());
}

fn a_host_opens_when_its_contexts_are_loaded(agent: Agent) {
    let entry = agent.host(GUID.as_bytes()).expect("the host is known");
    step(Step::ContextsLoading);
    assert_eq!(entry.open().err(), Some(Unavailable::Busy));
    step(Step::ContextsFailed);
    assert_eq!(entry.open().err(), Some(Unavailable::LoadFailed));
    // A host that did not open is not held.
    step(Step::ContextsLoaded);
    step(Step::BeginRemoval);
    step(Step::EndRemoval);
    assert!(entry.open().is_ok());
}

fn a_replaced_host_is_another_one(agent: Agent) {
    let mut hosts = agent.hosts();
    let old = hosts.find(|host| host.guid() == GUID.as_bytes());
    let old = old.expect("the walk finds the host");
    step(Step::Replace);
    assert_eq!(old.open().err(), Some(Unavailable::Gone));
    assert_eq!(old.guid(), GUID.as_bytes());

    let new = hosts.find(|host| host.guid() == GUID.as_bytes());
    let new = new.expect("the walk goes on and meets the new host");
    let host = new.open().expect("the new host opens");
    assert_eq!(host.contexts().count(), 2);
}

fn a_host_has_a_name_and_labels(agent: Agent) {
    let host = open(agent);
    assert_eq!(host.name().as_bytes(), b"cases");
    let labels = host.labels();
    assert_eq!(value(&labels, "site").as_deref(), Some("lab"));
    assert_eq!(value(&labels, "rack").as_deref(), Some("7"));
    assert_names_differ(&labels);
}

fn walks_keep_the_order(agent: Agent) {
    let host = open(agent);
    let contexts = ids(host.contexts(), Context::id);
    assert_eq!(contexts, ["cases.main", "cases.other"]);
    let instances = ids(main_context(agent).instances(), Instance::id);
    assert_eq!(instances, ["cases.live", "cases.plain", "cases.archived"]);

    let mut metrics = instance(agent, "cases.live").metrics();
    assert_eq!(ids(metrics.by_ref(), Metric::id), ["up", "level", "share"]);
    assert!(metrics.next().is_none(), "a walk does not begin again");
}

fn a_context_is_found_by_its_id(agent: Agent) {
    let host = open(agent);
    let context = host.context(b"cases.other").expect("the context is known");
    assert_eq!(context.id(), b"cases.other");
    assert_eq!(context.host().guid(), GUID.as_bytes());
    for unknown in [
        &b""[..],
        b"cases",
        b"cases_other",
        b"cases.other\0",
        b"cases.other\0x",
    ] {
        assert!(
            host.context(unknown).is_none(),
            "{}",
            unknown.escape_ascii()
        );
    }
}

fn a_walk_goes_on_from_a_deleted_metric(agent: Agent) {
    let live = instance(agent, "cases.live");
    let mut metrics = live.metrics();
    let up = metrics.next().expect("a metric");
    step(Step::DeleteMetric);
    assert_eq!(ids(metrics, Metric::id), ["level", "share"]);
    assert_eq!(up.id(), b"up");
    assert_eq!(ids(live.metrics(), Metric::id), ["level", "share"]);
}

fn a_walk_meets_what_is_added(agent: Agent) {
    let mut metrics = instance(agent, "cases.live").metrics();
    let share = metrics.nth(2).expect("a metric");
    assert_eq!(share.id(), b"share");
    step(Step::AddMetric);
    assert_eq!(ids(metrics.by_ref(), Metric::id), ["late"]);
    assert!(metrics.next().is_none());
}

fn a_metric_alone_keeps_its_parents(agent: Agent) {
    let level = metric(agent, "level");
    assert!(!can(Step::Remove));
    let instance = level.instance();
    assert_eq!(instance.id(), b"cases.live");
    assert_eq!(instance.context().id(), b"cases.main");
    assert_eq!(instance.context().host().guid(), GUID.as_bytes());
}

fn keys_are_equal_for_the_same_instance(agent: Agent) {
    let live = instance(agent, "cases.live");
    let again = instance(agent, "cases.live");
    let plain = instance(agent, "cases.plain");
    assert_eq!(live.key(), again.key());
    assert_ne!(live.key(), plain.key());
}

fn an_instance_has_texts(agent: Agent) {
    let info = instance(agent, "cases.live").info();
    assert_eq!(info.name.as_bytes(), b"cases.live_name");
    assert_eq!(info.title.as_bytes(), b"A live chart");
    assert_eq!(info.units.as_bytes(), b"things/s");

    let plain = instance(agent, "cases.plain");
    let info = plain.info();
    assert_eq!(info.name.as_bytes(), b"cases.plain");
    assert_eq!(info.units.as_bytes(), b"");
    let (again, _) = plain.read(&Stop::never()).expect("the labels");
    assert_eq!(again.units, info.units, "the empty text is equal to itself");
    assert_eq!(again.name, info.name, "equal texts are one");
    assert_ne!(info.name, info.units);
}

fn more_labels_than_expected_are_read(agent: Agent) {
    let live = instance(agent, "cases.live");
    let (info, labels) = live.read(&Stop::never()).expect("the labels");
    assert_eq!(info.name.as_bytes(), b"cases.live_name");
    assert_eq!(info.title.as_bytes(), b"A live chart");
    assert_eq!(info.units.as_bytes(), b"things/s");
    for at in 0..40 {
        let expected = format!("v{at:02}");
        assert_eq!(value(&labels, &format!("l{at:02}")), Some(expected));
    }
    assert_names_differ(&labels);
}

fn one_label_is_asked_by_its_name(agent: Agent) {
    let live = instance(agent, "cases.live");
    let label = |name: &[u8]| live.label(name, &Stop::never()).expect("the labels");
    let (_, labels) = live.read(&Stop::never()).expect("the labels");
    assert!(labels.len() >= 40);
    for all in labels.iter() {
        assert_eq!(label(all.name.as_bytes()), all.value);
    }
    // All bytes of the name count, and no other ones.
    for name in [&b""[..], b"l0", b"l000", b"L00", b"l00\0", b"v00"] {
        assert_eq!(label(name).as_bytes(), b"", "{name:?}");
    }
    assert_eq!(label(&b"l00x"[..3]).as_bytes(), b"v00");
    step(Step::ChangeTexts);
    assert_eq!(label(b"l00").as_bytes(), b"new");
}

fn a_text_stays_after_a_change(agent: Agent) {
    let live = instance(agent, "cases.live");
    let (old, labels) = live.read(&Stop::never()).expect("the labels");
    step(Step::ChangeTexts);
    let copy: Text = old.name.clone();
    drop(old);
    assert_eq!(copy.as_bytes(), b"cases.live_name");
    assert_eq!(value(&labels, "l00").as_deref(), Some("v00"));

    let (new, labels) = live.read(&Stop::never()).expect("the labels");
    assert_eq!(new.name.as_bytes(), b"cases.live_new");
    assert_eq!(new.title.as_bytes(), b"A new title");
    assert_eq!(new.units.as_bytes(), b"other");
    assert_eq!(value(&labels, "l00").as_deref(), Some("new"));
    assert_names_differ(&labels);
    assert_eq!(live.id(), b"cases.live");
}

fn labels_are_loaded_when_they_are_read(agent: Agent) {
    let archived = instance(agent, "cases.archived");
    for _ in 0..2 {
        let (_, labels) = archived.read(&Stop::never()).expect("the labels");
        assert_eq!(value(&labels, "place").as_deref(), Some("shelf"));
    }
}

fn labels_are_loaded_when_one_is_asked(agent: Agent) {
    let archived = instance(agent, "cases.archived");
    let flag = AtomicBool::new(true);
    let cancelled = archived.label(b"place", &Stop::new(&flag, None)).err();
    let expected = LabelsError::Interrupted(Interrupted::Cancelled);
    assert_eq!(cancelled, Some(expected));
    for _ in 0..2 {
        let place = archived
            .label(b"place", &Stop::never())
            .expect("the labels");
        assert_eq!(place.as_bytes(), b"shelf");
    }
}

fn a_stop_ends_the_load_of_labels(agent: Agent) {
    let archived = instance(agent, "cases.archived");
    let flag = AtomicBool::new(true);
    let cancelled = archived.read(&Stop::new(&flag, None)).err();
    let expected = LabelsError::Interrupted(Interrupted::Cancelled);
    assert_eq!(cancelled, Some(expected));

    let flag = AtomicBool::new(false);
    let late = archived.read(&Stop::new(&flag, Some(Instant::now()))).err();
    let expected = LabelsError::Interrupted(Interrupted::Deadline);
    assert_eq!(late, Some(expected));

    let (_, labels) = archived
        .read(&Stop::never())
        .expect("a later call tries again");
    assert_eq!(value(&labels, "place").as_deref(), Some("shelf"));
}

fn labels_can_fail_to_load(agent: Agent) {
    let archived = instance(agent, "cases.archived");
    step(Step::BreakLabels);
    for _ in 0..2 {
        assert_eq!(
            archived.read(&Stop::never()).err(),
            Some(LabelsError::Failed)
        );
        assert_eq!(
            archived.label(b"place", &Stop::never()).err(),
            Some(LabelsError::Failed)
        );
    }
    let live = instance(agent, "cases.live");
    assert!(
        live.read(&Stop::never()).is_ok(),
        "labels in memory need no database"
    );
}

fn a_deleted_context_stays_for_who_holds_an_instance(agent: Agent) {
    let host = open(agent);
    let mut contexts = host.contexts();
    let archived = instance(agent, "cases.archived");
    let old = archived.metrics().next().expect("a metric");
    assert_eq!(contexts.next().expect("a context").id(), b"cases.main");
    step(Step::DeleteContext);
    assert!(host.context(b"cases.main").is_none());
    assert_eq!(ids(host.contexts(), Context::id), ["cases.other"]);
    assert_eq!(ids(contexts, Context::id), ["cases.other"]);

    // The load follows the instance to its context, and so does each release. Whether there still are labels does not
    // matter here.
    let _ = archived.read(&Stop::never());
    assert_eq!(archived.context().id(), b"cases.main");
    drop(archived);
    assert_eq!(old.instance().id(), b"cases.archived");
    assert_eq!(old.id(), b"old");
}

fn a_metric_has_a_uuid_a_name_and_a_kind(agent: Agent) {
    let (up, level) = (metric(agent, "up"), metric(agent, "level"));
    assert_eq!(
        (up.is_counter(), level.is_counter()),
        (Some(true), Some(false))
    );
    // Its samples are percentages, and they do not add up.
    let share = metric(agent, "share");
    assert_eq!(share.is_counter(), Some(false));
    assert!(!share.info().expect("a UUID").counter);
    let up = up.info().expect("a UUID");
    let level = level.info().expect("a UUID");
    assert_eq!((up.name.as_bytes(), up.counter), (&b"Up"[..], true));
    assert_eq!(
        (level.name.as_bytes(), level.counter),
        (&b"Level"[..], false)
    );
    assert_ne!(up.uuid, level.uuid);
}

fn a_metric_without_a_uuid_has_no_info(agent: Agent) {
    let level = metric(agent, "level");
    step(Step::TakeUuid);
    assert!(level.info().is_none());
    assert_eq!(level.is_counter(), None);
    assert!(metric(agent, "up").info().is_some());
}

fn the_flag_for_no_data_is_seen_at_each_level(agent: Agent) {
    let up = metric(agent, "up");
    let flags = |metric: &Metric| {
        let instance = metric.instance();
        let context = instance.context();
        [
            metric.seen_without_data(),
            instance.seen_without_data(),
            context.seen_without_data(),
        ]
    };
    assert_eq!(flags(&up), [false; 3]);
    step(Step::MarkWithoutData);
    assert_eq!(flags(&up), [true; 3]);
    assert!(!metric(agent, "level").seen_without_data());
    assert!(!instance(agent, "cases.plain").seen_without_data());
}

fn names_of_the_prometheus_exporter(_: Agent) {
    for (name, expected) in [
        (&b"system.cpu"[..], &b"system_cpu"[..]),
        (b"already_right:1", b"already_right:1"),
        (b"a b-c/d\\e", b"a_b_c_d_e"),
        (b"a..b", b"a__b"),
        (b".a.", b"_a_"),
        (b" \t\x01a b ", b"a_b_"),
        ("caf\u{e9}".as_bytes(), b"caf_"),
        ("\u{65e5}\u{672c}x\u{1f600}".as_bytes(), b"__x_"),
        (b"a\xe6\x97", b"a_"),
        (b"a\x97\x97b", b"a__b"),
        (b"\x7fa\x7f", b"a_"),
        (b"___", b""),
        (b"...", b""),
        ("\u{e9}".as_bytes(), b""),
        (b"  ", b""),
        (b"", b""),
        (b"a\0b", b""),
    ] {
        let name_there = prometheus_name(name);
        assert_eq!(text(&name_there), text(expected), "{}", name.escape_ascii());
    }
}
