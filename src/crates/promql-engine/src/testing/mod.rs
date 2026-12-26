// SPDX-License-Identifier: GPL-3.0-or-later
//! Test storage, fixtures, the helper programs' codec and crate-level tests.

pub mod collected;
pub mod fixture_codec;
pub mod helper_api;
#[cfg(test)]
mod label_encoding_tests;
#[cfg(test)]
pub(crate) mod live_window;
pub mod samples;
#[cfg(test)]
mod selection_tests;
#[cfg(feature = "fixtures")]
pub mod sorting;
#[cfg(test)]
pub(crate) mod test_storage;
