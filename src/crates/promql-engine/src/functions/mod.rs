// SPDX-License-Identifier: GPL-3.0-or-later
//! PromQL function and operator kernels.

pub(crate) mod absence;
pub(crate) mod aggregate;
pub(crate) mod binary;
pub(crate) mod float;
pub(crate) mod info;
pub(crate) mod label_functions;
pub(crate) mod mad;
pub(crate) mod pointwise;
pub mod range;
mod temporal_quantile;

#[cfg(test)]
pub(crate) use temporal_quantile::temporary_float_bits::HELD_FLOATS;
pub(crate) use temporal_quantile::temporary_float_bits::{HeldWindow, quantile_ram};
