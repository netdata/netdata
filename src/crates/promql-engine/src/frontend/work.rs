// SPDX-License-Identifier: GPL-3.0-or-later
use crate::base::accounting::QueryAccounting;
use std::fmt;

/// Counts the work of the frontend, for the callers that observe it.
#[derive(Clone, Copy, Default)]
pub(super) struct Work<'a> {
    pub(super) account: Option<&'a QueryAccounting>,
}

impl<'a> Work<'a> {
    pub(super) fn new(account: Option<&'a QueryAccounting>) -> Self {
        Work { account }
    }

    pub(super) fn step(self, units: usize) {
        if let Some(account) = self.account {
            account.work(units as u64);
        }
    }

    pub(super) fn copy(self, bytes: &[u8]) -> Vec<u8> {
        self.step(bytes.len());
        bytes.to_vec()
    }

    pub(super) fn extend(self, target: &mut Vec<u8>, bytes: &[u8]) {
        self.step(bytes.len());
        target.extend_from_slice(bytes);
    }

    pub(super) fn contains(self, bytes: &[u8], byte: u8) -> bool {
        self.step(bytes.len());
        bytes.contains(&byte)
    }

    pub(super) fn equal(self, left: &[u8], right: &[u8]) -> bool {
        if left.len() == right.len() {
            self.step(left.len());
        }
        left == right
    }

    pub(super) fn valid_utf8(self, bytes: &[u8]) -> bool {
        match std::str::from_utf8(bytes) {
            Ok(_) => {
                self.step(bytes.len());
                true
            }
            Err(error) => {
                self.step(error.valid_up_to() + 1);
                false
            }
        }
    }

    pub(super) fn format(self, arguments: fmt::Arguments<'_>) -> Vec<u8> {
        let text = fmt::format(arguments).into_bytes();
        self.step(text.len());
        text
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::base::accounting::EngineAccounting;

    fn check_utf8(work: Work<'_>, bytes: &[u8]) {
        let expected = std::str::from_utf8(bytes);
        let before = work.account.map(|account| account.snapshot().work);
        assert_eq!(work.valid_utf8(bytes), expected.is_ok(), "{bytes:?}");
        if let Some(before) = before {
            let consumed = match expected {
                Ok(_) => bytes.len(),
                Err(error) => error.valid_up_to() + 1,
            };
            assert_eq!(
                work.account.unwrap().snapshot().work - before,
                consumed as u64
            );
        }
    }

    #[test]
    fn utf8_validation_matches_byte_and_scalar_boundaries() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let work = Work::new(Some(&account));
        for byte in 0..=255 {
            check_utf8(work, &[byte]);
            for next in 0..=255 {
                check_utf8(Work::default(), &[byte, next]);
            }
        }
        for bytes in [
            b"".as_slice(),
            b"ascii\0text",
            b"\xef\xbf\xbd",
            b"\xf4\x8f\xbf\xbf",
        ] {
            check_utf8(work, bytes);
        }
        for width in [0, 1, 1021, 1022, 1023, 1024, 1025, 2045, 2046, 2047, 2048] {
            for rune in ["\u{e9}", "\u{20ac}", "\u{1f600}", "\u{fffd}"] {
                let bytes = [
                    vec![b'a'; width],
                    rune.as_bytes().to_vec(),
                    vec![b'b'; 2050],
                ]
                .concat();
                check_utf8(work, &bytes);
            }
        }
    }

    #[test]
    fn utf8_validation_charges_only_through_the_first_malformed_byte() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let work = Work::new(Some(&account));
        for malformed in [
            b"\x80".as_slice(),
            b"\xc0\x80",
            b"\xe1\x80A",
            b"\xed\xa0\x80",
            b"\xf4\x90\x80\x80",
            b"\xf5\x80\x80\x80",
            b"\xc2",
            b"\xe2\x82",
            b"\xf0\x9f\x98",
        ] {
            for prefix in [0, 1, 1022, 1023, 1024, 1025, 2047, 2048] {
                for tail in [b"".as_slice(), &vec![b'z'; 2050]] {
                    let bytes = [vec![b'a'; prefix], malformed.to_vec(), tail.to_vec()].concat();
                    check_utf8(work, &bytes);
                }
            }
        }
    }
}
