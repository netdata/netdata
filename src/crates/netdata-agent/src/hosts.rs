// SPDX-License-Identifier: GPL-3.0-or-later
//! The hosts that the Agent knows: itself, its children and its virtual nodes.
use crate::{
    Agent, Context, Contexts, Labels, Text,
    labels::Pairs,
    sys::hosts as sys,
    text::{borrowed, c_text},
    walk::Walk,
};
use std::{
    iter::FusedIterator,
    ptr::{self, NonNull},
    rc::Rc,
};

impl Agent {
    /// All hosts, in the order in which the Agent got to know them.
    pub fn hosts(self) -> Hosts {
        Hosts(Walk::new())
    }

    /// The host with this machine GUID.
    pub fn host(self, guid: &[u8]) -> Option<HostEntry> {
        let guid = c_text(guid)?;
        // SAFETY: the GUID is not empty and ends with a NUL.
        let raw = unsafe { sys::rrdhost_find_and_acquire(guid.as_ptr()) };
        // SAFETY: the function gives a reference to its caller, or null.
        unsafe { HostEntry::from_raw(raw) }
    }
}

/// An iterator over the hosts of the Agent. It holds no lock between its steps, and it also meets the hosts that are
/// added in the meantime.
pub struct Hosts(Walk<HostEntry>);

impl Iterator for Hosts {
    type Item = HostEntry;

    fn next(&mut self) -> Option<HostEntry> {
        self.0.step(|last| {
            let after = last.map_or(ptr::null_mut(), |entry| entry.0.0.as_ptr());
            // SAFETY: the walk holds the entry.
            let raw = unsafe { sys::nd_agent_host_entry_next(after) };
            // SAFETY: the function gives a reference to its caller, or null.
            unsafe { HostEntry::from_raw(raw) }
        })
    }
}

impl FusedIterator for Hosts {}

/// A host that the Agent knows. Its data needs [`open`](Self::open).
#[derive(Clone)]
pub struct HostEntry(Rc<Entry>);

/// Invariant: it owns one reference on an entry of the index of the hosts.
struct Entry(NonNull<sys::RRDHOST_ACQUIRED>);

impl Drop for Entry {
    fn drop(&mut self) {
        // SAFETY: this value owns the reference and gives it back once.
        unsafe { sys::rrdhost_acquired_release(self.0.as_ptr()) }
    }
}

/// Why a host cannot be opened.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum Unavailable {
    /// Its contexts are still loading, or something tries to remove it. Try again later.
    Busy,
    /// The Agent does not have this host any more. When it was added again, only a new search finds it.
    Gone,
    /// The Agent could not load its contexts, and does not try again.
    LoadFailed,
}

impl HostEntry {
    /// # Safety
    /// The caller owns a reference on the entry and does not use it again, or `raw` is null.
    unsafe fn from_raw(raw: *mut sys::RRDHOST_ACQUIRED) -> Option<Self> {
        NonNull::new(raw).map(|raw| Self(Rc::new(Entry(raw))))
    }

    /// The machine GUID.
    pub fn guid(&self) -> &[u8] {
        // SAFETY: this value holds the entry, and so the bytes.
        unsafe { borrowed(sys::nd_agent_host_entry_guid(self.0.0.as_ptr())) }
    }

    /// Opens the host for reading. It does not wait for the host: who gets [`Unavailable::Busy`] tries again.
    pub fn open(&self) -> Result<Host, Unavailable> {
        let mut host = ptr::null_mut();
        // SAFETY: this value holds the entry, and `host` is a place to write to. C has written what it returns.
        let pin =
            unsafe { sys::HostPin::known(sys::nd_agent_host_pin(self.0.0.as_ptr(), &mut host)) };
        match pin.unwrap_or(sys::HostPin::LoadFailed) {
            // SAFETY: C has written the pointer of a host, and the pin is ours.
            sys::HostPin::Pinned => Ok(Host(Rc::new(Pin(unsafe { NonNull::new_unchecked(host) })))),
            sys::HostPin::Busy => Err(Unavailable::Busy),
            sys::HostPin::Gone => Err(Unavailable::Gone),
            sys::HostPin::LoadFailed => Err(Unavailable::LoadFailed),
        }
    }
}

/// An open host. The Agent does not remove or archive it while a clone of this value, or anything that was found in the
/// host, is alive. So hold it for one request, and never store it.
///
/// It stays on its thread, because the lock behind it belongs to the thread:
/// ```compile_fail,E0277
/// fn send<T: Send>(_: T) {}
/// fn example(host: netdata_agent::Host) {
///     send(host);
/// }
/// ```
/// ```no_run
/// fn keep<T>(_: T) {}
/// fn example(host: netdata_agent::Host) {
///     keep(host);
/// }
/// ```
///
/// Other code cannot make one, it comes from [`HostEntry::open`]:
/// ```compile_fail,E0423
/// fn example() -> netdata_agent::Host {
///     netdata_agent::Host(todo!())
/// }
/// ```
/// ```no_run
/// fn example(entry: netdata_agent::HostEntry) -> netdata_agent::Host {
///     entry.open().unwrap()
/// }
/// ```
#[derive(Clone)]
pub struct Host(Rc<Pin>);

/// Invariant: it owns one pin of the host, which this thread took.
struct Pin(NonNull<sys::RRDHOST>);

impl Drop for Pin {
    fn drop(&mut self) {
        // SAFETY: this value owns the pin and gives it back once. It is not `Send`, so the thread is the same. What was
        // found in the host owns a clone of the `Host`, so all of it is given back.
        unsafe { sys::nd_agent_host_unpin(self.0.as_ptr()) }
    }
}

impl Host {
    /// The host for C. It is pinned as long as this value.
    pub(crate) fn as_ptr(&self) -> *mut sys::RRDHOST {
        self.0.0.as_ptr()
    }

    /// The machine GUID.
    pub fn guid(&self) -> &[u8] {
        // SAFETY: this value holds the host, and so the bytes.
        unsafe { borrowed(sys::nd_agent_host_guid(self.as_ptr())) }
    }

    /// The hostname that the host has now.
    pub fn name(&self) -> Text {
        // SAFETY: this value holds the host, and the reference that C gives is ours.
        unsafe { Text::from_raw(sys::nd_agent_host_name(self.as_ptr())) }
    }

    /// The labels that the host has now.
    pub fn labels(&self) -> Labels {
        let mut pairs = Pairs::new();
        loop {
            let capacity = pairs.capacity();
            // SAFETY: this value holds the host, and `pairs` has the room that is given.
            let total =
                unsafe { sys::nd_agent_host_labels(self.as_ptr(), pairs.as_mut_ptr(), capacity) };
            if total <= capacity {
                // SAFETY: C has written this many labels, and the references are ours.
                return unsafe { pairs.into_labels(total) };
            }
            pairs.grow(total);
        }
    }

    /// The contexts of the host, in the order in which they were added.
    pub fn contexts(&self) -> Contexts {
        Contexts::new(self.clone())
    }

    /// The context with this id, such as `system.cpu`.
    pub fn context(&self, id: &[u8]) -> Option<Context> {
        Context::find(self, &c_text(id)?)
    }
}
