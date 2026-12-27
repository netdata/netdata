// SPDX-License-Identifier: GPL-3.0-or-later
//! What the list in `cases` cannot show: the order in which references go back, races, and the fake itself.
use crate::{
    Agent, Context, Interrupted, LabelsError, Stop, Text, Unavailable,
    fake::{Fake, FakeInstance, HostState, LabelState},
    sys::{
        self, Poll,
        contexts::{RRDCONTEXT_ACQUIRED, nd_agent_instance_load_labels},
    },
};
use std::{
    any::Any,
    collections::HashSet,
    ffi::c_void,
    fmt::Write,
    marker::PhantomData,
    mem,
    panic::{AssertUnwindSafe, catch_unwind},
    ptr,
    sync::atomic::{AtomicBool, Ordering},
    time::{Duration, Instant},
};

/// One host with one chart of two dimensions.
fn chart(fake: &Fake) -> FakeInstance {
    let chart = fake.host("guid").context("system.cpu").instance("cpu0");
    chart.metric("user");
    chart.metric("system");
    chart
}

fn first_context(agent: Agent) -> Context {
    let host = agent.host(b"guid").expect("the host is known").open();
    let context = host.expect("the host opens").contexts().next();
    context.expect("a context")
}

fn permutations(count: usize) -> Vec<Vec<usize>> {
    if count == 0 {
        return vec![vec![]];
    }
    let shorter = permutations(count - 1);
    let insert = |order: Vec<usize>| {
        (0..count).map(move |at| {
            let mut order = order.clone();
            order.insert(at, count - 1);
            order
        })
    };
    shorter.into_iter().flat_map(insert).collect()
}

#[test]
fn handles_may_be_dropped_in_any_order() {
    for order in permutations(6) {
        let fake = Fake::start();
        chart(&fake);
        let mut hosts = fake.agent().hosts();
        let host = hosts.next().expect("a host").open().expect("it opens");
        let context = host.contexts().next().expect("a context");
        let instance = context.instances().next().expect("an instance");
        let mut metrics = instance.metrics();
        let metric = metrics.next().expect("a metric");
        let mut handles: Vec<Option<Box<dyn Any>>> = vec![
            Some(Box::new(hosts)),
            Some(Box::new(host)),
            Some(Box::new(context)),
            Some(Box::new(instance)),
            Some(Box::new(metrics)),
            Some(Box::new(metric)),
        ];
        for at in &order {
            handles[*at] = None;
        }
        assert_eq!(fake.finish(), [""; 0], "{order:?}");
    }
}

#[test]
fn a_panic_in_a_walk_gives_everything_back() {
    let fake = Fake::start();
    chart(&fake).set_labels(&[("a", "1")]);
    let agent = fake.agent();
    let result = catch_unwind(AssertUnwindSafe(|| {
        for entry in agent.hosts() {
            let host = entry.open().expect("it opens");
            for instance in host.contexts().flat_map(|context| context.instances()) {
                let _read = instance.read(&Stop::never());
                for metric in instance.metrics() {
                    assert_ne!(metric.id(), b"system");
                }
            }
        }
    }));
    assert!(result.is_err());
    assert_eq!(fake.finish(), [""; 0]);
}

#[test]
fn a_forgotten_handle_only_keeps_its_host() {
    let fake = Fake::start();
    chart(&fake);
    mem::forget(first_context(fake.agent()));
    assert!(!fake.host("guid").remove());
    assert_eq!(
        fake.finish(),
        [
            "context \"system.cpu\" is still held at the end (1x)",
            "host \"guid\" is still held at the end (1x)",
        ]
    );
}

/// The example of the documentation of the crate.
#[test]
fn a_user_lists_all_charts() {
    fn charts(agent: Agent) -> String {
        let mut out = String::new();
        for entry in agent.hosts() {
            let Ok(host) = entry.open() else { continue };
            for chart in host.contexts().flat_map(|context| context.instances()) {
                let Ok((info, labels)) = chart.read(&Stop::never()) else {
                    continue;
                };
                let _ = writeln!(
                    out,
                    "{:?} of {:?} ({:?}):",
                    info.name,
                    host.name(),
                    info.units
                );
                for label in labels.iter() {
                    let _ = writeln!(out, "  {:?} = {:?}", label.name, label.value);
                }
            }
        }
        out
    }

    let fake = Fake::start();
    fake.host("starting").set_state(HostState::Loading);
    fake.host("guid").set_name("box");
    chart(&fake).set_units("%").set_labels(&[("core", "0")]);
    let main = fake.host("guid").context("system.cpu");
    main.instance("cpu1").set_label_state(LabelState::LoadFails);
    main.instance("cpu2");
    assert_eq!(
        charts(fake.agent()),
        "\"cpu0\" of \"box\" (\"%\"):\n  \"core\" = \"0\"\n\"cpu2\" of \"box\" (\"\"):\n"
    );
}

#[test]
fn a_host_can_get_ready_while_somebody_waits() {
    let fake = Fake::start();
    let host = fake.host("guid").set_state(HostState::Loading);
    fake.before("nd_agent_host_pin", 3, move || {
        host.set_state(HostState::Ready);
    });
    let entry = fake.agent().host(b"guid").expect("the host is known");
    assert_eq!(entry.open().err(), Some(Unavailable::Busy));
    assert_eq!(entry.open().err(), Some(Unavailable::Busy));
    assert!(entry.open().is_ok());
    assert_eq!(fake.calls("nd_agent_host_pin"), 3);
}

/// Gives `name0`=`value0` and so on to `set`.
fn many_labels(count: usize, set: impl FnOnce(&[(&str, &str)])) {
    let label = |at| (format!("name{at}"), format!("value{at}"));
    let labels: Vec<_> = (0..count).map(label).collect();
    let borrowed = labels.iter().map(|(name, value)| (&**name, &**value));
    set(&borrowed.collect::<Vec<_>>());
}

#[test]
fn labels_that_grow_while_they_are_read_are_complete() {
    let fake = Fake::start();
    let chart = chart(&fake);
    let host = fake.host("guid");
    many_labels(100, |labels| {
        chart.set_labels(labels);
        host.set_labels(labels);
    });
    fake.before("nd_agent_instance_read", 2, move || {
        many_labels(1000, |labels| {
            chart.set_labels(labels);
        });
    });
    fake.before("nd_agent_host_labels", 2, move || {
        many_labels(1000, |labels| {
            host.set_labels(labels);
        });
    });

    let context = first_context(fake.agent());
    let instance = context.instances().next().expect("an instance");
    let (_, labels) = instance.read(&Stop::never()).expect("the labels");
    assert_eq!(
        (labels.len(), fake.calls("nd_agent_instance_read")),
        (1000, 3)
    );
    let last = &labels[999];
    assert_eq!(last.name.as_bytes(), b"name999");
    assert_eq!(last.value.as_bytes(), b"value999");

    assert_eq!(context.host().labels().len(), 1000);
    assert_eq!(fake.calls("nd_agent_host_labels"), 3);
}

#[test]
fn only_read_loads_labels_and_only_when_they_are_stored() {
    const LOAD: &str = "nd_agent_instance_load_labels";
    let fake = Fake::start();
    let chart = chart(&fake).set_labels(&[("a", "1")]);
    let context = first_context(fake.agent());
    let instance = context.instances().next().expect("an instance");
    assert!(instance.read(&Stop::never()).is_ok());
    chart.set_label_state(LabelState::Stored);
    assert_eq!(instance.info().name.as_bytes(), b"cpu0");
    assert_eq!(fake.calls(LOAD), 0);

    // The chart gets another UUID right after the first load, so there is something to load again.
    fake.before("nd_agent_instance_read", 2, move || {
        chart.set_label_state(LabelState::Stored);
    });
    let (_, labels) = instance.read(&Stop::never()).expect("the labels");
    assert_eq!((labels.len(), fake.calls(LOAD)), (1, 2));
}

#[test]
fn a_stop_that_nobody_noticed_does_not_hide_a_failure() {
    let fake = Fake::start();
    chart(&fake).set_label_state(LabelState::LoadFails);
    let context = first_context(fake.agent());
    let instance = context.instances().next().expect("an instance");
    let flag = AtomicBool::new(false);
    let stop = Stop::new(&flag, None);
    assert_eq!(instance.read(&stop).err(), Some(LabelsError::Failed));
    flag.store(true, Ordering::Release);
    let stopped = LabelsError::Interrupted(Interrupted::Cancelled);
    assert_eq!(instance.read(&stop).err(), Some(stopped));
}

#[test]
fn the_first_interruption_stays() {
    let flag = AtomicBool::new(false);
    let later = Instant::now() + Duration::from_secs(3600);
    let stop = Stop::new(&flag, Some(later));
    assert_eq!((stop.check(), stop.interrupted()), (Ok(()), None));
    flag.store(true, Ordering::Release);
    assert_eq!(stop.interrupted(), None, "it does not look again");
    assert_eq!(stop.check(), Err(Interrupted::Cancelled));
    flag.store(false, Ordering::Release);
    assert_eq!(stop.check(), Err(Interrupted::Cancelled));
    assert_eq!(stop.interrupted(), Some(Interrupted::Cancelled));

    let stop = Stop::new(&flag, Some(Instant::now()));
    assert_eq!(stop.check(), Err(Interrupted::Deadline));
    flag.store(true, Ordering::Release);
    assert_eq!(stop.check(), Err(Interrupted::Deadline));
    assert_eq!(Stop::never().check(), Ok(()));
}

#[test]
fn c_asks_the_same_stop() {
    let flag = AtomicBool::new(false);
    let stop = Stop::new(&flag, None);
    let ask = || {
        let poll = stop.as_poll();
        // SAFETY: the function gets its own context, and `stop` lives.
        unsafe { (poll.go_on)(poll.context) }
    };
    assert!(ask());
    flag.store(true, Ordering::Release);
    assert!(!ask());
    assert_eq!(stop.interrupted(), Some(Interrupted::Cancelled));
}

#[test]
fn equal_texts_are_one_and_a_clone_is_a_reference() {
    let fake = Fake::start();
    chart(&fake).set_title("same").set_units("same");
    let instance = first_context(fake.agent()).instances().next();
    let info = instance.expect("an instance").info();
    assert_eq!(info.title, info.units);
    assert_ne!(info.title, info.name);
    let copy = info.title.clone();
    let texts: HashSet<Text> = [info.title, info.units, info.name, copy].into();
    assert_eq!(texts.len(), 2);
    assert!(texts.iter().any(|text| text.as_bytes() == b"same"));
    assert_eq!(fake.calls("string_dup"), 1);
}

/// What the fake says about a use of the raw functions. Each one is wrong on purpose.
fn faults(misuse: impl FnOnce(Agent)) -> Vec<String> {
    let fake = Fake::start();
    chart(&fake);
    misuse(fake.agent());
    fake.finish()
}

fn find_context(agent: Agent) -> (crate::Host, *mut RRDCONTEXT_ACQUIRED) {
    let host = agent.host(b"guid").expect("the host is known").open();
    let host = host.expect("the host opens");
    // SAFETY: the host is held, and the id ends with a NUL.
    let context =
        unsafe { sys::contexts::nd_agent_context_find(host.as_ptr(), c"system.cpu".as_ptr()) };
    (host, context)
}

#[test]
fn the_fake_refuses_a_second_release() {
    let found = faults(|agent| {
        let (_host, context) = find_context(agent);
        for _ in 0..2 {
            // SAFETY: the fake only looks up the address.
            unsafe { sys::contexts::rrdcontext_acquired_unref(context) };
        }
    });
    let expected = "rrdcontext_acquired_unref needs context \"system.cpu\", which is not held";
    assert_eq!(found, [expected]);
}

#[test]
fn the_fake_refuses_a_parent_before_its_child() {
    let found = faults(|agent| {
        let (host, context) = find_context(agent);
        drop(host);
        // SAFETY: the fake only looks up the address.
        unsafe { sys::contexts::rrdcontext_acquired_unref(context) };
    });
    assert_eq!(
        found,
        [
            "nd_agent_host_unpin gives back host \"guid\" before context \"system.cpu\"",
            "rrdcontext_acquired_unref needs host \"guid\", which is not held",
            "context \"system.cpu\" is still held at the end (1x)",
        ]
    );
}

#[test]
fn the_fake_refuses_what_it_does_not_know() {
    let found = faults(|agent| {
        let (host, context) = find_context(agent);
        let other = host.contexts().next().expect("a context");
        let instance = other.instances().next().expect("an instance");
        // SAFETY: the fake only looks up the addresses.
        unsafe {
            sys::contexts::rrdcontext_acquired_unref(context);
            sys::contexts::rrdcontext_acquired_unref(ptr::dangling_mut());
            sys::contexts::rrdmetric_acquired_unref(context.cast());
            sys::text::string_freez(context.cast());
        }
        drop((instance, other));
    });
    assert_eq!(
        found,
        [
            "rrdcontext_acquired_unref gets something that the Agent does not have",
            "rrdmetric_acquired_unref needs context \"system.cpu\", which is not held",
            "string_freez gets a text that is not held",
        ]
    );
}

#[test]
fn the_fake_refuses_a_call_under_a_lock() {
    let fake = Fake::start();
    let agent = fake.agent();
    let hosts = fake.locked("the lock of the hosts", || agent.hosts().count());
    assert_eq!(hosts, 0);
    assert_eq!(agent.hosts().count(), 0);
    let expected = "nd_agent_host_entry_next is called while the Agent holds the lock of the hosts";
    assert_eq!(fake.finish(), [expected]);
}

#[test]
fn the_fake_refuses_a_poll_that_uses_the_agent() {
    unsafe extern "C" fn walks(_: *mut c_void) -> bool {
        // SAFETY: this breaks the rule on purpose; the fake holds no real lock.
        unsafe { Agent::attach() }.hosts().next().is_none()
    }

    let found = faults(|agent| {
        let context = first_context(agent);
        let instance = context.instances().next().expect("an instance");
        let poll = Poll {
            context: ptr::null_mut(),
            go_on: walks,
            _stop: PhantomData,
        };
        // SAFETY: the instance is held, and the poll lives.
        assert!(!unsafe { nd_agent_instance_load_labels(instance.as_ptr(), &poll) });
    });
    let expected = |function| {
        format!("{function} is called while the Agent holds a statement of the database")
    };
    assert_eq!(
        found,
        ["nd_agent_host_entry_next", "rrdhost_acquired_release"].map(expected)
    );
}

#[test]
#[should_panic(expected = "context \"system.cpu\" is still held at the end (1x)")]
fn the_fake_fails_a_test_that_leaves_a_handle_open() {
    let fake = Fake::start();
    chart(&fake);
    mem::forget(first_context(fake.agent()));
}

#[test]
fn a_handle_may_go_back_after_the_fake_has_ended() {
    let fake = Fake::start();
    chart(&fake);
    let context = first_context(fake.agent());
    let open = fake.finish().len();
    drop(context);
    assert_eq!(open, 2);
    // The next one starts empty.
    assert_eq!(Fake::start().agent().hosts().count(), 0);
}
