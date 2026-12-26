// SPDX-License-Identifier: GPL-3.0-or-later
//! The place of an iterator in a list of the Agent.

/// The item that a walk gave last. The Agent finds the next one from it, also when it was deleted in the meantime, as
/// long as somebody holds it. The walk shares it with the user, so it costs no second reference in C.
pub(crate) struct Walk<T> {
    last: Option<T>,
    ended: bool,
}

impl<T: Clone> Walk<T> {
    pub(crate) fn new() -> Self {
        Self {
            last: None,
            ended: false,
        }
    }

    /// `next` gives the item after the one that it gets, or the first one.
    pub(crate) fn step(&mut self, next: impl FnOnce(Option<&T>) -> Option<T>) -> Option<T> {
        // Without this, a call after the end would begin again.
        if self.ended {
            return None;
        }
        self.last = next(self.last.as_ref());
        self.ended = self.last.is_none();
        self.last.clone()
    }
}
