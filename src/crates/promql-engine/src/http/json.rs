// SPDX-License-Identifier: GPL-3.0-or-later
//! JSON text as Prometheus writes it, and its way to the response.
use crate::{eval::execution::ExecutionError, storage::Control};
use go_std::strconv::{FloatTextStyle, append_fixed, float_text};
use std::io::Write;

/// The body of the HTTP response.
pub(crate) trait Body {
    /// Returns false when the body cannot take the bytes.
    fn append(&mut self, bytes: &[u8]) -> bool;

    /// Empties the body. Returns false when that is not possible.
    fn restart(&mut self) -> bool;
}

/// How much text is collected before the body gets it.
const WINDOW: usize = 8192;

pub(super) struct Writer<'a> {
    body: &'a mut dyn Body,
    /// The end of the text, which the body does not have yet.
    pub(super) text: Vec<u8>,
    complete: bool,
}

impl<'a> Writer<'a> {
    pub(super) fn new(body: &'a mut dyn Body) -> Self {
        Self {
            body,
            text: Vec::with_capacity(2 * WINDOW),
            complete: true,
        }
    }

    /// Belongs after each item of anything that can be long.
    #[inline]
    pub(super) fn step(&mut self, control: &Control) -> Result<(), ExecutionError> {
        if self.text.len() < WINDOW {
            return Ok(());
        }
        control.check()?;
        self.send()
    }

    pub(super) fn send(&mut self) -> Result<(), ExecutionError> {
        self.complete = self.complete && self.body.append(&self.text);
        self.text.clear();
        if self.complete {
            Ok(())
        } else {
            Err(ExecutionError::Sink(
                b"PromQL response construction failed".to_vec(),
            ))
        }
    }

    pub(super) fn restart(&mut self) {
        self.text.clear();
        self.complete = self.complete && self.body.restart();
    }

    /// Whether the body has all of the text.
    pub(super) fn finish(mut self) -> bool {
        self.send().is_ok()
    }
}

/// The three encoders of Prometheus's API differ in the characters that they escape.
#[derive(Clone, Copy, Eq, PartialEq)]
enum Escapes {
    /// encoding/json.
    Standard,
    /// jsoniter, for the value of a string query.
    Result,
    /// util/jsonutil, for label sets. It copies malformed UTF-8 as it is.
    Labels,
}

fn escape(out: &mut Vec<u8>, bytes: &[u8], escapes: Escapes) {
    const HEX: &[u8; 16] = b"0123456789abcdef";
    out.reserve(bytes.len());
    let mut copied = 0;
    let mut position = 0;
    while let Some(&byte) = bytes.get(position) {
        let mut width = 1;
        let code;
        let escaped: &[u8] = match byte {
            b'"' => b"\\\"",
            b'\\' => b"\\\\",
            b'\n' => b"\\n",
            b'\r' => b"\\r",
            b'\t' => b"\\t",
            0x08 if escapes == Escapes::Result => b"\\b",
            0x0c if escapes == Escapes::Result => b"\\f",
            0..0x20 => {
                code = *b"\\u00";
                out.extend_from_slice(&bytes[copied..position]);
                out.extend_from_slice(&code);
                out.push(HEX[usize::from(byte >> 4)]);
                out.push(HEX[usize::from(byte & 15)]);
                position += 1;
                copied = position;
                continue;
            }
            b'<' if escapes != Escapes::Labels => b"\\u003c",
            b'>' if escapes != Escapes::Labels => b"\\u003e",
            b'&' if escapes != Escapes::Labels => b"\\u0026",
            0x80.. if escapes != Escapes::Labels => {
                let (rune, length) = go_regex::decode_rune(&bytes[position..]);
                width = length;
                match rune {
                    0xfffd if length == 1 => b"\\ufffd",
                    0x2028 => b"\\u2028",
                    0x2029 => b"\\u2029",
                    _ => b"",
                }
            }
            _ => b"",
        };
        if !escaped.is_empty() {
            out.extend_from_slice(&bytes[copied..position]);
            out.extend_from_slice(escaped);
            copied = position + width;
        }
        position += width;
    }
    out.extend_from_slice(&bytes[copied..]);
}

fn quoted(out: &mut Vec<u8>, bytes: &[u8], escapes: Escapes) {
    out.push(b'"');
    escape(out, bytes, escapes);
    out.push(b'"');
}

pub(super) fn string(out: &mut Vec<u8>, bytes: &[u8]) {
    quoted(out, bytes, Escapes::Standard);
}

pub(super) fn string_result(out: &mut Vec<u8>, bytes: &[u8]) {
    quoted(out, bytes, Escapes::Result);
}

/// A float without the quotes.
pub(super) fn float(out: &mut Vec<u8>, value: f64) {
    out.extend_from_slice(float_text(value, FloatTextStyle::PrometheusApi).as_bytes());
}

pub(crate) fn quoted_float(out: &mut Vec<u8>, value: f64) {
    out.push(b'"');
    float(out, value);
    out.push(b'"');
}

/// The time of a sample, in seconds with no or three decimals.
pub(crate) fn time(out: &mut Vec<u8>, time_ms: i64) {
    let mut time = time_ms;
    if time < 0 {
        out.push(b'-');
        time = time.wrapping_neg();
    }
    let _ = write!(out, "{}", time / 1000);
    let fraction = time % 1000;
    if fraction != 0 {
        // The sign of the smallest time stays, as in Prometheus.
        let zeros = usize::from(fraction < 100) + usize::from(fraction < 10);
        let _ = write!(out, ".{}{fraction}", &"00"[..zeros]);
    }
}

/// The time of a scalar or a string result.
pub(crate) fn scalar_time(out: &mut Vec<u8>, time_ms: i64) {
    float(out, time_ms as f64 / 1000.0);
}

/// The value of a scalar result.
pub(crate) fn scalar(out: &mut Vec<u8>, value: f64) {
    out.push(b'"');
    append_fixed(out, value);
    out.push(b'"');
}

/// A label set in one string of bytes. The strings have the order of the label sets.
pub(super) struct LabelKey;

impl LabelKey {
    pub(super) fn encode(labels: crate::storage::LabelsRef<'_>) -> Box<[u8]> {
        let length = labels
            .iter()
            .map(|label| label.name.len() + label.value.len() + 4)
            .sum();
        let mut key = Vec::with_capacity(length);
        for bytes in labels.iter().flat_map(|label| [label.name, label.value]) {
            for part in bytes.split_inclusive(|&byte| byte == 0) {
                key.extend_from_slice(part);
                if part.ends_with(b"\0") {
                    key.push(1);
                }
            }
            key.extend_from_slice(b"\0\0");
        }
        key.into()
    }

    /// Takes the next name or value from the front of a key.
    fn field(key: &mut &[u8], out: &mut Vec<u8>) {
        out.clear();
        loop {
            let zero = key
                .iter()
                .position(|&byte| byte == 0)
                .expect("a field has an end");
            let more = key[zero + 1] == 1;
            out.extend_from_slice(&key[..zero + usize::from(more)]);
            *key = &key[zero + 2..];
            if !more {
                return;
            }
        }
    }

    pub(super) fn write(mut key: &[u8], out: &mut Vec<u8>) {
        let mut field = Vec::new();
        let mut separator = b'{';
        if key.is_empty() {
            out.push(b'{');
        }
        while !key.is_empty() {
            out.push(separator);
            Self::field(&mut key, &mut field);
            quoted(out, &field, Escapes::Labels);
            out.push(b':');
            Self::field(&mut key, &mut field);
            quoted(out, &field, Escapes::Labels);
            separator = b',';
        }
        out.push(b'}');
    }
}

/// The infos and warnings of an answer.
#[derive(Default)]
pub(super) struct Notes {
    infos: Vec<Vec<u8>>,
    warnings: Vec<Vec<u8>>,
}

impl Notes {
    /// The answer shows this many of each.
    const SHOWN: usize = 10;

    pub(super) fn info(&mut self, message: &[u8]) {
        self.infos.push(message.to_vec());
    }

    pub(super) fn warning(&mut self, message: &[u8]) {
        self.warnings.push(message.to_vec());
    }

    pub(super) fn truncated(&mut self) {
        self.warning(b"results truncated due to limit");
    }

    pub(super) fn write(&self, out: &mut Vec<u8>) {
        for (name, kind, messages) in [
            ("infos", "info", &self.infos),
            ("warnings", "warning", &self.warnings),
        ] {
            if messages.is_empty() {
                continue;
            }
            let _ = write!(out, ",\"{name}\":");
            let shown = messages.iter().take(Self::SHOWN);
            for (index, message) in shown.enumerate() {
                out.push(if index == 0 { b'[' } else { b',' });
                string(out, message);
            }
            if messages.len() > Self::SHOWN {
                let hidden = messages.len() - Self::SHOWN;
                let _ = write!(out, ",\"{hidden} more {kind} annotations omitted\"");
            }
            out.push(b']');
        }
    }
}
