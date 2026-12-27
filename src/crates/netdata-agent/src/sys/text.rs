// SPDX-License-Identifier: GPL-3.0-or-later
//! The shared strings of the Agent (`src/libnetdata/string/string.c`), and the names of its Prometheus exporter
//! (`src/libnetdata/sanitizers/sanitizers-labels.c`). All of these functions exist without Rust.
use super::*;

agent_types! {
    /// A counted text that the whole Agent shares. Equal texts have the same address while one of them lives.
    STRING = struct netdata_string;
}

unsafe extern "C" {
    /// Takes one more reference on a string that the caller holds, and returns the same pointer.
    ///
    /// Takes no lock. Null is allowed and returns null.
    pub fn string_dup(string: *mut STRING) -> *mut STRING;

    /// Gives back one reference. The caller does not use the string again.
    ///
    /// May take the lock of the index of the strings. Null is allowed and does nothing.
    pub fn string_freez(string: *mut STRING);

    /// The bytes of the string, with a NUL at the end. They stay where they are, and unchanged, as long as the caller
    /// holds the string.
    ///
    /// Takes no lock. Null is allowed and gives an empty text; the result is never null.
    pub fn string2str(string: *const STRING) -> *const c_char;

    /// The number of bytes without the NUL at the end.
    ///
    /// Takes no lock. Null is allowed and gives 0.
    pub fn string_strlen(string: *const STRING) -> usize;

    /// Writes the name that the Prometheus exporter of the Agent gives to `src`, with a NUL at the end, and returns its
    /// length without the NUL.
    ///
    /// `src` ends with a NUL. `dst` has room for `dst_size` bytes, which is more than 0; a result that does not fit is
    /// cut. The result is never longer than `src`. Takes no lock and keeps no pointer.
    pub fn prometheus_rrdlabels_sanitize_name(
        dst: *mut c_char,
        src: *const c_char,
        dst_size: usize,
    ) -> usize;
}
