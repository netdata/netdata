// SPDX-License-Identifier: GPL-3.0-or-later
//! The stored samples of a metric.
//!
//! The line between C and Rust is the page. C has the files, the pages with their decoders, the choice of the tiers and
//! the sum of a counter. Rust has the way along the series: from one tier to the next, over holes, and back again.
mod cursor;
mod error;
mod raw;
mod series;
#[cfg(test)]
mod tests;

pub use cursor::{Cursor, CursorError, CursorOptions, CursorUsage, Next, Sample};
pub use error::ReadError;
#[cfg(any(test, feature = "fake"))]
pub(crate) use raw::Slot;
pub use series::{ReadGroup, Resolution, Series, SeriesRequest, TIERS};
