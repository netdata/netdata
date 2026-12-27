// SPDX-License-Identifier: GPL-3.0-or-later
//! Why the storage engine could not read.
use crate::sys::storage::{self as sys, ReadCause};
use std::mem::MaybeUninit;

/// A failed read. The numbers are 0 when they are not known.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub struct ReadError {
    /// What went wrong.
    pub cause: ReadCause,
    /// `errno` of the operating system.
    pub system_errno: i32,
    /// The number of the data file.
    pub file: u32,
    /// The place of the block in the file, in units of 4096 bytes.
    pub block: u32,
    /// The slot of the page.
    pub slot: u32,
}

impl ReadError {
    /// For an answer of C that this crate does not know.
    pub(crate) const UNKNOWN: Self = Self {
        cause: ReadCause::Unknown,
        system_errno: 0,
        file: 0,
        block: 0,
        slot: 0,
    };

    /// # Safety
    /// C has written the error.
    #[cold]
    pub(super) unsafe fn from_c(error: MaybeUninit<sys::ReadError>) -> Self {
        // SAFETY: the caller promises it.
        let error = unsafe { error.assume_init() };
        Self {
            // SAFETY: as above.
            cause: unsafe { ReadCause::known(error.cause) }.unwrap_or(ReadCause::Unknown),
            system_errno: error.system_errno,
            file: error.file,
            block: error.block,
            slot: error.slot,
        }
    }
}
