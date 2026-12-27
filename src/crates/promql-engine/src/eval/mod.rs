// SPDX-License-Identifier: GPL-3.0-or-later
//! Query execution and point-by-point series access.

pub mod execution;
pub(crate) mod instant_select;
pub(crate) mod instant_statistics;
pub(crate) mod matrix_reader;
#[doc(hidden)]
pub mod series;
