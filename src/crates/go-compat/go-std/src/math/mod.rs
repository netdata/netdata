// SPDX-License-Identifier: GPL-3.0-or-later
//! Go's `math`, and its float arithmetic with the NaN results of AMD64.
mod elementary;
mod exponential;
mod hyperbolic;
mod trigonometric;

pub use elementary::{ceil, floor, log, log2, log10, max, min, modulo, pow, sqrt};
pub use exponential::{exp, exp2};
pub use hyperbolic::{acosh, asinh, atanh, cosh, sinh, tanh};
pub use trigonometric::{acos, asin, atan, atan2, cos, sin, tan};
#[cfg(feature = "fixtures")]
pub use {
    elementary::{frexp, pow_dispatch},
    exponential::{exp_dispatch, ldexp},
    hyperbolic::{hyperbolic_dispatch, log1p},
};

/// Pinned Go/amd64 conversion returns MinInt64 for a nonrepresentable value.
pub fn go_i64(value: f64) -> i64 {
    if !value.is_finite() || !(-((1u64 << 63) as f64)..(1u64 << 63) as f64).contains(&value) {
        i64::MIN
    } else {
        value as i64
    }
}

#[inline]
pub fn quiet_nan(value: f64) -> f64 {
    f64::from_bits(value.to_bits() | 0x0008_0000_0000_0000)
}

#[inline]
pub fn source_neg(value: f64) -> f64 {
    // Raw unary negation preserves a signaling payload; multiplication does not.
    f64::from_bits(value.to_bits() ^ (1 << 63))
}

#[inline]
pub fn source_add(destination: f64, operand: f64) -> f64 {
    // Make the qualified AMD64 operand priority independent of the device.
    if destination.is_nan() {
        quiet_nan(destination)
    } else if operand.is_nan() {
        quiet_nan(operand)
    } else if destination.is_infinite() && operand == -destination {
        // LLVM constant folding need not retain the AMD64 generated-invalid sign.
        f64::from_bits(0xfff8_0000_0000_0000)
    } else {
        destination + operand
    }
}

#[inline]
pub fn source_sub(destination: f64, operand: f64) -> f64 {
    if destination.is_nan() {
        quiet_nan(destination)
    } else if operand.is_nan() {
        quiet_nan(operand)
    } else if destination.is_infinite() && operand == destination {
        f64::from_bits(0xfff8_0000_0000_0000)
    } else {
        destination - operand
    }
}

#[inline]
pub fn source_mul(destination: f64, operand: f64) -> f64 {
    if destination.is_nan() {
        quiet_nan(destination)
    } else if operand.is_nan() {
        quiet_nan(operand)
    } else if (destination == 0.0 && operand.is_infinite())
        || (destination.is_infinite() && operand == 0.0)
    {
        f64::from_bits(0xfff8_0000_0000_0000)
    } else {
        destination * operand
    }
}

#[inline]
pub fn source_div(destination: f64, operand: f64) -> f64 {
    if destination.is_nan() {
        quiet_nan(destination)
    } else if operand.is_nan() {
        quiet_nan(operand)
    } else if (destination == 0.0 && operand == 0.0)
        || (destination.is_infinite() && operand.is_infinite())
    {
        f64::from_bits(0xfff8_0000_0000_0000)
    } else {
        destination / operand
    }
}
