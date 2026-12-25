// SPDX-License-Identifier: GPL-3.0-or-later
//! The contexts of a host, their instances (the charts) and the metrics of those (the dimensions).
//!
//! A child owns its parent, because C reads the parent when it takes the child back. In each `*Ref` below, `drop` runs
//! before the fields are dropped, so the own object goes first and then the parent: the order that C needs.
use crate::{
    Host, Interrupted, Labels, LabelsError, Stop, Text, labels::Pairs, sys::contexts as sys,
    text::borrowed, walk::Walk,
};
use std::{
    ffi::CStr,
    iter::FusedIterator,
    mem::MaybeUninit,
    num::NonZeroUsize,
    ptr::{self, NonNull},
    rc::Rc,
};

/// The key of a metric in the storage engine.
#[derive(Clone, Copy, Debug, Eq, Hash, PartialEq)]
pub struct Uuid(pub(crate) [u8; 16]);

/// A context: all charts of one kind, such as `system.cpu`.
///
/// It keeps its host open. Hold it for one request, and never store it.
#[derive(Clone)]
pub struct Context(Rc<ContextRef>);

/// Invariant: it owns one reference on `raw`, which is a context of `host`.
struct ContextRef {
    raw: NonNull<sys::RRDCONTEXT_ACQUIRED>,
    host: Host,
}

impl Drop for ContextRef {
    fn drop(&mut self) {
        // SAFETY: this value owns the reference and gives it back once, before its host.
        unsafe { sys::rrdcontext_acquired_unref(self.raw.as_ptr()) }
    }
}

impl Context {
    /// # Safety
    /// The caller owns a reference on `raw`, a context of `host`, and does not use it again; or `raw` is null.
    unsafe fn from_raw(raw: *mut sys::RRDCONTEXT_ACQUIRED, host: &Host) -> Option<Self> {
        let host = host.clone();
        NonNull::new(raw).map(|raw| Self(Rc::new(ContextRef { raw, host })))
    }

    pub(crate) fn find(host: &Host, id: &CStr) -> Option<Self> {
        // SAFETY: `host` is held. The id is not empty: only `c_text` makes one.
        let raw = unsafe { sys::nd_agent_context_find(host.as_ptr(), id.as_ptr()) };
        // SAFETY: the function gives a reference to its caller, or null.
        unsafe { Self::from_raw(raw, host) }
    }

    fn as_ptr(&self) -> *mut sys::RRDCONTEXT_ACQUIRED {
        self.0.raw.as_ptr()
    }

    /// The id, such as `system.cpu`. It never changes.
    pub fn id(&self) -> &[u8] {
        // SAFETY: this value holds the context, and so the bytes.
        unsafe { borrowed(sys::nd_agent_context_id(self.as_ptr())) }
    }

    /// The host of the context.
    pub fn host(&self) -> &Host {
        &self.0.host
    }

    /// The context had no data when the Agent last looked at it. It can have stored data all the same, so only the
    /// storage engine can tell.
    pub fn seen_without_data(&self) -> bool {
        // SAFETY: this value holds the context.
        unsafe { sys::nd_agent_context_seen_without_data(self.as_ptr()) }
    }

    /// The instances of the context, in the order in which they were added.
    pub fn instances(&self) -> Instances {
        Instances {
            context: self.clone(),
            walk: Walk::new(),
        }
    }
}

/// An iterator over the contexts of a host. It holds no lock between its steps. It skips what was deleted in the
/// meantime, and it also meets what was added.
pub struct Contexts {
    host: Host,
    walk: Walk<Context>,
}

impl Contexts {
    pub(crate) fn new(host: Host) -> Self {
        Self {
            host,
            walk: Walk::new(),
        }
    }
}

impl Iterator for Contexts {
    type Item = Context;

    fn next(&mut self) -> Option<Context> {
        self.walk.step(|last| {
            let after = last.map_or(ptr::null_mut(), Context::as_ptr);
            // SAFETY: the walk holds the host and the last context, which is one of the host.
            let raw = unsafe { sys::nd_agent_context_next(self.host.as_ptr(), after) };
            // SAFETY: the function gives a reference to its caller, or null.
            unsafe { Context::from_raw(raw, &self.host) }
        })
    }
}

impl FusedIterator for Contexts {}

/// An instance of a context: one chart, such as the CPU use of one container.
///
/// It keeps its context. Hold it for one request, and never store it.
#[derive(Clone)]
pub struct Instance(Rc<InstanceRef>);

/// Invariant: it owns one reference on `raw`, which is an instance of `context`.
struct InstanceRef {
    raw: NonNull<sys::RRDINSTANCE_ACQUIRED>,
    context: Context,
}

impl Drop for InstanceRef {
    fn drop(&mut self) {
        // SAFETY: this value owns the reference and gives it back once, before its context.
        unsafe { sys::rrdinstance_acquired_unref(self.raw.as_ptr()) }
    }
}

/// Tells whether two handles are the same instance: their keys are then equal.
///
/// This holds only while a handle of the instance is alive. The Agent uses the address of a freed one again, so who
/// keeps a key keeps an [`Instance`] with it.
#[derive(Clone, Copy, Debug, Eq, Hash, PartialEq)]
pub struct InstanceKey(NonZeroUsize);

/// The texts of an instance at one moment. The Agent can change them at any time.
#[derive(Clone, Debug)]
pub struct InstanceInfo {
    /// The name, which people can change. The id cannot be changed.
    pub name: Text,
    /// What the chart shows, in words.
    pub title: Text,
    /// The unit of the values, such as `KiB/s`.
    pub units: Text,
}

impl InstanceInfo {
    /// # Safety
    /// C has written `raw`, and the caller owns the references in it.
    unsafe fn from_raw(raw: sys::InstanceInfo) -> Self {
        Self {
            // SAFETY: the caller owns the reference, and it is used once.
            name: unsafe { Text::from_raw(raw.name) },
            // SAFETY: as above.
            title: unsafe { Text::from_raw(raw.title) },
            // SAFETY: as above.
            units: unsafe { Text::from_raw(raw.units) },
        }
    }
}

impl Instance {
    pub(crate) fn as_ptr(&self) -> *mut sys::RRDINSTANCE_ACQUIRED {
        self.0.raw.as_ptr()
    }

    /// The id of the chart. It never changes.
    pub fn id(&self) -> &[u8] {
        // SAFETY: this value holds the instance, and so the bytes.
        unsafe { borrowed(sys::nd_agent_instance_id(self.as_ptr())) }
    }

    /// The context of the instance.
    pub fn context(&self) -> &Context {
        &self.0.context
    }

    /// The same question as [`Context::seen_without_data`].
    pub fn seen_without_data(&self) -> bool {
        // SAFETY: this value holds the instance.
        unsafe { sys::nd_agent_instance_seen_without_data(self.as_ptr()) }
    }

    /// The key that tells this instance from all others.
    pub fn key(&self) -> InstanceKey {
        InstanceKey(self.0.raw.addr())
    }

    /// The metrics of the instance, in the order in which they were added.
    pub fn metrics(&self) -> Metrics {
        Metrics {
            instance: self.clone(),
            walk: Walk::new(),
        }
    }

    /// The texts of the instance. It is cheaper than [`read`](Self::read), and never loads the labels.
    pub fn info(&self) -> InstanceInfo {
        let mut info = MaybeUninit::uninit();
        // SAFETY: this value holds the instance, and `info` is a place to write to.
        unsafe { sys::nd_agent_instance_info(self.as_ptr(), info.as_mut_ptr()) };
        // SAFETY: C has written `info`, and the references are ours.
        unsafe { InstanceInfo::from_raw(info.assume_init()) }
    }

    /// The value of one label of the instance, empty without such a label. It is much cheaper than [`read`](Self::read)
    /// and loads the labels as that does. Two calls can see the labels of two moments.
    pub fn label(&self, name: &[u8], stop: &Stop<'_>) -> Result<Text, LabelsError> {
        loop {
            let mut value = ptr::null_mut();
            // SAFETY: this value holds the instance, `name` has the length that is given, and `value` is a place to
            // write to.
            let loaded = unsafe {
                sys::nd_agent_instance_label(
                    self.as_ptr(),
                    name.as_ptr().cast(),
                    name.len(),
                    &mut value,
                )
            };
            if loaded {
                // SAFETY: C has written `value`, and the reference is ours.
                return Ok(unsafe { Text::from_raw(value) });
            }
            self.load_labels(stop)?;
        }
    }

    /// The texts and the labels of the instance, all of one moment.
    ///
    /// The labels of a chart that is not collected any more can still be in the Agent's database. Then this loads them,
    /// which `stop` can end.
    pub fn read(&self, stop: &Stop<'_>) -> Result<(InstanceInfo, Labels), LabelsError> {
        let mut pairs = Pairs::new();
        loop {
            let (mut info, mut total) = (MaybeUninit::uninit(), 0);
            // SAFETY: this value holds the instance, `pairs` has the room that is given, and the others are places to
            // write to.
            let read = unsafe {
                sys::nd_agent_instance_read(
                    self.as_ptr(),
                    info.as_mut_ptr(),
                    pairs.as_mut_ptr(),
                    pairs.capacity(),
                    &mut total,
                )
            };
            // SAFETY: C has written what it returns.
            match unsafe { sys::InstanceRead::known(read) } {
                Some(sys::InstanceRead::Read) => {
                    // SAFETY: C has written `info`, and the references are ours.
                    let info = unsafe { InstanceInfo::from_raw(info.assume_init()) };
                    // SAFETY: C has written `total` labels, and the references are ours.
                    return Ok((info, unsafe { pairs.into_labels(total) }));
                }
                Some(sys::InstanceRead::TooSmall) => pairs.grow(total),
                Some(sys::InstanceRead::NotLoaded) => self.load_labels(stop)?,
                None => return Err(LabelsError::Failed),
            }
        }
    }

    fn load_labels(&self, stop: &Stop<'_>) -> Result<(), LabelsError> {
        // SAFETY: this value holds the instance, and the poll lives until the call returns.
        if unsafe { sys::nd_agent_instance_load_labels(self.as_ptr(), &stop.as_poll()) } {
            return Ok(());
        }
        let interrupted = |why: Interrupted| LabelsError::Interrupted(why);
        Err(stop.interrupted().map_or(LabelsError::Failed, interrupted))
    }
}

/// An iterator over the instances of a context. The rules are those of [`Contexts`].
pub struct Instances {
    context: Context,
    walk: Walk<Instance>,
}

impl Iterator for Instances {
    type Item = Instance;

    fn next(&mut self) -> Option<Instance> {
        self.walk.step(|last| {
            let after = last.map_or(ptr::null_mut(), Instance::as_ptr);
            // SAFETY: the walk holds the context and the last instance, which is one of the context.
            let raw = unsafe { sys::nd_agent_instance_next(self.context.as_ptr(), after) };
            let context = self.context.clone();
            // The function gives a reference to its caller, or null.
            NonNull::new(raw).map(|raw| Instance(Rc::new(InstanceRef { raw, context })))
        })
    }
}

impl FusedIterator for Instances {}

/// A metric of an instance: one dimension of a chart, such as `user`.
///
/// It keeps its instance. Hold it for one request, and never store it.
#[derive(Clone)]
pub struct Metric(Rc<MetricRef>);

/// Invariant: it owns one reference on `raw`, which is a metric of `instance`.
struct MetricRef {
    raw: NonNull<sys::RRDMETRIC_ACQUIRED>,
    instance: Instance,
}

impl Drop for MetricRef {
    fn drop(&mut self) {
        // SAFETY: this value owns the reference and gives it back once, before its instance.
        unsafe { sys::rrdmetric_acquired_unref(self.raw.as_ptr()) }
    }
}

/// What the Agent knows about a metric at one moment.
#[derive(Clone, Debug)]
pub struct MetricInfo {
    /// The key of its stored data.
    pub uuid: Uuid,
    /// The name, which people can change. The id cannot be changed.
    pub name: Text,
    /// The metric counts up, so its rate matters and not its value.
    pub counter: bool,
}

impl Metric {
    fn as_ptr(&self) -> *mut sys::RRDMETRIC_ACQUIRED {
        self.0.raw.as_ptr()
    }

    /// The id of the dimension. It never changes.
    pub fn id(&self) -> &[u8] {
        // SAFETY: this value holds the metric, and so the bytes.
        unsafe { borrowed(sys::nd_agent_metric_id(self.as_ptr())) }
    }

    /// The instance of the metric.
    pub fn instance(&self) -> &Instance {
        &self.0.instance
    }

    /// The same question as [`Context::seen_without_data`].
    pub fn seen_without_data(&self) -> bool {
        // SAFETY: this value holds the metric.
        unsafe { sys::nd_agent_metric_seen_without_data(self.as_ptr()) }
    }

    /// Whether the metric counts up, as in [`MetricInfo`]. Nothing when it has no UUID any more. It is much cheaper than
    /// [`info`](Self::info).
    pub fn is_counter(&self) -> Option<bool> {
        let mut counter = false;
        // SAFETY: this value holds the metric, and `counter` is a place to write to.
        let found = unsafe { sys::nd_agent_metric_is_counter(self.as_ptr(), &mut counter) };
        found.then_some(counter)
    }

    /// What the Agent knows about the metric. Nothing when it has no UUID any more, and so no data: for example because
    /// its chart moved to another context.
    pub fn info(&self) -> Option<MetricInfo> {
        let mut info = MaybeUninit::uninit();
        // SAFETY: this value holds the metric, and `info` is a place to write to.
        if !unsafe { sys::nd_agent_metric_read(self.as_ptr(), info.as_mut_ptr()) } {
            return None;
        }
        // SAFETY: C has written `info`.
        let info = unsafe { info.assume_init() };
        Some(MetricInfo {
            uuid: Uuid(info.uuid),
            // SAFETY: the reference is ours, and it is used once.
            name: unsafe { Text::from_raw(info.name) },
            counter: info.counter,
        })
    }
}

/// An iterator over the metrics of an instance. The rules are those of [`Contexts`].
pub struct Metrics {
    instance: Instance,
    walk: Walk<Metric>,
}

impl Iterator for Metrics {
    type Item = Metric;

    fn next(&mut self) -> Option<Metric> {
        self.walk.step(|last| {
            let after = last.map_or(ptr::null_mut(), Metric::as_ptr);
            // SAFETY: the walk holds the instance and the last metric, which is one of the instance.
            let raw = unsafe { sys::nd_agent_metric_next(self.instance.as_ptr(), after) };
            let instance = self.instance.clone();
            // The function gives a reference to its caller, or null.
            NonNull::new(raw).map(|raw| Metric(Rc::new(MetricRef { raw, instance })))
        })
    }
}

impl FusedIterator for Metrics {}
