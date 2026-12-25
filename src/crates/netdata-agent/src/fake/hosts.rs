// SPDX-License-Identifier: GPL-3.0-or-later
//! The functions of `sys::hosts`, and the hosts that a test sets up.
use super::{
    FakeContext, Shared, State, c_string, gives,
    objects::{Data, Kind, Place},
    opaque, with,
};
use crate::sys::{
    hosts::{HostPin, RRDHOST, RRDHOST_ACQUIRED},
    text::STRING,
};
use std::{
    ffi::{CStr, c_char},
    mem::MaybeUninit,
};

/// Whether a host can be opened.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum HostState {
    /// Yes.
    Ready,
    /// Not now: something tries to remove it.
    Busy,
    /// Not yet: its contexts are loading.
    Loading,
    /// No: its contexts could not be loaded.
    LoadFailed,
}

/// A host of the fake Agent.
#[derive(Clone, Copy)]
pub struct FakeHost {
    entry: Place,
    host: Place,
}

impl FakeHost {
    pub(super) fn find_or_add(guid: &str) -> Self {
        with(|state| {
            let entry = state.find(None, &c_string(guid)).unwrap_or_else(|| {
                let host = Data::Host {
                    name: None,
                    labels: Vec::new(),
                    state: HostState::Ready,
                };
                let host = state.add(None, guid, host);
                state.add(None, guid, Data::Entry { host })
            });
            let Data::Entry { host } = state.object(entry).data else {
                unreachable!("the index has only entries");
            };
            Self {
                entry: Place::new(state, entry),
                host: Place::new(state, host),
            }
        })
    }

    /// The context with this id. It is added when the host does not have it.
    pub fn context(self, id: &str) -> FakeContext {
        FakeContext(Place::find_or_add(Some(self.host), id, |_| Data::Context))
    }

    /// Changes the hostname, which is empty at first.
    pub fn set_name(self, text: &str) -> Self {
        let text = with(|state| state.share(text));
        self.change(|name, _, _| *name = text)
    }

    /// Replaces all labels.
    pub fn set_labels(self, pairs: &[(&str, &str)]) -> Self {
        let pairs = share_labels(pairs);
        self.change(|_, labels, _| *labels = pairs)
    }

    /// Changes whether the host can be opened. This does not touch who has it open.
    pub fn set_state(self, new: HostState) -> Self {
        self.change(|_, _, state| *state = new)
    }

    /// Removes the host, unless somebody has it open: then nothing happens and the result is false.
    pub fn remove(self) -> bool {
        with(|state| {
            let (entry, host) = (self.entry.address(state), self.host.address(state));
            let free = state.object(host).held == 0;
            if free {
                state.free(host);
                state.delete(entry);
            }
            free
        })
    }

    fn change(
        self,
        change: impl FnOnce(&mut Shared, &mut Vec<(Shared, Shared)>, &mut HostState),
    ) -> Self {
        self.host.change(|object| {
            let Data::Host {
                name,
                labels,
                state,
            } = &mut object.data
            else {
                unreachable!("this is a host");
            };
            change(name, labels, state);
        });
        self
    }
}

pub(super) fn share_labels(pairs: &[(&str, &str)]) -> Vec<(Shared, Shared)> {
    let share = |&(name, value): &(&str, &str)| {
        assert!(!name.is_empty(), "a label has a name");
        with(|state| (state.share(name), state.share(value)))
    };
    pairs.iter().map(share).collect()
}

impl State {
    /// Writes labels as C does it, and returns how many there are.
    ///
    /// # Safety
    /// `pairs` has room for `capacity` labels.
    pub(super) unsafe fn copy_labels(
        &mut self,
        labels: &[(Shared, Shared)],
        pairs: *mut *mut STRING,
        capacity: usize,
    ) -> usize {
        if labels.len() <= capacity {
            for (at, text) in labels
                .iter()
                .flat_map(|pair| [&pair.0, &pair.1])
                .enumerate()
            {
                let text = self.give(text);
                // SAFETY: there is room for two texts of each label.
                unsafe { pairs.add(at).write(text) };
            }
        }
        labels.len()
    }
}

agent_functions! { hosts:
    fn rrdhost_find_and_acquire(machine_guid: *const c_char) -> *mut RRDHOST_ACQUIRED {
        // SAFETY: the caller gives a text with a NUL at the end.
        let guid = unsafe { CStr::from_ptr(machine_guid) };
        with(|state| {
            if guid.is_empty() {
                state.fault("rrdhost_find_and_acquire gets an empty GUID");
            }
            let entry = state.find(None, &guid.into());
            entry.inspect(|entry| state.object(*entry).held += 1)
        })
        .map_or(opaque(None), |entry| opaque(Some(entry)))
    }

    fn rrdhost_acquired_release(entry: *mut RRDHOST_ACQUIRED) {
        with(|state| state.release("rrdhost_acquired_release", Kind::Entry, entry));
    }

    fn nd_agent_host_entry_next(after: *mut RRDHOST_ACQUIRED) -> *mut RRDHOST_ACQUIRED {
        opaque(with(|state| state.next("nd_agent_host_entry_next", None, Kind::Entry, after)))
    }

    fn nd_agent_host_entry_guid(entry: *const RRDHOST_ACQUIRED) -> *const c_char {
        with(|state| state.id("nd_agent_host_entry_guid", Kind::Entry, entry))
    }

    fn nd_agent_host_pin(entry: *mut RRDHOST_ACQUIRED, host: *mut *mut RRDHOST) -> MaybeUninit<HostPin> {
        gives(with(|state| {
            if !state.usable("nd_agent_host_pin", Kind::Entry, entry) {
                return HostPin::Gone;
            }
            let entry = state.object(entry.addr());
            let Data::Entry { host: address } = entry.data else {
                unreachable!("this is an entry");
            };
            if entry.deleted {
                return HostPin::Gone;
            }
            let object = state.object(address);
            let Data::Host { state: ready, .. } = object.data else {
                unreachable!("an entry has a host");
            };
            match ready {
                HostState::Ready => {
                    object.held += 1;
                    // SAFETY: the caller gives a place to write to.
                    unsafe { host.write(opaque(Some(address))) };
                    HostPin::Pinned
                }
                HostState::Busy | HostState::Loading => HostPin::Busy,
                HostState::LoadFailed => HostPin::LoadFailed,
            }
        }))
    }

    fn nd_agent_host_unpin(host: *mut RRDHOST) {
        with(|state| {
            state.release("nd_agent_host_unpin", Kind::Host, host);
            let object = state.objects.get(&host.addr());
            if object.is_some_and(|object| object.held == 0) && state.has_series(host.addr()) {
                state.fault("nd_agent_host_unpin comes before a series of the host is closed");
            }
        });
    }

    fn nd_agent_host_guid(host: *const RRDHOST) -> *const c_char {
        with(|state| state.id("nd_agent_host_guid", Kind::Host, host))
    }

    fn nd_agent_host_name(host: *mut RRDHOST) -> *mut STRING {
        with(|state| {
            if !state.usable("nd_agent_host_name", Kind::Host, host) {
                return opaque(None);
            }
            let Data::Host { name, .. } = &state.object(host.addr()).data else {
                unreachable!("this is a host");
            };
            let name = name.clone();
            state.give(&name)
        })
    }

    fn nd_agent_host_labels(
        host: *mut RRDHOST,
        pairs: *mut *mut STRING,
        capacity: usize,
    ) -> usize {
        with(|state| {
            if !state.usable("nd_agent_host_labels", Kind::Host, host) {
                return 0;
            }
            let Data::Host { labels, .. } = &state.object(host.addr()).data else {
                unreachable!("this is a host");
            };
            let labels = labels.clone();
            // SAFETY: the caller gives the room.
            unsafe { state.copy_labels(&labels, pairs, capacity) }
        })
    }
}
