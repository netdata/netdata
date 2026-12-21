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
pub(crate) mod temporal_quantile;
