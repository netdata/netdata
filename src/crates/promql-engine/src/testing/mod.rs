// SPDX-License-Identifier: GPL-3.0-or-later
//! Test storage, fixtures and crate-level tests.

pub mod helper_api;
#[cfg(test)]
mod label_encoding_tests;
#[cfg(test)]
pub(crate) mod live_window;
#[cfg(test)]
mod selection_tests;
#[cfg(test)]
pub(crate) mod test_storage;
