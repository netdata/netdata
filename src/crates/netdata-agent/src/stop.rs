// SPDX-License-Identifier: GPL-3.0-or-later
//! Ending work early.
use crate::sys::Poll;
use std::{
    cell::Cell,
    ffi::c_void,
    marker::PhantomData,
    ptr,
    sync::atomic::{AtomicBool, Ordering},
    time::Instant,
};

/// Why work ended early.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum Interrupted {
    /// The flag was set.
    Cancelled,
    /// The time was over.
    Deadline,
}

/// Tells long work when to end: when a flag is set, or when the time is over.
///
/// The first interruption stays: later checks give the same, whatever happens to the flag.
pub struct Stop<'a> {
    flag: &'a AtomicBool,
    deadline: Option<Instant>,
    first: Cell<Option<Interrupted>>,
}

impl<'a> Stop<'a> {
    /// Without a deadline there is no limit of time.
    pub fn new(flag: &'a AtomicBool, deadline: Option<Instant>) -> Self {
        Self {
            flag,
            deadline,
            first: Cell::new(None),
        }
    }

    /// For work that nobody ends.
    #[cfg(any(test, feature = "fake", feature = "agent-tests"))]
    pub fn never() -> Stop<'static> {
        static NEVER: AtomicBool = AtomicBool::new(false);
        Stop::new(&NEVER, None)
    }

    /// Whether the work goes on. Looks at the flag, and at the clock when there is a deadline.
    pub fn check(&self) -> Result<(), Interrupted> {
        if self.first.get().is_none() {
            if self.flag.load(Ordering::Acquire) {
                self.first.set(Some(Interrupted::Cancelled));
            } else if self.deadline.is_some_and(|end| Instant::now() >= end) {
                self.first.set(Some(Interrupted::Deadline));
            }
        }
        self.first.get().map_or(Ok(()), Err)
    }

    /// The interruption that an earlier check found. It does not look again.
    pub fn interrupted(&self) -> Option<Interrupted> {
        self.first.get()
    }

    /// This stop for a C function that works long. It does not outlive the stop:
    /// ```compile_fail,E0505
    /// fn example(stop: netdata_agent::Stop<'_>) {
    ///     let poll = stop.as_poll();
    ///     drop(stop);
    ///     drop(poll);
    /// }
    /// ```
    /// ```no_run
    /// fn example(stop: netdata_agent::Stop<'_>) {
    ///     let poll = stop.as_poll();
    ///     drop(poll);
    ///     drop(stop);
    /// }
    /// ```
    pub fn as_poll(&self) -> Poll<'_> {
        Poll {
            context: ptr::from_ref(self).cast_mut().cast(),
            go_on,
            _stop: PhantomData,
        }
    }
}

/// The only function of this crate that C calls. It can run inside a statement of SQLite and inside the storage engine,
/// which may jump over it (`sigsetjmp`) but not through a panic, so it has nothing that can panic.
///
/// # Safety
/// `context` is that of a `Poll` which is still borrowed.
unsafe extern "C" fn go_on(context: *mut c_void) -> bool {
    // SAFETY: `as_poll` made the pointer from a `Stop` that lives as long as the `Poll`. Only shared access is used,
    // here and by the caller of the C function.
    let stop = unsafe { &*context.cast_const().cast::<Stop<'_>>() };
    stop.check().is_ok()
}
