// SPDX-License-Identifier: GPL-3.0-or-later
//! Hosts: `src/database/rrdhost-rust.c`, and two functions of `src/database/rrdhost.c`.
use super::*;
use text::STRING;

agent_types! {
    /// A host. It is used only while it is pinned.
    RRDHOST = struct rrdhost;
    /// An entry of the index of the hosts. It keeps the entry, not the host: the host can go away.
    RRDHOST_ACQUIRED = struct rrdhost_acquired;
}

/// What `nd_agent_host_pin` did.
#[cfg_attr(
    not(any(test, feature = "fake")),
    expect(dead_code, reason = "C makes the values")
)]
#[repr(C)]
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum HostPin {
    /// The host is pinned, and its contexts are loaded.
    Pinned,
    /// Ask again later: the contexts of the host are not loaded yet, or something tries to remove the host. The attempt
    /// to remove it may fail, so this does not say that the host goes away.
    Busy,
    /// The host is removed. The index has no entry for this GUID, or another one than this.
    Gone,
    /// The contexts of the host could not be loaded. Asking again gives the same.
    LoadFailed,
}

unsafe extern "C" {
    /// Looks up a host in the index. Returns null when the index does not have it. The caller owns the entry and gives
    /// it back with `rrdhost_acquired_release`.
    ///
    /// `machine_guid` is not empty. Takes the lock of the index inside.
    pub fn rrdhost_find_and_acquire(machine_guid: *const c_char) -> *mut RRDHOST_ACQUIRED;

    /// Gives back an entry. The pin of its host does not depend on it, so the order of the two is free.
    ///
    /// May take the lock of the index inside.
    pub fn rrdhost_acquired_release(entry: *mut RRDHOST_ACQUIRED);

    /// The next entry of the index after `after`, in the order in which the hosts were added, or null at the end. A
    /// null `after` gives the first entry. The caller owns the result and gives it back with
    /// `rrdhost_acquired_release`.
    ///
    /// The caller holds `after` and keeps it. The step also works when that host was removed in the meantime, and it
    /// skips the entries of removed hosts. Takes the lock of the index's list inside.
    pub fn nd_agent_host_entry_next(after: *mut RRDHOST_ACQUIRED) -> *mut RRDHOST_ACQUIRED;

    /// The GUID of the host, also when the host is gone. The bytes stay where they are, and unchanged, as long as the
    /// caller holds the entry. Takes no lock.
    pub fn nd_agent_host_entry_guid(entry: *const RRDHOST_ACQUIRED) -> *const c_char;

    /// Pins the host of an entry: until `nd_agent_host_unpin` the host is not removed. Writes `host` only for `PINNED`,
    /// and only then there is something to give back.
    ///
    /// The value of the entry can point to a host that is freed. So this looks up the GUID again under `rrd_rdlock()`,
    /// and compares the entries, not the addresses of the hosts, before it touches the host.
    ///
    /// Waits for `rrd_rdlock()`, but neither for a removal nor for the contexts. The caller keeps the entry. One thread
    /// may pin a host several times, and unpins it as often.
    pub fn nd_agent_host_pin(entry: *mut RRDHOST_ACQUIRED, host: *mut *mut RRDHOST) -> HostPin;

    /// Gives back one pin, on the thread that took it. Takes no lock, and never waits.
    pub fn nd_agent_host_unpin(host: *mut RRDHOST);

    /// The GUID of a pinned host. The bytes stay where they are, and unchanged, as long as the host is pinned. Takes no
    /// lock.
    pub fn nd_agent_host_guid(host: *const RRDHOST) -> *const c_char;

    /// The name that a pinned host has now. The caller owns the reference and gives it back with `string_freez`.
    ///
    /// Takes the lock of the host's names inside (`rrdhost_update_lock`).
    pub fn nd_agent_host_name(host: *mut RRDHOST) -> *mut STRING;

    /// Copies references to the labels of a pinned host, and returns how many labels it has.
    ///
    /// `pairs` has room for `capacity` labels, which are 2 * `capacity` pointers: the name of the first label, its
    /// value, the name of the second label, and so on. It may be any pointer when `capacity` is 0.
    /// - The result is not larger than `capacity`: that many labels are written. The caller owns one reference on each
    ///   name and each value, and gives it back with `string_freez`.
    /// - The result is larger: the caller owns nothing and does not read `pairs`. What was taken on the way is given
    ///   back before the return. The caller asks again with more room; the number can have changed by then.
    ///
    /// All labels are of one moment. Their order means nothing. No name is empty, and none comes twice. A host without
    /// a set of labels has 0. Takes the lock of the labels inside, once.
    pub fn nd_agent_host_labels(
        host: *mut RRDHOST,
        pairs: *mut *mut STRING,
        capacity: usize,
    ) -> usize;
}
