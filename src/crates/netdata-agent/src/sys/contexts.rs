// SPDX-License-Identifier: GPL-3.0-or-later
//! Contexts, their instances (the charts) and the metrics of those (the dimensions):
//! `src/database/contexts/rrdcontext-rust.c`, and three functions of `src/database/contexts/query_target.c`.
use super::*;
use hosts::RRDHOST;
use text::STRING;

agent_types! {
    /// A reference to a context.
    RRDCONTEXT_ACQUIRED = struct rrdcontext_acquired;
    /// A reference to an instance.
    RRDINSTANCE_ACQUIRED = struct rrdinstance_acquired;
    /// A reference to a metric.
    RRDMETRIC_ACQUIRED = struct rrdmetric_acquired;
}

/// The texts of an instance, all of one moment. The receiver owns one reference on each, and gives it back with
/// `string_freez`.
#[repr(C)]
pub struct InstanceInfo {
    pub name: *mut STRING,
    pub title: *mut STRING,
    pub units: *mut STRING,
}

/// What `nd_agent_instance_read` did.
#[cfg_attr(
    not(any(test, feature = "fake")),
    expect(dead_code, reason = "C makes the values")
)]
#[repr(C)]
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum InstanceRead {
    /// All outputs are written.
    Read,
    /// There are more labels than `capacity`. Only `total` is written, and the caller owns nothing.
    TooSmall,
    /// The labels must be loaded from the database first. Nothing is written, and the caller owns nothing.
    NotLoaded,
}

/// What belongs together in a metric, all of one moment.
#[repr(C)]
pub struct MetricInfo {
    /// The key of the metric in the storage engine.
    pub uuid: [u8; 16],
    /// The receiver owns one reference and gives it back with `string_freez`.
    pub name: *mut STRING,
    /// The metric is stored as a counter: its algorithm is `incremental`.
    pub counter: bool,
}

unsafe extern "C" {
    /// Looks up a context of a pinned host. Returns null when the host does not have it. The caller owns the reference
    /// and gives it back with `rrdcontext_acquired_unref`.
    ///
    /// `id` is not empty. Takes the lock of the index of the contexts inside.
    pub fn nd_agent_context_find(host: *mut RRDHOST, id: *const c_char)
    -> *mut RRDCONTEXT_ACQUIRED;

    /// The next context of a pinned host after `after`, in the order in which they were added, or null at the end. A
    /// null `after` gives the first one. The caller owns the result and gives it back with `rrdcontext_acquired_unref`.
    ///
    /// The caller holds `after`, which is a context of this host, and keeps it. The step also works when `after` was
    /// deleted in the meantime. It skips what was deleted and finds what was added. A host without contexts has none.
    /// Takes the lock of the list inside.
    pub fn nd_agent_context_next(
        host: *mut RRDHOST,
        after: *mut RRDCONTEXT_ACQUIRED,
    ) -> *mut RRDCONTEXT_ACQUIRED;

    /// The next instance of a context. The rules are those of `nd_agent_context_next`; `rrdinstance_acquired_unref`
    /// gives the result back.
    pub fn nd_agent_instance_next(
        context: *mut RRDCONTEXT_ACQUIRED,
        after: *mut RRDINSTANCE_ACQUIRED,
    ) -> *mut RRDINSTANCE_ACQUIRED;

    /// The next metric of an instance. The rules are those of `nd_agent_context_next`; `rrdmetric_acquired_unref` gives
    /// the result back.
    pub fn nd_agent_metric_next(
        instance: *mut RRDINSTANCE_ACQUIRED,
        after: *mut RRDMETRIC_ACQUIRED,
    ) -> *mut RRDMETRIC_ACQUIRED;

    /// Gives back a context. Its host is still pinned, and no instance of it that the caller acquired is held.
    ///
    /// May take the locks of the contexts inside: the last reference on a deleted object can free it.
    pub fn rrdcontext_acquired_unref(context: *mut RRDCONTEXT_ACQUIRED);

    /// Gives back an instance. Its context is still held, and no metric of it that the caller acquired is.
    ///
    /// May take the locks of the instances inside: the last reference on a deleted object can free it.
    pub fn rrdinstance_acquired_unref(instance: *mut RRDINSTANCE_ACQUIRED);

    /// Gives back a metric. Its instance is still held.
    ///
    /// May take the locks of the metrics inside: the last reference on a deleted object can free it.
    pub fn rrdmetric_acquired_unref(metric: *mut RRDMETRIC_ACQUIRED);

    /// The id of a context, such as `system.cpu`. The bytes stay where they are, and unchanged, as long as the caller
    /// holds the context. Takes no lock.
    pub fn nd_agent_context_id(context: *const RRDCONTEXT_ACQUIRED) -> *const c_char;

    /// The id of an instance. The rules are those of `nd_agent_context_id`.
    pub fn nd_agent_instance_id(instance: *const RRDINSTANCE_ACQUIRED) -> *const c_char;

    /// The id of a metric. The rules are those of `nd_agent_context_id`.
    pub fn nd_agent_metric_id(metric: *const RRDMETRIC_ACQUIRED) -> *const c_char;

    /// The context had no data when the Agent last looked at it: the flag that the Agent calls "deleted". The object
    /// can have stored data all the same, and get new data. Takes no lock.
    pub fn nd_agent_context_seen_without_data(context: *const RRDCONTEXT_ACQUIRED) -> bool;

    /// The same for an instance.
    pub fn nd_agent_instance_seen_without_data(instance: *const RRDINSTANCE_ACQUIRED) -> bool;

    /// The same for a metric.
    pub fn nd_agent_metric_seen_without_data(metric: *const RRDMETRIC_ACQUIRED) -> bool;

    /// Writes only what `MetricInfo` has in `counter`. Returns false when the metric has no UUID any more; then nothing
    /// is written. Takes no lock.
    pub fn nd_agent_metric_is_counter(
        metric: *const RRDMETRIC_ACQUIRED,
        counter: *mut bool,
    ) -> bool;

    /// Writes `info`, without the labels: this works also when they are not loaded, and does not load them.
    ///
    /// Takes the lock of the instance inside.
    pub fn nd_agent_instance_info(instance: *mut RRDINSTANCE_ACQUIRED, info: *mut InstanceInfo);

    /// Writes the value of one label of an instance: the one whose name has the `length` bytes at `name`. `value` gets
    /// null when there is no such label, and else the caller owns one reference on it. The labels are those that
    /// `nd_agent_instance_read` gives. Returns false when they must be loaded first; then nothing is written.
    ///
    /// Takes the lock of the instance inside, and under it the lock of the labels, each once.
    pub fn nd_agent_instance_label(
        instance: *mut RRDINSTANCE_ACQUIRED,
        name: *const c_char,
        length: usize,
        value: *mut *mut STRING,
    ) -> bool;

    /// Copies the texts of an instance and references to its labels, all of one moment.
    ///
    /// `pairs` and `capacity` are as for `nd_agent_host_labels`, and so are the labels that it writes. `total` gets the
    /// number of labels. The labels are those of the chart while the instance has one, and else its own. The result
    /// says what is written: a caller that gets `TOO_SMALL` asks again with more room, and one that gets `NOT_LOADED`
    /// calls `nd_agent_instance_load_labels` and asks again. Both can happen more than once.
    ///
    /// Takes the lock of the instance inside, and under it the lock of the labels, each once.
    pub fn nd_agent_instance_read(
        instance: *mut RRDINSTANCE_ACQUIRED,
        info: *mut InstanceInfo,
        pairs: *mut *mut STRING,
        capacity: usize,
        total: *mut usize,
    ) -> InstanceRead;

    /// Loads the labels of an instance without a chart from the database of the metadata (SQLite), when they are not
    /// loaded. Other threads see all of them or none.
    ///
    /// Returns false when `poll` ended it or the database failed. The instance is then as before, so a later call tries
    /// again. Asks `poll` before each read and for each label, with no lock of the Agent held, but inside a statement
    /// of SQLite. Takes the lock of the instance inside, but not while it reads or polls.
    pub fn nd_agent_instance_load_labels(
        instance: *mut RRDINSTANCE_ACQUIRED,
        poll: *const Poll<'_>,
    ) -> bool;

    /// Writes `info`. Returns false when the metric has no UUID any more; then nothing is written, and the caller owns
    /// nothing.
    ///
    /// Takes the lock of the metric's instance inside.
    pub fn nd_agent_metric_read(metric: *mut RRDMETRIC_ACQUIRED, info: *mut MetricInfo) -> bool;
}
