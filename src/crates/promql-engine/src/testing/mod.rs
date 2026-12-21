// SPDX-License-Identifier: GPL-3.0-or-later
//! Test storage, fixtures and crate-level tests.

#[cfg(any(test, feature = "fixtures"))]
pub mod fixture_temporary_storage;
#[cfg(test)]
mod label_encoding_tests;
#[cfg(test)]
pub(crate) mod live_window;
#[cfg(test)]
mod selection_tests;
#[cfg(test)]
pub(crate) mod test_storage;
