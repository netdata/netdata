// SPDX-License-Identifier: GPL-3.0-or-later
//! The functions of `sys::text`.
use super::{Shared, State, opaque, pointer_or_empty, with};
use crate::sys::text::STRING;
use std::{
    ffi::{CStr, CString, c_char},
    rc::Rc,
};

impl State {
    /// Gives one reference on a text to Rust.
    pub(super) fn give(&mut self, text: &Shared) -> *mut STRING {
        let Some(text) = text else {
            return opaque(None);
        };
        let address = Rc::as_ptr(text).addr();
        let held = self
            .texts_held
            .entry(address)
            .or_insert_with(|| (text.clone(), 0));
        held.1 += 1;
        opaque(Some(address))
    }

    /// The text, if Rust holds it. If not, the test fails.
    fn held_text(&mut self, function: &str, string: *const STRING) -> Option<Rc<CString>> {
        if string.is_null() {
            return None;
        }
        let held = self.texts_held.get(&string.addr());
        let text = held.map(|(text, _)| text.clone());
        if text.is_none() {
            self.fault(format!("{function} gets a text that is not held"));
        }
        text
    }
}

agent_functions! { text:
    fn string_dup(string: *mut STRING) -> *mut STRING {
        with(|state| {
            let text = state.held_text("string_dup", string);
            state.give(&text)
        })
    }

    fn string_freez(string: *mut STRING) {
        with(|state| {
            if state.held_text("string_freez", string).is_none() {
                return;
            }
            let (_, held) = state.texts_held.get_mut(&string.addr()).expect("a held text");
            *held -= 1;
            if *held == 0 {
                state.texts_held.remove(&string.addr());
            }
        });
    }

    fn string2str(string: *const STRING) -> *const c_char {
        with(|state| pointer_or_empty(state.held_text("string2str", string).as_deref()))
    }

    fn string_strlen(string: *const STRING) -> usize {
        with(|state| {
            let text = state.held_text("string_strlen", string);
            text.map_or(0, |text| text.count_bytes())
        })
    }

    fn prometheus_rrdlabels_sanitize_name(
        dst: *mut c_char,
        src: *const c_char,
        dst_size: usize,
    ) -> usize {
        // SAFETY: the caller gives a text with a NUL at the end.
        let name = exporter_name(unsafe { CStr::from_ptr(src) }.to_bytes());
        let len = name.len().min(dst_size - 1);
        // SAFETY: `dst` has room for `dst_size` bytes, which is more than `len`.
        unsafe { dst.copy_from_nonoverlapping(name.as_ptr().cast(), len) };
        // SAFETY: as above.
        unsafe { dst.add(len).write(0) };
        len
    }
}

/// What `text_sanitize` does with the letters of the exporter.
fn exporter_name(name: &[u8]) -> Vec<u8> {
    let start = |byte: &u8| byte.is_ascii_graphic() || !byte.is_ascii();
    let start = name.iter().position(start).unwrap_or(name.len());
    let mut out = Vec::new();
    let mut in_character = false;
    for &byte in &name[start..] {
        // A character of several bytes becomes one `_`: the bytes 10xxxxxx after its first one are skipped.
        let continues = byte & 0xC0 == 0x80;
        if continues && in_character {
            continue;
        }
        in_character = byte & 0xC0 == 0xC0;
        let keep = byte.is_ascii_alphanumeric() || byte == b':';
        out.push(if keep { byte } else { b'_' });
    }
    if out.iter().all(|byte| *byte == b'_') {
        out.clear();
    }
    out
}
