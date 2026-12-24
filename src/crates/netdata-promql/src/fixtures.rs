// SPDX-License-Identifier: GPL-3.0-or-later
//! What the helper program `promql-protocol-fixture` calls. Nothing here is part of the product.
use crate::http::json;
pub use crate::http::parameters::{parse_duration, parse_limit, parse_time};

fn json_text(write: impl FnOnce(&mut Vec<u8>)) -> Vec<u8> {
    let mut text = Vec::new();
    write(&mut text);
    text
}

pub fn value_text(value: f64) -> Vec<u8> {
    json_text(|text| json::quoted_float(text, value))
}

pub fn scalar_value_text(value: f64) -> Vec<u8> {
    json_text(|text| json::scalar(text, value))
}

pub fn sample_time_text(time_ms: i64) -> Vec<u8> {
    json_text(|text| json::time(text, time_ms))
}

pub fn scalar_time_text(time_ms: i64) -> Vec<u8> {
    json_text(|text| json::scalar_time(text, time_ms))
}
