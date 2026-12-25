// SPDX-License-Identifier: GPL-3.0-or-later
//! The functions of `sys::contexts`, and the contexts, instances and metrics that a test sets up.
use super::{
    Locked, Shared, gives,
    hosts::share_labels,
    objects::{Data, Kind, Object, Place},
    opaque, with,
};
use crate::sys::{
    Poll,
    contexts::{
        InstanceInfo, InstanceRead, MetricInfo, RRDCONTEXT_ACQUIRED, RRDINSTANCE_ACQUIRED,
        RRDMETRIC_ACQUIRED,
    },
    hosts::RRDHOST,
    text::STRING,
};
use std::{
    ffi::{CStr, c_char},
    mem::MaybeUninit,
    slice,
};

/// A context of the fake Agent.
#[derive(Clone, Copy)]
pub struct FakeContext(pub(super) Place);

/// An instance of the fake Agent.
#[derive(Clone, Copy)]
pub struct FakeInstance(Place);

/// A metric of the fake Agent.
#[derive(Clone, Copy)]
pub struct FakeMetric(pub(super) Place);

/// Where the labels of an instance are.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum LabelState {
    /// In memory.
    Loaded,
    /// In the database. Reading them loads them.
    Stored,
    /// In the database, which cannot be read.
    LoadFails,
}

impl FakeContext {
    /// The instance with this id. It is added when the context does not have it: named like its id, with no other text,
    /// no label and no metric.
    pub fn instance(self, id: &str) -> FakeInstance {
        FakeInstance(Place::find_or_add(Some(self.0), id, |state| {
            Data::Instance {
                name: state.share(id),
                title: None,
                units: None,
                labels: Vec::new(),
                label_state: LabelState::Loaded,
            }
        }))
    }

    /// Changes the flag that says that the context had no data.
    pub fn set_seen_without_data(self, yes: bool) -> Self {
        self.0.change(|object| object.seen_without_data = yes);
        self
    }

    /// Deletes the context with all instances. The ones that are held stay usable.
    pub fn delete(self) {
        self.0.delete();
    }
}

impl FakeInstance {
    /// The metric with this id. It is added when the instance does not have it: a gauge that is named like its id, with
    /// an own UUID.
    pub fn metric(self, id: &str) -> FakeMetric {
        FakeMetric(Place::find_or_add(Some(self.0), id, |state| {
            let mut uuid = [0; 16];
            uuid[8..].copy_from_slice(&(state.made + 1).to_be_bytes());
            Data::Metric {
                name: state.share(id),
                uuid: Some(uuid),
                counter: false,
            }
        }))
    }

    /// Changes the name.
    pub fn set_name(self, text: &str) -> Self {
        let text = with(|state| state.share(text));
        self.change(|name, _, _| *name = text)
    }

    /// Changes the title.
    pub fn set_title(self, text: &str) -> Self {
        let text = with(|state| state.share(text));
        self.change(|_, title, _| *title = text)
    }

    /// Changes the units.
    pub fn set_units(self, text: &str) -> Self {
        let text = with(|state| state.share(text));
        self.change(|_, _, units| *units = text)
    }

    /// Replaces all labels. This does not change where they are.
    pub fn set_labels(self, pairs: &[(&str, &str)]) -> Self {
        let pairs = share_labels(pairs);
        self.0.change(|object| *labels_of(object).0 = pairs);
        self
    }

    /// Changes where the labels are.
    pub fn set_label_state(self, new: LabelState) -> Self {
        self.0.change(|object| *labels_of(object).1 = new);
        self
    }

    /// Changes the flag that says that the instance had no data.
    pub fn set_seen_without_data(self, yes: bool) -> Self {
        self.0.change(|object| object.seen_without_data = yes);
        self
    }

    /// Deletes the instance with all metrics. The ones that are held stay usable.
    pub fn delete(self) {
        self.0.delete();
    }

    fn change(self, change: impl FnOnce(&mut Shared, &mut Shared, &mut Shared)) -> Self {
        self.0.change(|object| {
            let Data::Instance {
                name, title, units, ..
            } = &mut object.data
            else {
                unreachable!("this is an instance");
            };
            change(name, title, units);
        });
        self
    }
}

impl FakeMetric {
    /// Changes the name.
    pub fn set_name(self, text: &str) -> Self {
        let text = with(|state| state.share(text));
        self.change(|name, _, _| *name = text)
    }

    /// Changes the UUID. Without one the metric has no stored data.
    pub fn set_uuid(self, new: Option<[u8; 16]>) -> Self {
        self.change(|_, uuid, _| *uuid = new)
    }

    /// Makes the metric a counter or a gauge.
    pub fn set_counter(self, yes: bool) -> Self {
        self.change(|_, _, counter| *counter = yes)
    }

    /// Changes the flag that says that the metric had no data.
    pub fn set_seen_without_data(self, yes: bool) -> Self {
        self.0.change(|object| object.seen_without_data = yes);
        self
    }

    /// Deletes the metric. When it is held, it stays usable.
    pub fn delete(self) {
        self.0.delete();
    }

    fn change(self, change: impl FnOnce(&mut Shared, &mut Option<[u8; 16]>, &mut bool)) -> Self {
        self.0.change(|object| {
            let Data::Metric {
                name,
                uuid,
                counter,
            } = &mut object.data
            else {
                unreachable!("this is a metric");
            };
            change(name, uuid, counter);
        });
        self
    }
}

fn labels_of(object: &mut Object) -> (&mut Vec<(Shared, Shared)>, &mut LabelState) {
    let Data::Instance {
        labels,
        label_state,
        ..
    } = &mut object.data
    else {
        unreachable!("this is an instance");
    };
    (labels, label_state)
}

/// The next object below `parent`, or null.
fn next_below<P, T>(
    function: &str,
    (parent_kind, parent): (Kind, *mut P),
    (kind, after): (Kind, *mut T),
) -> *mut T {
    opaque(with(|state| {
        state
            .usable(function, parent_kind, parent)
            .then(|| state.next(function, Some(parent.addr()), kind, after))
            .flatten()
    }))
}

fn seen_without_data<T>(function: &str, kind: Kind, pointer: *const T) -> bool {
    with(|state| {
        state.usable(function, kind, pointer) && state.object(pointer.addr()).seen_without_data
    })
}

/// The texts of an instance, with a reference on each. The empty ones when the instance is not usable.
fn info(function: &str, instance: *mut RRDINSTANCE_ACQUIRED) -> InstanceInfo {
    with(|state| {
        let mut texts = [None, None, None];
        if state.usable(function, Kind::Instance, instance) {
            let Data::Instance {
                name, title, units, ..
            } = &state.object(instance.addr()).data
            else {
                unreachable!("this is an instance");
            };
            texts = [name.clone(), title.clone(), units.clone()];
        }
        let [name, title, units] = texts.map(|text| state.give(&text));
        InstanceInfo { name, title, units }
    })
}

agent_functions! { contexts:
    fn nd_agent_context_find(host: *mut RRDHOST, id: *const c_char) -> *mut RRDCONTEXT_ACQUIRED {
        // SAFETY: the caller gives a text with a NUL at the end.
        let id = unsafe { CStr::from_ptr(id) };
        opaque(with(|state| {
            if id.is_empty() {
                state.fault("nd_agent_context_find gets an empty id");
            }
            if !state.usable("nd_agent_context_find", Kind::Host, host) {
                return None;
            }
            let context = state.find(Some(host.addr()), &id.into());
            context.inspect(|context| state.object(*context).held += 1)
        }))
    }

    fn nd_agent_context_next(
        host: *mut RRDHOST,
        after: *mut RRDCONTEXT_ACQUIRED,
    ) -> *mut RRDCONTEXT_ACQUIRED {
        next_below("nd_agent_context_next", (Kind::Host, host), (Kind::Context, after))
    }

    fn nd_agent_instance_next(
        context: *mut RRDCONTEXT_ACQUIRED,
        after: *mut RRDINSTANCE_ACQUIRED,
    ) -> *mut RRDINSTANCE_ACQUIRED {
        next_below("nd_agent_instance_next", (Kind::Context, context), (Kind::Instance, after))
    }

    fn nd_agent_metric_next(
        instance: *mut RRDINSTANCE_ACQUIRED,
        after: *mut RRDMETRIC_ACQUIRED,
    ) -> *mut RRDMETRIC_ACQUIRED {
        next_below("nd_agent_metric_next", (Kind::Instance, instance), (Kind::Metric, after))
    }

    fn rrdcontext_acquired_unref(context: *mut RRDCONTEXT_ACQUIRED) {
        with(|state| state.release("rrdcontext_acquired_unref", Kind::Context, context));
    }

    fn rrdinstance_acquired_unref(instance: *mut RRDINSTANCE_ACQUIRED) {
        with(|state| state.release("rrdinstance_acquired_unref", Kind::Instance, instance));
    }

    fn rrdmetric_acquired_unref(metric: *mut RRDMETRIC_ACQUIRED) {
        with(|state| state.release("rrdmetric_acquired_unref", Kind::Metric, metric));
    }

    fn nd_agent_context_id(context: *const RRDCONTEXT_ACQUIRED) -> *const c_char {
        with(|state| state.id("nd_agent_context_id", Kind::Context, context))
    }

    fn nd_agent_instance_id(instance: *const RRDINSTANCE_ACQUIRED) -> *const c_char {
        with(|state| state.id("nd_agent_instance_id", Kind::Instance, instance))
    }

    fn nd_agent_metric_id(metric: *const RRDMETRIC_ACQUIRED) -> *const c_char {
        with(|state| state.id("nd_agent_metric_id", Kind::Metric, metric))
    }

    fn nd_agent_context_seen_without_data(context: *const RRDCONTEXT_ACQUIRED) -> bool {
        seen_without_data("nd_agent_context_seen_without_data", Kind::Context, context)
    }

    fn nd_agent_instance_seen_without_data(instance: *const RRDINSTANCE_ACQUIRED) -> bool {
        seen_without_data("nd_agent_instance_seen_without_data", Kind::Instance, instance)
    }

    fn nd_agent_metric_seen_without_data(metric: *const RRDMETRIC_ACQUIRED) -> bool {
        seen_without_data("nd_agent_metric_seen_without_data", Kind::Metric, metric)
    }

    fn nd_agent_metric_is_counter(metric: *const RRDMETRIC_ACQUIRED, out: *mut bool) -> bool {
        with(|state| {
            if !state.usable("nd_agent_metric_is_counter", Kind::Metric, metric) {
                return false;
            }
            let Data::Metric { uuid: Some(_), counter, .. } = &state.object(metric.addr()).data
            else {
                return false;
            };
            // SAFETY: the caller gives a place to write to.
            unsafe { out.write(*counter) };
            true
        })
    }

    fn nd_agent_instance_info(instance: *mut RRDINSTANCE_ACQUIRED, out: *mut InstanceInfo) {
        // SAFETY: the caller gives a place to write to.
        unsafe { out.write(info("nd_agent_instance_info", instance)) };
    }

    fn nd_agent_instance_label(
        instance: *mut RRDINSTANCE_ACQUIRED,
        name: *const c_char,
        length: usize,
        out: *mut *mut STRING,
    ) -> bool {
        // SAFETY: the caller gives this many bytes.
        let name = unsafe { slice::from_raw_parts(name.cast::<u8>(), length) };
        with(|state| {
            let mut value = None;
            if state.usable("nd_agent_instance_label", Kind::Instance, instance) {
                let (labels, label_state) = labels_of(state.object(instance.addr()));
                if *label_state != LabelState::Loaded {
                    return false;
                }
                let is_named = |key: &Shared| key.as_ref().is_some_and(|key| key.as_bytes() == name);
                let label = labels.iter().find(|(key, _)| is_named(key));
                value = label.and_then(|(_, value)| value.clone());
            }
            // SAFETY: the caller gives a place to write to.
            unsafe { out.write(state.give(&value)) };
            true
        })
    }

    fn nd_agent_instance_read(
        instance: *mut RRDINSTANCE_ACQUIRED,
        out: *mut InstanceInfo,
        pairs: *mut *mut STRING,
        capacity: usize,
        total: *mut usize,
    ) -> MaybeUninit<InstanceRead> {
        let labels = with(|state| {
            if !state.usable("nd_agent_instance_read", Kind::Instance, instance) {
                return Some(Vec::new());
            }
            let (labels, label_state) = labels_of(state.object(instance.addr()));
            (*label_state == LabelState::Loaded).then(|| labels.clone())
        });
        let Some(labels) = labels else {
            return gives(InstanceRead::NotLoaded);
        };
        // SAFETY: the caller gives the room.
        let count = with(|state| unsafe { state.copy_labels(&labels, pairs, capacity) });
        // SAFETY: the caller gives a place to write to.
        unsafe { total.write(count) };
        if count > capacity {
            return gives(InstanceRead::TooSmall);
        }
        // SAFETY: the caller gives a place to write to.
        unsafe { out.write(info("nd_agent_instance_read", instance)) };
        gives(InstanceRead::Read)
    }

    fn nd_agent_instance_load_labels(
        instance: *mut RRDINSTANCE_ACQUIRED,
        poll: *const Poll<'_>,
    ) -> bool {
        let before = with(|state| {
            let usable = state.usable("nd_agent_instance_load_labels", Kind::Instance, instance);
            usable.then(|| {
                let (labels, label_state) = labels_of(state.object(instance.addr()));
                (labels.len(), *label_state)
            })
        });
        let Some((rows, label_state)) = before else {
            return false;
        };
        // SAFETY: the poll is valid for this call.
        let poll = unsafe { &*poll };
        let goes_on = |_| {
            // The poll must not use the Agent.
            let _statement = Locked::new("a statement of the database");
            // SAFETY: the function gets its own context.
            unsafe { (poll.go_on)(poll.context) }
        };
        let done = match label_state {
            LabelState::Loaded => goes_on(0),
            LabelState::Stored => (0..=rows).all(goes_on),
            LabelState::LoadFails => {
                goes_on(0);
                false
            }
        };
        if done {
            with(|state| *labels_of(state.object(instance.addr())).1 = LabelState::Loaded);
        }
        done
    }

    fn nd_agent_metric_read(metric: *mut RRDMETRIC_ACQUIRED, out: *mut MetricInfo) -> bool {
        with(|state| {
            if !state.usable("nd_agent_metric_read", Kind::Metric, metric) {
                return false;
            }
            let Data::Metric { name, uuid: Some(uuid), counter } =
                &state.object(metric.addr()).data
            else {
                return false;
            };
            let (uuid, counter, name) = (*uuid, *counter, name.clone());
            let name = state.give(&name);
            // SAFETY: the caller gives a place to write to.
            unsafe { out.write(MetricInfo { uuid, name, counter }) };
            true
        })
    }
}
