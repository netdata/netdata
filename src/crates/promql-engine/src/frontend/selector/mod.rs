// SPDX-License-Identifier: GPL-3.0-or-later
// Prometheus label-selector matching over the Go-compatible regex; see NOTICE.
use super::regex::{Failure, GoRegex, runes, separate, string, syntax, syntax_result};
use super::{ast::CompiledMatcher, work::Work};
use crate::base::accounting::QueryAccounting;
use crate::storage::{Control, Interrupted};
use std::sync::Arc;

pub(super) mod normalization;
mod normalization_data;
mod program;

use program as selector;

#[cfg(feature = "fixtures")]
pub fn inspect_normalization(input: &[u8]) -> (Vec<u8>, Vec<u8>) {
    (
        normalization::normalized_lower(input, Work::default()).expect("inert normalization"),
        normalization::lower(input, Work::default()).expect("inert normalization"),
    )
}

#[derive(Debug)]
pub struct Selector {
    program: selector::Program,
}

impl Selector {
    pub(crate) fn compile_checked(
        pattern: &[u8],
        account: Option<&QueryAccounting>,
        control: Option<&Control>,
    ) -> Result<Result<Arc<dyn CompiledMatcher>, Vec<u8>>, Interrupted> {
        let work = Work::new(account, control);
        separate((|| {
            let program = selector::Program::compile(pattern, work)?;
            work.step(0)?;
            let result: Arc<dyn CompiledMatcher> = Arc::new(Self { program });
            work.step(0)?;
            Ok(result)
        })())
    }
}

impl CompiledMatcher for Selector {
    fn matches_in(&self, value: &[u8], accounting: Option<&QueryAccounting>) -> bool {
        self.program
            .matches(value, Work::new(accounting, None))
            .expect("inert selector match")
    }
    fn matches_checked(
        &self,
        value: &[u8],
        accounting: Option<&QueryAccounting>,
        control: &Control,
    ) -> Result<bool, Interrupted> {
        self.program.matches(
            value,
            Work {
                account: accounting,
                control: Some(control),
            },
        )
    }
}

#[cfg(test)]
mod tests {
    use super::Selector;
    use crate::base::accounting::EngineAccounting;
    use crate::frontend::regex::GoRegex;

    #[test]
    fn compilation_errors_and_shared_matchers_count_into_their_accounts() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        for pattern in [b"(".as_slice(), b"\xff+", b"(?P<x>a)["] {
            assert!(Selector::compile(pattern).is_err());
        }
        let pattern = (0..20)
            .map(|index| format!("value{index}"))
            .collect::<Vec<_>>()
            .join("|");
        let matcher = Selector::compile(pattern.as_bytes()).unwrap();
        let before = account.snapshot();
        let shared = matcher.clone();
        assert_eq!(account.snapshot(), before);
        drop(account);
        drop(matcher);
        assert!(shared.matches_in(b"value17", None));
        assert!(!shared.matches_in(b"other", None));
    }

    #[test]
    fn boolean_selector_matching_does_not_export_capture_ranges() {
        use crate::storage::{Control, Interrupted};
        let engine = EngineAccounting::default();
        let compiled = engine.query();
        let ascii = engine.query();
        let malformed = engine.query();
        let control = Control::default();
        let mut checks = 0;
        for (pattern, subjects) in [
            (
                b"(worker|db)-[0-9]+".as_slice(),
                [
                    (b"worker-17".as_slice(), true),
                    (b"db-7", true),
                    (b"worker-x", false),
                    (b"worker-17\n", false),
                    (b"", false),
                    (b"\xff", false),
                ]
                .as_slice(),
            ),
            (
                b"a[^0-9]+c".as_slice(),
                [
                    (b"abc".as_slice(), true),
                    (b"a\nc", true),
                    (b"a9c", false),
                    (b"ac", false),
                    ("a\u{fffd}c".as_bytes(), true),
                    (b"a\xffbc", true),
                    (b"a\xff9c", false),
                ]
                .as_slice(),
            ),
            (
                b"[a-c]*".as_slice(),
                [
                    (b"abc".as_slice(), true),
                    (b"", true),
                    (b"d", false),
                    ("\u{e9}".as_bytes(), false),
                    (b"\xff", false),
                ]
                .as_slice(),
            ),
        ] {
            let matcher = Selector::compile(pattern).unwrap();
            let captures = GoRegex::compile_label_replace(pattern).unwrap();
            let retained = compiled.snapshot();
            for &(subject, expected) in subjects {
                let account = if std::str::from_utf8(subject).is_ok() {
                    &ascii
                } else {
                    &malformed
                };
                assert_eq!(
                    matcher.matches_checked(subject, Some(account), &control),
                    Ok(expected),
                    "{pattern:?} {subject:?}"
                );
                assert_eq!(captures.captures(subject).is_some(), expected);
                checks += 1;
            }
            let expired = Control {
                deadline: Some(std::time::Instant::now()),
                ..Control::default()
            };
            assert_eq!(
                matcher.matches_checked(b"", Some(&ascii), &expired),
                Err(Interrupted::Deadline)
            );
            let cancelled = Control::default();
            cancelled.cancellation.cancel();
            assert_eq!(
                matcher.matches_checked(b"", Some(&ascii), &cancelled),
                Err(Interrupted::Cancelled)
            );
            assert_eq!(compiled.snapshot(), retained);
        }
        assert_eq!(checks, 18);
    }

    #[test]
    fn normalization_expansion_and_failed_prefix_scratch_are_observed() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let output = super::normalization::normalized_lower(
            "\u{fb03}A\u{301}".as_bytes(),
            super::Work::new(Some(&account), None),
        )
        .unwrap();
        assert_eq!(&*output, "ffia\u{301}".as_bytes());
        drop(output);
        let regex = GoRegex::compile_label_replace(b"abc").unwrap();
        assert!(regex.captures_in(b"\xffbc", Some(&account)).is_none());
    }

    #[test]
    fn concurrent_searches_share_compilation_and_keep_separate_counts() {
        let engine = EngineAccounting::default();
        let compiled = engine.query();
        let matcher = Selector::compile(b"(?P<x>a[^0-9]+c)").unwrap();
        let retained = compiled.snapshot();
        let barrier = std::sync::Barrier::new(3);
        std::thread::scope(|scope| {
            for _ in 0..2 {
                let engine = &engine;
                let matcher = &matcher;
                let barrier = &barrier;
                scope.spawn(move || {
                    let account = engine.query();
                    let execution = account.execution();
                    barrier.wait();
                    let matched = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
                        (0..32).all(|_| {
                            matcher.matches_in(b"a\xffbc", Some(&account))
                                && !matcher.matches_in(b"a\xff9c", Some(&account))
                        })
                    }));
                    barrier.wait();
                    drop(execution);
                    assert!(matched.unwrap());
                });
            }
            barrier.wait();
            assert_eq!(engine.snapshot().active_executions, 2);
            barrier.wait();
        });
        assert_eq!(compiled.snapshot(), retained);
        assert_eq!(engine.snapshot().active_executions, 0);
    }
}
