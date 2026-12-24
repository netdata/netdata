// SPDX-License-Identifier: GPL-3.0-or-later
//! Texts of the Agent.
use crate::sys::text as sys;
use std::{
    ffi::{CStr, CString, c_char},
    fmt,
    hash::{Hash, Hasher},
    ptr::NonNull,
};

/// A text that the whole Agent shares, such as the name of a chart. It never changes.
///
/// A copy is cheap: it is one more reference. Two texts are compared by their address, which is right because equal
/// texts are one. The bytes are mostly UTF-8, but nothing promises it.
///
/// The bytes do not outlive the text:
/// ```compile_fail,E0505
/// fn example(text: netdata_agent::Text) {
///     let bytes = text.as_bytes();
///     drop(text);
///     assert!(bytes.is_empty());
/// }
/// ```
/// ```no_run
/// fn example(text: netdata_agent::Text) {
///     let bytes = text.as_bytes();
///     assert!(bytes.is_empty());
///     drop(text);
/// }
/// ```
///
/// Invariant: the text owns one reference on `string`, and `bytes` are the bytes of `string`. The empty text has a null
/// `string` and no reference.
pub struct Text {
    string: *mut sys::STRING,
    bytes: NonNull<[u8]>,
}

impl Text {
    /// Takes over one reference.
    ///
    /// # Safety
    /// The caller owns a reference on `string` and does not use it again. Null needs none.
    pub(crate) unsafe fn from_raw(string: *mut sys::STRING) -> Self {
        let bytes = if string.is_null() {
            NonNull::from(&[])
        } else {
            // SAFETY: the caller holds the string.
            let len = unsafe { sys::string_strlen(string) };
            // SAFETY: the caller holds the string, and the result is never null.
            let start = unsafe { NonNull::new_unchecked(sys::string2str(string).cast_mut()) };
            NonNull::slice_from_raw_parts(start.cast(), len)
        };
        Self { string, bytes }
    }

    /// The bytes of the text, without a NUL at the end.
    #[inline]
    pub fn as_bytes(&self) -> &[u8] {
        // SAFETY: the bytes of a string do not change and stay where they are while this value holds the string.
        unsafe { self.bytes.as_ref() }
    }
}

impl Clone for Text {
    fn clone(&self) -> Self {
        // SAFETY: this value holds the string, and null is allowed.
        let string = unsafe { sys::string_dup(self.string) };
        Self {
            string,
            bytes: self.bytes,
        }
    }
}

impl Drop for Text {
    fn drop(&mut self) {
        // SAFETY: this value owns one reference and gives it back once. Null is allowed.
        unsafe { sys::string_freez(self.string) }
    }
}

impl PartialEq for Text {
    fn eq(&self, other: &Self) -> bool {
        self.string == other.string
    }
}

impl Eq for Text {}

impl Hash for Text {
    fn hash<H: Hasher>(&self, state: &mut H) {
        self.string.hash(state);
    }
}

impl fmt::Debug for Text {
    fn fmt(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(formatter, "\"{}\"", self.as_bytes().escape_ascii())
    }
}

/// The name that the Agent's own Prometheus exporter gives to `name`: `system_cpu` for `system.cpu`.
///
/// It keeps ASCII letters, digits, `_` and `:`, and any other character becomes one `_`, except that spaces and control
/// characters at the start go. A name of which only `_` would be left gets the empty name, and so does one that no
/// object of the Agent can have because it has a NUL byte.
pub fn prometheus_name(name: &[u8]) -> Vec<u8> {
    let Some(name) = c_text(name) else {
        return Vec::new();
    };
    let mut out = vec![0; name.count_bytes() + 1];
    // SAFETY: `name` ends with a NUL, and `out` has the size that is given.
    let len = unsafe {
        sys::prometheus_rrdlabels_sanitize_name(out.as_mut_ptr().cast(), name.as_ptr(), out.len())
    };
    out.truncate(len);
    out
}

/// A text for a lookup in C. An empty one, or one with a NUL byte, cannot be the name of anything there.
pub(crate) fn c_text(text: &[u8]) -> Option<CString> {
    CString::new(text).ok().filter(|text| !text.is_empty())
}

/// # Safety
/// `text` ends with a NUL. It stays where it is, and unchanged, for `'a`.
pub(crate) unsafe fn borrowed<'a>(text: *const c_char) -> &'a [u8] {
    // SAFETY: the caller promises what this needs.
    unsafe { CStr::from_ptr(text) }.to_bytes()
}
