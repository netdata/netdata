// SPDX-License-Identifier: GPL-3.0-or-later
//! Go's `strconv` for floats: numbers from text and text from numbers.
mod decimal;
mod parse;
mod powers;
mod scale;
mod text;

pub use parse::{FloatError, ParsedFloat, digit, parse_float};
pub use text::{FloatText, FloatTextStyle, append_fixed, fixed_text_into, float_text};
