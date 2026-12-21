// SPDX-License-Identifier: GPL-3.0-or-later
//! Values, points, owned results, label sets and annotations.

pub mod annotations;
pub(crate) mod label_encoding;
pub(crate) mod label_hash;
pub(crate) mod label_sets;
#[doc(hidden)]
pub mod point;
pub mod result;
pub(crate) mod sample_labels;
pub mod value;
