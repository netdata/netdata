// SPDX-License-Identifier: GPL-3.0-or-later
//! What Rust and the Agent's C code share. `build.rs` makes `netdata-agent.h` from `src/sys`, with all of its comments.
//! Each file here has the declarations of one area and nothing else. Its first line names the C files.
//!
//! The rules for both sides. The comment of a function says only what differs from them:
//! - A function that is named `nd_agent_*` is written for Rust. The others are functions that the Agent has anyway.
//! - No function holds a lock when it returns. A comment names the locks that are taken inside; the caller holds none.
//! - A pointer is never null, unless its comment says so. What a function does not write, the caller does not read.
//! - An *acquired* pointer (`*_ACQUIRED`) is one reference, and so is a `STRING` pointer that a function returns or
//!   writes: the receiver owns it and gives it back once, with the function that the comment names.
//! - An object needs its parents: a metric its instance, that its context, that its pinned host. The caller gives back
//!   the child first. A function that takes an object may use its parents.
//! - A text has no NUL byte inside. The empty `STRING` is the null pointer: it needs no reference and may be given
//!   back.
//! - An enum has only the values that its type lists, so C never casts a value of its own into one: it uses a `switch`.
//!   Rust checks what it gets, takes any other number for a failure, and does not give back what came with it.
//! - C calls Rust in one place only: `Poll::go_on`.
use std::{
    ffi::{c_char, c_uint, c_void},
    marker::PhantomData,
    mem::MaybeUninit,
};

/// Declares types of the Agent that Rust only passes on, with their names in C.
///
/// The cell says that C changes the object while Rust has a pointer to it. The marker keeps the type on its thread and
/// in its place.
macro_rules! agent_types {
    ($($(#[$attribute:meta])* $name:ident = struct $tag:ident;)*) => {$(
        $(#[$attribute])*
        #[allow(clippy::upper_case_acronyms, non_camel_case_types)]
        #[repr(C)]
        pub struct $name {
            _body: core::cell::UnsafeCell<[u8; 0]>,
            _marker: core::marker::PhantomData<(*mut u8, core::marker::PhantomPinned)>,
        }
    )*};
}

/// Makes `known` for an enum that C gives. C can give any number, and an enum of Rust must not hold one that it does not
/// list. So C's functions and structures have a `MaybeUninit` of the enum, which is the enum itself in the header.
macro_rules! given_by_c {
    ($name:ident: $($value:ident),*) => {
        impl $name {
            /// `None` for a number that the enum does not list.
            ///
            /// # Safety
            /// C has written the value.
            #[inline(always)]
            pub(crate) unsafe fn known(given: MaybeUninit<Self>) -> Option<Self> {
                const { assert!(size_of::<Self>() == size_of::<c_uint>()) };
                // A value that is missing in the list does not compile.
                const _: fn($name) = |value| match value {
                    $($name::$value)|* => (),
                };
                // SAFETY: the caller promises it, and the size is the same.
                let number = unsafe { given.as_ptr().cast::<c_uint>().read() };
                $(if number == Self::$value as c_uint {
                    return Some(Self::$value);
                })*
                None
            }
        }
    };
}

#[cfg(any(test, feature = "agent-tests"))]
pub mod cases;
pub mod contexts;
pub mod hosts;
pub mod storage;
pub mod text;

/// Asks Rust whether long work goes on. It is valid for the call that receives it.
#[repr(C)]
pub struct Poll<'a> {
    /// Given to `go_on`.
    pub context: *mut c_void,
    /// Returns false when the work must end; from then on it always does. It only looks at a flag and at the clock, so
    /// C may call it often, also inside a statement of SQLite, but on the thread of the caller only. It always returns.
    pub go_on: unsafe extern "C" fn(context: *mut c_void) -> bool,
    pub(crate) _stop: PhantomData<&'a ()>,
}
