// SPDX-License-Identifier: GPL-3.0-or-later
//! The function of `sys::cases`: the data of the cases, made in the fake Agent.
use super::{FakeHost, HostState, LabelState, StoredPage, StoredSlot, c_string, with};
use crate::{
    cases::{
        GUID,
        storage::{BASE, COST_POINTS, PAGE, POINTS, TIERS_END, is_empty, starts_again},
    },
    sys::cases::CasesStep,
};

fn host() -> FakeHost {
    FakeHost::find_or_add(GUID)
}

fn make() {
    let labels: Vec<_> = (0..40)
        .map(|at| (format!("l{at:02}"), format!("v{at:02}")))
        .collect();
    let labels: Vec<_> = labels
        .iter()
        .map(|(name, value)| (&**name, &**value))
        .collect();

    let host = host().set_name("cases");
    host.set_labels(&[("site", "lab"), ("rack", "7")]);

    let main = host.context("cases.main");
    let live = main.instance("cases.live");
    live.set_name("cases.live_name")
        .set_title("A live chart")
        .set_units("things/s")
        .set_labels(&labels);
    live.metric("up").set_name("Up").set_counter(true);
    live.metric("level").set_name("Level");
    live.metric("share").set_name("Share");
    main.instance("cases.plain").metric("one");
    let archived = main.instance("cases.archived");
    archived
        .set_labels(&[("place", "shelf")])
        .set_label_state(LabelState::Stored);
    archived.metric("old");
    host.context("cases.other")
        .instance("cases.second")
        .metric("one");
}

/// The slots of the seconds 1 to `last` on pages of `size` slots. `is_new` says for a second whether its page has the
/// start of the counter.
fn pages(
    last: i64,
    size: i64,
    slot: impl Fn(i64) -> StoredSlot,
    is_new: impl Fn(i64) -> bool,
) -> Vec<StoredPage> {
    let mut counter = 0.0;
    let firsts = (1..=last).step_by(size as usize);
    firsts
        .map(|first| {
            let start = is_new(first).then_some(counter);
            let slots: Vec<_> = (first..first + size).map(&slot).collect();
            if start.is_some() {
                for slot in &slots {
                    counter = if slot.reset { 0.0 } else { counter } + slot.sum.unwrap_or(0.0);
                }
            }
            StoredPage {
                first: BASE + first,
                cadence: 1,
                start,
                slots,
            }
        })
        .collect()
}

fn add_samples(host: FakeHost) {
    let chart = host.context("cases.samples").instance("cases.samples");
    let two = |_| StoredSlot::number(2.0);
    let small = |name, slot: &dyn Fn(i64) -> StoredSlot, is_new: &dyn Fn(i64) -> bool| {
        let metric = chart.metric(name).set_counter(true);
        metric.set_pages(0, pages(POINTS, PAGE, slot, is_new));
    };
    small("native", &two, &|_| true);
    small("legacy", &two, &|_| false);
    small("legacy_negative", &|_| StoredSlot::number(-2.0), &|_| false);
    small("mixed", &two, &|second| second > 16);
    let restarts = |second| match second {
        69 | 73 => StoredSlot {
            reset: true,
            ..if second == 69 {
                two(second)
            } else {
                StoredSlot::empty()
            }
        },
        _ => two(second),
    };
    small("reset_gap", &restarts, &|_| true);

    for (name, is_new) in [("partial_native", true), ("partial_legacy", false)] {
        let slot = |second| StoredSlot {
            sum: Some(20.0),
            count: if second == 40 { 0 } else { 10 },
            reset: false,
            bad: is_new && second == 40,
        };
        let page = StoredPage {
            first: BASE + 10,
            cadence: 10,
            start: is_new.then_some(0.0),
            slots: [10, 20, 30, 40].map(slot).to_vec(),
        };
        let metric = chart.metric(name).set_counter(true);
        metric.set_pages(1, vec![page]);
    }

    let coarse = StoredSlot {
        sum: Some(10.0),
        count: 10,
        ..StoredSlot::empty()
    };
    let page = |first, cadence, slots| StoredPage {
        first: BASE + first,
        cadence,
        start: None,
        slots,
    };
    let fine = [(52, 4), (62, 2), (70, 2)];
    let fine = fine.map(|(first, count)| page(first, 1, vec![StoredSlot::number(1.0); count]));
    let seam = chart.metric("seam").set_counter(true);
    seam.set_pages(1, vec![page(10, 10, vec![coarse; 6])]);
    seam.set_pages(0, fine.to_vec());

    for (name, is_new) in [
        ("cost_native", true),
        ("cost_legacy", false),
        ("cost_gauge", false),
    ] {
        let metric = chart.metric(name).set_counter(name != "cost_gauge");
        metric.set_pages(0, pages(COST_POINTS, COST_POINTS, two, |_| is_new));
    }

    let one = |_| StoredSlot::number(1.0);
    let threes = |first, cadence: u32, count| {
        let slot = StoredSlot {
            sum: Some(3.0 * f64::from(cadence)),
            count: cadence,
            ..StoredSlot::empty()
        };
        page(first, cadence, vec![slot; count])
    };
    for (name, coarse) in [
        ("tiers", vec![threes(30, 10, 4)]),
        ("changed", vec![threes(30, 5, 3), threes(50, 10, 2)]),
    ] {
        for (kind, is_counter) in [("gauge", false), ("counter", true)] {
            let metric = chart.metric(&format!("{name}_{kind}"));
            metric
                .set_counter(is_counter)
                .set_pages(0, pages(TIERS_END, TIERS_END, one, |_| false))
                .set_pages(1, coarse.clone());
        }
    }

    for name in ["empty_gauge", "empty_native", "empty_legacy"] {
        let metric = chart.metric(name).set_counter(name != "empty_gauge");
        let is_new = name == "empty_native";
        let slot = |second| StoredSlot {
            reset: starts_again(second, is_new),
            ..if is_empty(second) {
                StoredSlot::empty()
            } else {
                StoredSlot::number((1 + second % 5) as f64)
            }
        };
        metric.set_pages(0, pages(COST_POINTS, COST_POINTS, slot, |_| is_new));
    }

    let slots = |value: f64, count: u32| StoredSlot {
        sum: Some(value * f64::from(count)),
        count,
        ..StoredSlot::empty()
    };
    for (name, start) in [("boundary_native", Some(0.0)), ("boundary_legacy", None)] {
        let coarse = StoredPage {
            start,
            ..page(10, 10, vec![slots(2.0, 10); 6])
        };
        let fine = [(52, 56), (57, 64), (65, 72), (73, 80), (81, 88), (89, 90)];
        let fine = fine.map(|(first, last)| StoredPage {
            start: start.map(|_| (first - 52) as f64 * 3.0),
            ..page(first, 1, vec![slots(3.0, 1); (last - first + 1) as usize])
        });
        let metric = chart.metric(name).set_counter(true);
        metric
            .set_pages(1, vec![coarse])
            .set_pages(0, fine.to_vec());
    }

    let coarsest = StoredPage {
        start: Some(0.0),
        ..page(30, 30, vec![slots(1.0, 30); 3])
    };
    let metric = chart.metric("three_tiers").set_counter(true);
    metric
        .set_pages(2, vec![coarsest])
        .set_pages(1, vec![page(70, 10, vec![slots(-1.0, 10); 6])])
        .set_pages(0, vec![page(102, 1, vec![slots(-1.0, 1); 29])]);

    let means = (1..=40).map(|at| match at {
        _ if at % 11 == 0 => StoredSlot::empty(),
        _ => StoredSlot {
            count: if at % 7 == 0 { 0 } else { 10 },
            ..slots(f64::from(at), 10)
        },
    });
    let metric = chart.metric("mean_gauge");
    metric.set_pages(1, vec![page(10, 10, means.collect())]);

    let seconds = (1..=200).filter(|second| second % 50 <= 40);
    let samples: Vec<_> = seconds
        .map(|second| (BASE + second, Some(second as f64)))
        .collect();
    chart.metric("holes_gauge").set_samples(&samples);
}

fn remove() -> bool {
    let there = with(|state| state.find(None, &c_string(GUID)).is_some());
    !there || host().remove()
}

agent_functions! { cases:
    fn nd_agent_cases_step(step: CasesStep, page: u32) -> bool {
        match step {
            CasesStep::Make => {
                let removed = remove();
                make();
                return removed;
            }
            CasesStep::Remove => return remove(),
            CasesStep::Replace => {
                if !remove() {
                    return false;
                }
                make();
                return true;
            }
            _ => {}
        }
        let host = host();
        let main = host.context("cases.main");
        let live = main.instance("cases.live");
        match step {
            CasesStep::Make | CasesStep::Remove | CasesStep::Replace => unreachable!("done"),
            CasesStep::BeginRemoval => {
                host.set_state(HostState::Busy);
            }
            CasesStep::ContextsLoading => {
                host.set_state(HostState::Loading);
            }
            CasesStep::ContextsFailed => {
                host.set_state(HostState::LoadFailed);
            }
            CasesStep::EndRemoval | CasesStep::ContextsLoaded => {
                host.set_state(HostState::Ready);
            }
            CasesStep::DeleteContext => main.delete(),
            CasesStep::DeleteMetric => live.metric("up").delete(),
            CasesStep::AddMetric => {
                live.metric("late");
            }
            CasesStep::ChangeTexts => {
                live.set_name("cases.live_new")
                    .set_title("A new title")
                    .set_units("other")
                    .set_labels(&[("l00", "new")]);
            }
            CasesStep::BreakLabels => {
                main.instance("cases.archived").set_label_state(LabelState::LoadFails);
            }
            CasesStep::MarkWithoutData => {
                main.set_seen_without_data(true);
                live.set_seen_without_data(true);
                live.metric("up").set_seen_without_data(true);
            }
            CasesStep::TakeUuid => {
                live.metric("level").set_uuid(None);
            }
            CasesStep::AddSamples => add_samples(host),
            CasesStep::EvictPage => {
                let samples = host.context("cases.samples").instance("cases.samples");
                return !samples.metric("native").holds_page(page as usize);
            }
        }
        true
    }
}
