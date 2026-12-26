// SPDX-License-Identifier: GPL-3.0-or-later
//! The labels of hosts and charts.
use crate::{Interrupted, Text, sys::text::STRING};
use std::ops::Deref;

/// One label.
#[derive(Clone, Debug, Eq, Hash, PartialEq)]
pub struct Label {
    /// Never empty.
    pub name: Text,
    /// The value of the label.
    pub value: Text,
}

/// The labels of one host or chart at one moment, as a slice. No name comes twice. The order means nothing, and it can
/// be another one the next time.
#[derive(Debug)]
pub struct Labels(Vec<Label>);

impl Deref for Labels {
    type Target = [Label];

    fn deref(&self) -> &[Label] {
        &self.0
    }
}

/// Why there are no labels.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum LabelsError {
    /// The stop ended the load. A later call tries again.
    Interrupted(Interrupted),
    /// The Agent could not load them from its database. A later call tries again.
    Failed,
}

/// The room in which C writes the names and the values of labels, in turn.
pub(crate) struct Pairs(Vec<*mut STRING>);

impl Pairs {
    /// Room for the labels of most charts.
    pub(crate) fn new() -> Self {
        Self(Vec::with_capacity(2 * 32))
    }

    /// The number of labels that fit.
    pub(crate) fn capacity(&self) -> usize {
        self.0.capacity() / 2
    }

    pub(crate) fn as_mut_ptr(&mut self) -> *mut *mut STRING {
        self.0.as_mut_ptr()
    }

    /// Makes room for `total` labels.
    pub(crate) fn grow(&mut self, total: usize) {
        self.0.reserve(2 * total);
    }

    /// # Safety
    /// C has written `total` labels, and the caller owns one reference on each name and value.
    pub(crate) unsafe fn into_labels(mut self, total: usize) -> Labels {
        // SAFETY: C has written this many pointers, so they fit.
        unsafe { self.0.set_len(2 * total) };
        let (pairs, _) = self.0.as_chunks();
        let label = |&[name, value]: &[*mut STRING; 2]| Label {
            // SAFETY: the caller owns the reference, and each pointer is used once.
            name: unsafe { Text::from_raw(name) },
            // SAFETY: as above.
            value: unsafe { Text::from_raw(value) },
        };
        Labels(pairs.iter().map(label).collect())
    }
}
