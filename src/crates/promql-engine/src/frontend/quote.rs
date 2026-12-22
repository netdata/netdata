// SPDX-License-Identifier: GPL-3.0-or-later
// Go-compatible diagnostics, derived from Go 1.27.1 strconv/quote.go and fmt/format.go.
// Copyright 2009 The Go Authors. See LICENSE-GO-BSD.
use go_regex::{decode_rune, is_print};
use std::fmt::{self, Write};

pub(crate) fn valid_utf8(
    bytes: &[u8],
    account: &crate::base::accounting::QueryAccounting,
    control: &crate::storage::Control,
) -> Result<bool, crate::storage::Interrupted> {
    super::work::Work::new(Some(account), Some(control)).valid_utf8(bytes)
}

fn write_escaped(r: u32, delimiter: char, out: &mut impl std::fmt::Write) -> std::fmt::Result {
    if r == delimiter as u32 || r == b'\\' as u32 {
        return write!(out, "\\{}", char::from_u32(r).unwrap());
    }
    if is_print(r) {
        return out.write_char(char::from_u32(r).unwrap());
    }
    match r {
        7 => out.write_str("\\a"),
        8 => out.write_str("\\b"),
        12 => out.write_str("\\f"),
        10 => out.write_str("\\n"),
        13 => out.write_str("\\r"),
        9 => out.write_str("\\t"),
        11 => out.write_str("\\v"),
        0..=31 | 0x7f => write!(out, "\\x{r:02x}"),
        0..=0xffff => write!(out, "\\u{r:04x}"),
        _ => write!(out, "\\U{r:08x}"),
    }
}
pub(super) struct Rune(i32);
impl fmt::Display for Rune {
    fn fmt(&self, out: &mut fmt::Formatter<'_>) -> fmt::Result {
        let rune = char::from_u32(self.0 as u32).map_or(0xfffd, |c| c as u32);
        out.write_char('\'')?;
        write_escaped(rune, '\'', out)?;
        out.write_char('\'')
    }
}
pub(super) fn rune(rune: i32) -> Rune {
    Rune(rune)
}
pub(super) struct UnicodeRune(i32);
impl fmt::Display for UnicodeRune {
    fn fmt(&self, out: &mut fmt::Formatter<'_>) -> fmt::Result {
        let rune = self.0;
        if rune >= 0 && is_print(rune as u32) {
            write!(
                out,
                "U+{:04X} '{}'",
                rune,
                char::from_u32(rune as u32).unwrap()
            )
        } else {
            write!(out, "U+{:04X}", i64::from(rune) as u64)
        }
    }
}
pub(super) fn unicode_rune(rune: i32) -> UnicodeRune {
    UnicodeRune(rune)
}

pub(super) struct Quoted<'a>(&'a [u8]);
impl fmt::Display for Quoted<'_> {
    fn fmt(&self, out: &mut fmt::Formatter<'_>) -> fmt::Result {
        write_bytes(self.0, out)
    }
}
pub(super) fn quoted(bytes: &[u8]) -> Quoted<'_> {
    Quoted(bytes)
}

pub(crate) fn write_bytes(mut bytes: &[u8], out: &mut impl std::fmt::Write) -> std::fmt::Result {
    out.write_char('"')?;
    while !bytes.is_empty() {
        let (r, width) = decode_rune(bytes);
        if r == 0xfffd && width == 1 {
            write!(out, "\\x{:02x}", bytes[0])?;
        } else {
            write_escaped(r as u32, '"', out)?;
        }
        bytes = &bytes[width..];
    }
    out.write_char('"')
}
