// SPDX-License-Identifier: GPL-3.0-or-later
//! What hosts, contexts, instances and metrics have in common: a place in a list, and a count of references.
use super::{Shared, State, c_string, with};
use std::{
    ffi::{CString, c_char},
    fmt,
};

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(super) enum Kind {
    Entry,
    Host,
    Context,
    Instance,
    Metric,
}

pub(super) enum Data {
    /// An entry of the index of the hosts, with the address of its host.
    Entry {
        host: usize,
    },
    Host {
        name: Shared,
        labels: Vec<(Shared, Shared)>,
        state: super::HostState,
    },
    Context,
    Instance {
        name: Shared,
        title: Shared,
        units: Shared,
        labels: Vec<(Shared, Shared)>,
        label_state: super::LabelState,
    },
    Metric {
        name: Shared,
        uuid: Option<[u8; 16]>,
        counter: bool,
    },
}

impl Data {
    fn kind(&self) -> Kind {
        match self {
            Self::Entry { .. } => Kind::Entry,
            Self::Host { .. } => Kind::Host,
            Self::Context => Kind::Context,
            Self::Instance { .. } => Kind::Instance,
            Self::Metric { .. } => Kind::Metric,
        }
    }
}

pub(super) struct Object {
    pub(super) id: CString,
    pub(super) data: Data,
    /// The address of the context of an instance, and so on. An entry and a host have none.
    parent: Option<usize>,
    /// The addresses of the objects below this one, in the order in which they were added. An object that was deleted
    /// stays in the list as long as somebody holds it.
    children: Vec<usize>,
    /// The references that Rust owns. For a host these are the pins.
    pub(super) held: usize,
    pub(super) deleted: bool,
    pub(super) seen_without_data: bool,
    number: u64,
}

impl fmt::Display for Object {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        let kind = match self.data.kind() {
            Kind::Entry => "the entry of host",
            Kind::Host => "host",
            Kind::Context => "context",
            Kind::Instance => "instance",
            Kind::Metric => "metric",
        };
        write!(formatter, "{kind} {:?}", self.id)
    }
}

impl State {
    /// Adds an object at the end of the list of its parent, and returns its address.
    pub(super) fn add(&mut self, parent: Option<usize>, id: &str, data: Data) -> usize {
        self.made += 1;
        let kind = data.kind();
        let object = Box::new(Object {
            id: c_string(id),
            data,
            parent,
            children: Vec::new(),
            held: 0,
            deleted: false,
            seen_without_data: false,
            number: self.made,
        });
        let address = (&raw const *object).addr();
        match parent {
            Some(parent) => self.object(parent).children.push(address),
            None if kind == Kind::Entry => self.hosts.push(address),
            None => {}
        }
        self.objects.insert(address, object);
        address
    }

    /// An object that is known to exist.
    pub(super) fn object(&mut self, address: usize) -> &mut Object {
        self.objects.get_mut(&address).expect("an object")
    }

    fn list(&self, parent: Option<usize>) -> &[usize] {
        match parent {
            Some(parent) => &self.objects[&parent].children,
            None => &self.hosts,
        }
    }

    /// The object with this id in the list of `parent`, or in the index of the hosts.
    pub(super) fn find(&self, parent: Option<usize>, id: &CString) -> Option<usize> {
        let found = |address: &&usize| {
            let object = &self.objects[*address];
            !object.deleted && object.id == *id
        };
        self.list(parent).iter().find(found).copied()
    }

    /// Whether Rust may use this pointer: it has a reference on the object and on all of its parents. If not, the test
    /// fails, and the function that asks must return without a use of the object.
    pub(super) fn usable<T>(&mut self, function: &str, kind: Kind, pointer: *const T) -> bool {
        let mut address = Some(pointer.addr());
        let mut expected = Some(kind);
        while let Some(at) = address {
            let Some(object) = self.objects.get(&at) else {
                self.fault(format!(
                    "{function} gets something that the Agent does not have"
                ));
                return false;
            };
            if expected
                .take()
                .is_some_and(|kind| kind != object.data.kind())
                || object.held == 0
            {
                let what = object.to_string();
                self.fault(format!("{function} needs {what}, which is not held"));
                return false;
            }
            address = object.parent;
        }
        true
    }

    /// The next object after `after` that is not deleted, with a reference for the caller.
    pub(super) fn next<T>(
        &mut self,
        function: &str,
        parent: Option<usize>,
        kind: Kind,
        after: *const T,
    ) -> Option<usize> {
        let mut start = 0;
        if !after.is_null() {
            if !self.usable(function, kind, after) {
                return None;
            }
            let place = |address: &usize| *address == after.addr();
            let Some(place) = self.list(parent).iter().position(place) else {
                self.fault(format!("{function} gets an `after` of another parent"));
                return None;
            };
            start = place + 1;
        }
        let there = |address: &&usize| !self.objects[*address].deleted;
        let next = self.list(parent)[start..].iter().find(there).copied()?;
        self.object(next).held += 1;
        Some(next)
    }

    /// Gives back one reference.
    pub(super) fn release<T>(&mut self, function: &str, kind: Kind, pointer: *const T) {
        if !self.usable(function, kind, pointer) {
            return;
        }
        let address = pointer.addr();
        let object = self.object(address);
        object.held -= 1;
        if object.held > 0 {
            return;
        }
        let (deleted, what) = (object.deleted, object.to_string());
        if let Some(child) = self.held_below(address) {
            // It is not freed, because Rust still uses the child.
            self.fault(format!("{function} gives back {what} before {child}"));
        } else if deleted {
            self.free(address);
        }
    }

    /// An object below this one that Rust holds.
    pub(super) fn held_below(&self, address: usize) -> Option<String> {
        self.objects[&address].children.iter().find_map(|child| {
            let object = &self.objects[child];
            if object.held > 0 {
                return Some(object.to_string());
            }
            self.held_below(*child)
        })
    }

    /// Deletes an object, as the Agent does it: at once when nobody holds it or something below it, else with the last
    /// reference.
    pub(super) fn delete(&mut self, address: usize) {
        self.object(address).deleted = true;
        if self.objects[&address].held == 0 {
            self.free(address);
        }
    }

    /// Frees an object and all below it. Nobody holds any of them.
    pub(super) fn free(&mut self, address: usize) {
        for child in self.objects[&address].children.clone() {
            self.free(child);
        }
        let object = self.objects.remove(&address).expect("an object");
        let list = match object.parent {
            Some(parent) => &mut self.object(parent).children,
            None => &mut self.hosts,
        };
        list.retain(|entry| *entry != address);
    }

    pub(super) fn id<T>(&mut self, function: &str, kind: Kind, pointer: *const T) -> *const c_char {
        let usable = self.usable(function, kind, pointer);
        super::pointer_or_empty(usable.then(|| &self.objects[&pointer.addr()].id))
    }
}

/// What a test holds of an object of the fake. It is not a reference: the object can go away.
#[derive(Clone, Copy)]
pub(super) struct Place {
    address: usize,
    number: u64,
}

impl Place {
    pub(super) fn new(state: &State, address: usize) -> Self {
        let number = state.objects[&address].number;
        Self { address, number }
    }

    pub(super) fn find_or_add(
        parent: Option<Place>,
        id: &str,
        data: impl FnOnce(&mut State) -> Data,
    ) -> Self {
        with(|state| {
            let parent = parent.map(|parent| parent.address(state));
            let address = state.find(parent, &c_string(id)).unwrap_or_else(|| {
                let data = data(state);
                state.add(parent, id, data)
            });
            Self::new(state, address)
        })
    }

    pub(super) fn address(self, state: &State) -> usize {
        let there = state.objects.get(&self.address);
        assert!(
            there.is_some_and(|object| object.number == self.number),
            "the fake Agent does not have this object any more"
        );
        self.address
    }

    pub(super) fn change(self, change: impl FnOnce(&mut Object)) {
        with(|state| {
            let address = self.address(state);
            change(state.object(address));
        });
    }

    pub(super) fn delete(self) {
        with(|state| {
            let address = self.address(state);
            state.delete(address);
        });
    }
}
