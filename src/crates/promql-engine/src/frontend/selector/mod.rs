// SPDX-License-Identifier: GPL-3.0-or-later
// Prometheus label-selector matching over the Go-compatible regex; see NOTICE.
use super::regex::{Failure, GoRegex, runes, separate, string, syntax, syntax_result};
use super::{ast::CompiledMatcher, work::Work};
use crate::base::accounting::{
    AccountedVec as Buffer, AllocationContext, MemoryKind, QueryAccounting,
};
use crate::base::shared::{Allocation, Strong};
use crate::storage::{Control, Interrupted};

pub(super) mod normalization;
mod normalization_data;
mod program;

use program as selector;

#[cfg(feature = "fixtures")]
pub fn inspect_normalization(input: &[u8]) -> (Vec<u8>, Vec<u8>) {
    (
        normalization::normalized_lower(input, Work::default())
            .expect("inert normalization")
            .into_unobserved(),
        normalization::lower(input, Work::default())
            .expect("inert normalization")
            .into_unobserved(),
    )
}

#[derive(Debug)]
pub struct Selector {
    program: selector::Program,
}

impl Selector {
    pub fn compile(pattern: &[u8]) -> Result<Strong<dyn CompiledMatcher>, Vec<u8>> {
        Self::compile_in(pattern, None).map_err(Buffer::into_unobserved)
    }
    pub(crate) fn compile_in(
        pattern: &[u8],
        context: Option<&AllocationContext>,
    ) -> Result<Strong<dyn CompiledMatcher>, Buffer<u8>> {
        Self::compile_checked(pattern, context, None).expect("inert selector compile")
    }
    pub(crate) fn compile_checked(
        pattern: &[u8],
        context: Option<&AllocationContext>,
        control: Option<&Control>,
    ) -> Result<Result<Strong<dyn CompiledMatcher>, Buffer<u8>>, Interrupted> {
        let work = Work::new(context, control);
        separate((|| {
            let program = selector::Program::compile(pattern, work)?;
            work.step(0)?;
            let charge = Allocation::<Self>::charge(context);
            let allocation: Box<Allocation<dyn CompiledMatcher>> =
                Box::new(Allocation::new(Self { program }));
            let result = Strong::finish(allocation, charge);
            work.step(0)?;
            Ok(result)
        })())
    }
}

impl CompiledMatcher for Selector {
    fn matches_in(&self, value: &[u8], accounting: Option<&QueryAccounting>) -> bool {
        let context =
            accounting.map(|account| AllocationContext::new(account, MemoryKind::Workspace));
        self.program
            .matches(value, Work::new(context.as_ref(), None))
            .expect("inert selector match")
    }
    fn matches_checked(
        &self,
        value: &[u8],
        accounting: Option<&QueryAccounting>,
        control: &Control,
    ) -> Result<bool, Interrupted> {
        let context =
            accounting.map(|account| AllocationContext::new(account, MemoryKind::Workspace));
        self.program.matches(
            value,
            Work {
                context: context.as_ref(),
                account: accounting,
                control: Some(control),
            },
        )
    }
}

#[cfg(test)]
mod tests {
    use super::Selector;
    use crate::base::accounting::{AllocationContext, EngineAccounting, MemoryKind};
    use crate::frontend::regex::GoRegex;

    #[test]
    fn compilation_scratch_errors_and_shared_matchers_keep_their_owners() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let context = AllocationContext::new(&account, MemoryKind::Compiled);
        for pattern in [b"(".as_slice(), b"\xff+", b"(?P<x>a)["] {
            let error = Selector::compile_in(pattern, Some(&context)).unwrap_err();
            assert_eq!(
                account.snapshot().memory[0].current,
                error.capacity() as u64
            );
            assert!(account.snapshot().memory[0].peak > error.capacity() as u64);
            assert_eq!(account.snapshot().memory[5].current, 0);
            drop(error);
            assert_eq!(account.snapshot().memory[0].current, 0);
        }
        let pattern = (0..20)
            .map(|index| format!("value{index}"))
            .collect::<Vec<_>>()
            .join("|");
        let matcher = Selector::compile_in(pattern.as_bytes(), Some(&context)).unwrap();
        let before = account.snapshot();
        assert!(before.memory[0].current > 0);
        assert!(before.memory[5].current > 0);
        let shared = matcher.clone();
        assert_eq!(account.snapshot(), before);
        drop(context);
        drop(account);
        drop(matcher);
        assert!(shared.matches(b"value17"));
        assert!(!shared.matches(b"other"));
        assert_eq!(
            engine.snapshot().memory[0].current,
            before.memory[0].current
        );
        assert_eq!(
            engine.snapshot().memory[5].current,
            before.memory[5].current
        );
        drop(shared);
        engine.snapshot().assert_memory_released();
    }

    #[test]
    fn boolean_selector_matching_does_not_export_capture_ranges() {
        use crate::storage::{Control, Interrupted};
        let engine = EngineAccounting::default();
        let compiled = engine.query();
        let context = AllocationContext::new(&compiled, MemoryKind::Compiled);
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
            let matcher = Selector::compile_in(pattern, Some(&context)).unwrap();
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
                account.snapshot().assert_memory_released();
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
        let observed = ascii.snapshot();
        println!(
            "{{\"boolean_selector_checks\":{checks},\"valid_workspace_acquired\":{},\"valid_regex_peak\":{}}}",
            observed.memory[MemoryKind::Workspace as usize].acquired,
            observed.memory[MemoryKind::RegexEstimate as usize].peak
        );
        assert!(observed.memory[MemoryKind::RegexEstimate as usize].peak > 0);
        assert!(malformed.snapshot().memory[MemoryKind::Workspace as usize].acquired > 0);
        observed.assert_memory_released();
        malformed.snapshot().assert_memory_released();
        assert_eq!(observed.memory[MemoryKind::Workspace as usize].acquired, 0);
        drop(context);
        drop(compiled);
        drop(ascii);
        drop(malformed);
        engine.snapshot().assert_memory_released();
    }

    #[test]
    fn normalization_expansion_and_failed_prefix_scratch_are_observed() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let context = AllocationContext::new(&account, MemoryKind::Workspace);
        let output = super::normalization::normalized_lower(
            "\u{fb03}A\u{301}".as_bytes(),
            super::Work::new(Some(&context), None),
        )
        .unwrap();
        assert_eq!(&*output, "ffia\u{301}".as_bytes());
        assert_eq!(
            account.snapshot().memory[1].current,
            output.capacity() as u64
        );
        assert!(account.snapshot().memory[1].peak > output.capacity() as u64);
        drop(output);
        let regex = GoRegex::compile_label_replace(b"abc").unwrap();
        assert!(regex.captures_in(b"\xffbc", Some(&context)).is_none());
        assert_eq!(account.snapshot().memory[1].current, 0);
        assert!(account.snapshot().memory[1].acquired > 0);
        assert_eq!(account.snapshot().memory[5].acquired, 0);
    }

    #[test]
    fn concurrent_searches_share_compilation_and_keep_separate_scratch_accounts() {
        let engine = EngineAccounting::default();
        let compiled = engine.query();
        let context = AllocationContext::new(&compiled, MemoryKind::Compiled);
        let matcher = Selector::compile_in(b"(?P<x>a[^0-9]+c)", Some(&context)).unwrap();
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
                    let observed = account.snapshot();
                    barrier.wait();
                    drop(execution);
                    assert!(matched.unwrap());
                    assert!(observed.memory[1].peak > 0);
                    assert!(observed.memory[5].peak > 0);
                    observed.assert_memory_released();
                });
            }
            barrier.wait();
            assert_eq!(engine.snapshot().active_executions, 2);
            barrier.wait();
        });
        assert_eq!(compiled.snapshot(), retained);
        assert_eq!(engine.snapshot().active_executions, 0);
        drop(context);
        drop(compiled);
        drop(matcher);
        engine.snapshot().assert_memory_released();
    }
}
