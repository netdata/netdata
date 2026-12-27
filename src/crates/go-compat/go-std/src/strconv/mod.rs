// SPDX-License-Identifier: GPL-3.0-or-later
//! Go's `strconv` for floats: numbers from text and text from numbers.
mod parse;
mod text;

pub use parse::{FloatError, ParsedFloat, digit, parse_float};
pub use text::{FloatText, FloatTextStyle, append_api, append_fixed, float_text};
