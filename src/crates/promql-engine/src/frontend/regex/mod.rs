// SPDX-License-Identifier: GPL-3.0-or-later
// Go-compatible frontend over an explicit regex-automata NFA; see NOTICE.
use std::ops::Range;

use regex_automata::{Input, nfa::thompson::pikevm::PikeVM, util::captures::Captures};

#[cfg(test)]
use crate::frontend::selector::{Selector, normalization};
use env::{
    AllocationContext, Buffer, Control, Interrupted, MemoryKind, MemoryLease, Work, decode_rune,
};

#[derive(Debug)]
pub(super) enum Failure<E> {
    Error(E),
    Interrupted(Interrupted),
}
impl<E> From<Interrupted> for Failure<E> {
    fn from(error: Interrupted) -> Self {
        Self::Interrupted(error)
    }
}
pub(super) fn separate<T, E>(result: Result<T, Failure<E>>) -> Result<Result<T, E>, Interrupted> {
    match result {
        Ok(value) => Ok(Ok(value)),
        Err(Failure::Error(error)) => Ok(Err(error)),
        Err(Failure::Interrupted(error)) => Err(error),
    }
}
pub(super) fn syntax_result<T>(
    result: Result<T, Failure<syntax::Error>>,
    work: Work<'_>,
) -> Result<T, Failure<Buffer<u8>>> {
    match result {
        Ok(value) => Ok(value),
        Err(Failure::Error(error)) => Err(Failure::Error(error.bytes_checked(work)?)),
        Err(Failure::Interrupted(error)) => Err(Failure::Interrupted(error)),
    }
}

macro_rules! buffer {
    ($context:expr; $($value:expr),* $(,)?) => {
        Buffer::from_iter_in([$($value),*], $context)
    };
}
pub(super) use buffer;

mod env;
mod nfa;
mod program;
pub(super) mod runes;
pub(super) mod string;
pub(super) mod syntax;
pub(super) mod unicode;

use syntax::Tree;

struct Subject<'a> {
    original: &'a [u8],
    bytes: Option<Buffer<u8>>,
    original_offsets: Buffer<usize>,
}

impl<'a> Subject<'a> {
    fn new(original: &'a [u8], work: Work<'_>) -> Result<Self, Interrupted> {
        work.step(0)?;
        let context = work.context;
        if work.valid_utf8(original)? {
            return Ok(Self {
                original,
                bytes: None,
                original_offsets: Buffer::new_in(None),
            });
        }
        let mut bytes = Buffer::new_in(context);
        let mut offsets = buffer![context; 0];
        let mut position = 0;
        while position < original.len() {
            work.step(1)?;
            let (rune, width) = decode_rune(&original[position..]);
            let mut buffer = [0; 4];
            let encoded = char::from_u32(rune as u32)
                .unwrap()
                .encode_utf8(&mut buffer)
                .as_bytes();
            bytes.extend_from_slice(encoded);
            for _ in 1..encoded.len() {
                offsets.push(position);
            }
            position += width;
            offsets.push(position);
        }
        Ok(Self {
            original,
            bytes: Some(bytes),
            original_offsets: offsets,
        })
    }

    fn bytes(&self) -> &[u8] {
        self.bytes.as_deref().unwrap_or(self.original)
    }

    fn offset(&self, normalized: usize) -> usize {
        if self.original_offsets.is_empty() {
            normalized
        } else {
            self.original_offsets[normalized]
        }
    }

    fn normalized_offset(&self, original: usize, work: Work<'_>) -> Result<usize, Interrupted> {
        work.step(0)?;
        if self.original_offsets.is_empty() {
            return Ok(original);
        }
        let (mut begin, mut end) = (0, self.original_offsets.len());
        while begin < end {
            work.step(1)?;
            let middle = begin + (end - begin) / 2;
            if self.original_offsets[middle] < original {
                begin = middle + 1;
            } else {
                end = middle;
            }
        }
        Ok(begin)
    }
}

#[derive(Debug)]
pub struct GoRegex {
    pub(super) program: PikeVM,
    pub(super) prefix: Buffer<u8>,
    names: Buffer<Buffer<u8>>,
    _estimate: Option<MemoryLease>,
}

impl GoRegex {
    fn compile_work(
        pattern: &[u8],
        work: Work<'_>,
        capture_groups: bool,
    ) -> Result<Self, Failure<Buffer<u8>>> {
        work.step(0)?;
        let tree = syntax_result(syntax::parse_standard_in(pattern, syntax::PERL, work), work)?;
        Self::from_tree(tree, work, capture_groups)
    }
    pub(crate) fn compile_label_replace_checked(
        pattern: &[u8],
        context: Option<&AllocationContext>,
        control: &Control,
    ) -> Result<Result<Self, Buffer<u8>>, Interrupted> {
        separate(Self::compile_anchored_work(
            pattern,
            Work::new(context, Some(control)),
            true,
        ))
    }
    pub(super) fn compile_anchored_work(
        pattern: &[u8],
        work: Work<'_>,
        capture_groups: bool,
    ) -> Result<Self, Failure<Buffer<u8>>> {
        work.step(0)?;
        let mut anchored = work.copy(b"^(?s:")?;
        work.extend(&mut anchored, pattern)?;
        work.extend(&mut anchored, b")$")?;
        Self::compile_work(&anchored, work, capture_groups)
    }
    fn from_tree(
        mut tree: Tree,
        work: Work<'_>,
        capture_groups: bool,
    ) -> Result<Self, Failure<Buffer<u8>>> {
        let flat = program::Program::compile(&mut tree, work)?;
        let (program, prefix, estimate) = nfa::build(&flat, work, capture_groups)?;
        work.step(0)?;
        Ok(Self {
            program,
            prefix,
            names: tree.names,
            _estimate: estimate,
        })
    }

    pub(crate) fn captures_checked(
        &self,
        original: &[u8],
        context: Option<&AllocationContext>,
        control: &Control,
    ) -> Result<Option<Buffer<Option<Range<usize>>>>, Interrupted> {
        self.captures_work(original, Work::new(context, Some(control)))
    }
    fn captures_work(
        &self,
        original: &[u8],
        work: Work<'_>,
    ) -> Result<Option<Buffer<Option<Range<usize>>>>, Interrupted> {
        let subject = Subject::new(original, work)?;
        self.captures_subject(&subject, 0, work)
    }
    pub(super) fn matches_work(
        &self,
        original: &[u8],
        work: Work<'_>,
    ) -> Result<bool, Interrupted> {
        let subject = Subject::new(original, work)?;
        self.search_subject(&subject, 0, false, work, |matched, _| Ok(matched))
    }
    fn captures_subject(
        &self,
        subject: &Subject<'_>,
        start: usize,
        work: Work<'_>,
    ) -> Result<Option<Buffer<Option<Range<usize>>>>, Interrupted> {
        self.search_subject(subject, start, true, work, |matched, captures| {
            if !matched {
                return Ok(None);
            }
            let captures = captures.expect("capture search has storage");
            Ok(Some(work.collect((0..self.names.len()).map(|index| {
                captures
                    .get_group(index)
                    .map(|span| subject.offset(span.start)..subject.offset(span.end))
            }))?))
        })
    }
    // Finish while scratch remains alive to preserve capture-export accounting overlap.
    fn search_subject<T>(
        &self,
        subject: &Subject<'_>,
        start: usize,
        capture: bool,
        work: Work<'_>,
        finish: impl FnOnce(bool, Option<&Captures>) -> Result<T, Interrupted>,
    ) -> Result<T, Interrupted> {
        work.step(0)?;
        if !work.starts(subject.original, &self.prefix)? {
            return finish(false, None);
        }
        // Backend cache creation and search are atomic from this interface.
        let mut cache = self.program.create_cache();
        let mut captures = capture.then(|| self.program.create_captures());
        let capture_bytes = captures.as_ref().map_or(0, |c| size_of_val(c.slots()));
        let mut estimate = work.context.map(|context| {
            context
                .with_kind(MemoryKind::RegexEstimate)
                .hold((cache.memory_usage() + capture_bytes) as u64)
        });
        work.step(0)?;
        let input = Input::new(subject.bytes())
            .span(subject.normalized_offset(start, work)?..subject.bytes().len());
        work.step(0)?;
        let matched = if let Some(captures) = &mut captures {
            self.program.search(&mut cache, &input, captures);
            captures.is_match()
        } else {
            self.program
                .search_slots(&mut cache, &input, &mut [])
                .is_some()
        };
        if let Some(estimate) = &mut estimate {
            estimate.resize((cache.memory_usage() + capture_bytes) as u64);
        }
        work.step(0)?;
        finish(matched, captures.as_ref())
    }

    /// Supplemental Go FindAll qualification; production label replacement uses one anchored match.
    #[cfg(feature = "fixtures")]
    pub fn captures_all(&self, original: &[u8]) -> Vec<Vec<Option<Range<usize>>>> {
        let subject = Subject::new(original, Work::default()).expect("inert subject");
        let mut result = Vec::new();
        let mut position = 0;
        let mut previous_end = None;
        while position <= original.len() {
            let Some(captures) = self
                .captures_subject(&subject, position, Work::default())
                .expect("inert regex capture")
            else {
                break;
            };
            let whole = captures[0].as_ref().unwrap();
            let accept = if whole.end == position {
                let accept = previous_end != Some(whole.start);
                let (_, width) = decode_rune(&original[position..]);
                position = if width == 0 {
                    original.len() + 1
                } else {
                    position + width
                };
                accept
            } else {
                position = whole.end;
                true
            };
            previous_end = Some(whole.end);
            if accept {
                result.push(captures.into_unobserved());
            }
        }
        result
    }

    pub(crate) fn expand_checked<E: From<Interrupted>>(
        &self,
        template: &[u8],
        original: &[u8],
        captures: &[Option<Range<usize>>],
        context: Option<&AllocationContext>,
        control: &Control,
        check_length: impl Fn(usize) -> Result<(), E>,
    ) -> Result<Buffer<u8>, E> {
        self.expand_work(
            template,
            original,
            captures,
            Work::new(context, Some(control)),
            check_length,
        )
    }
    fn expand_work<E: From<Interrupted>>(
        &self,
        template: &[u8],
        original: &[u8],
        captures: &[Option<Range<usize>>],
        work: Work<'_>,
        check_length: impl Fn(usize) -> Result<(), E>,
    ) -> Result<Buffer<u8>, E> {
        work.step(0)?;
        let mut output = work.buffer();
        let append = |output: &mut Buffer<u8>, bytes: &[u8]| -> Result<(), E> {
            check_length(output.len().saturating_add(bytes.len()))?;
            Ok(work.extend(output, bytes)?)
        };
        let mut position = 0;
        while let Some(relative) = work.find(&template[position..], b"$")? {
            work.step(1)?;
            let dollar = position + relative;
            append(&mut output, &template[position..dollar])?;
            position = dollar + 1;
            if template.get(position) == Some(&b'$') {
                check_length(output.len().saturating_add(1))?;
                output.push(b'$');
                position += 1;
                continue;
            }
            let brace = template.get(position) == Some(&b'{');
            let begin = position + usize::from(brace);
            let mut end = begin;
            while end < template.len() {
                work.step(1)?;
                let (rune, width) = decode_rune(&template[end..]);
                if rune != i32::from(b'_') && !runes::is_letter_or_digit(rune as u32) {
                    break;
                }
                end += width;
            }
            if end == begin || brace && template.get(end) != Some(&b'}') {
                check_length(output.len().saturating_add(1))?;
                output.push(b'$');
                continue;
            }
            let name = &template[begin..end];
            position = end + usize::from(brace);
            let mut number = Some(0usize);
            for &byte in name {
                work.step(1)?;
                number = number
                    .filter(|&n| byte.is_ascii_digit() && n < 100_000_000)
                    .map(|n| n * 10 + usize::from(byte - b'0'));
            }
            if name.len() > 1 && name[0] == b'0' {
                number = None;
            }
            let range = if let Some(index) = number {
                captures.get(index).and_then(|range| range.as_ref())
            } else {
                let mut found = None;
                for (candidate, range) in self.names.iter().zip(captures) {
                    work.step(1)?;
                    if work.equal(candidate, name)?
                        && let Some(range) = range.as_ref()
                    {
                        found = Some(range);
                        break;
                    }
                }
                found
            };
            if let Some(range) = range {
                append(&mut output, &original[range.clone()])?;
            }
        }
        append(&mut output, &template[position..])?;
        Ok(output)
    }
}

#[cfg(feature = "fixtures")]
pub use syntax::Error as SyntaxError;

#[cfg(feature = "fixtures")]
pub use program::Inspection as ProgramInspection;

/// Inert entry points of the frontend helper and the unit tests; the product compiles, captures and expands
/// through the controlled `_checked` forms.
#[cfg(any(test, feature = "fixtures"))]
fn inert<T, E>(result: Result<T, Failure<E>>) -> Result<T, E> {
    separate(result).expect("inert regex work")
}

#[cfg(any(test, feature = "fixtures"))]
impl GoRegex {
    pub fn compile(pattern: &[u8]) -> Result<Self, Vec<u8>> {
        Self::compile_in(pattern, None).map_err(Buffer::into_unobserved)
    }

    pub(crate) fn compile_in(
        pattern: &[u8],
        context: Option<&AllocationContext>,
    ) -> Result<Self, Buffer<u8>> {
        inert(Self::compile_work(pattern, Work::new(context, None), true))
    }
    pub fn compile_label_replace(pattern: &[u8]) -> Result<Self, Vec<u8>> {
        Self::compile_label_replace_in(pattern, None).map_err(Buffer::into_unobserved)
    }
    pub(crate) fn compile_label_replace_in(
        pattern: &[u8],
        context: Option<&AllocationContext>,
    ) -> Result<Self, Buffer<u8>> {
        inert(Self::compile_anchored_work(
            pattern,
            Work::new(context, None),
            true,
        ))
    }
    pub fn names(&self) -> &[Buffer<u8>] {
        &self.names
    }

    pub fn captures(&self, original: &[u8]) -> Option<Vec<Option<Range<usize>>>> {
        self.captures_in(original, None)
            .map(Buffer::into_unobserved)
    }

    pub(crate) fn captures_in(
        &self,
        original: &[u8],
        context: Option<&AllocationContext>,
    ) -> Option<Buffer<Option<Range<usize>>>> {
        self.captures_work(original, Work::new(context, None))
            .expect("inert regex capture")
    }
    #[cfg(feature = "fixtures")]
    pub fn expand(
        &self,
        template: &[u8],
        original: &[u8],
        captures: &[Option<Range<usize>>],
    ) -> Vec<u8> {
        self.expand_in(template, original, captures, None)
            .into_unobserved()
    }

    pub(crate) fn expand_in(
        &self,
        template: &[u8],
        original: &[u8],
        captures: &[Option<Range<usize>>],
        context: Option<&AllocationContext>,
    ) -> Buffer<u8> {
        self.expand_work(
            template,
            original,
            captures,
            Work::new(context, None),
            |_| Ok::<(), Interrupted>(()),
        )
        .expect("inert regex expansion")
    }
}

#[cfg(feature = "fixtures")]
pub fn inspect_program(pattern: &[u8]) -> Result<ProgramInspection, Vec<u8>> {
    let mut tree = syntax::parse_standard(pattern, syntax::PERL)
        .map_err(|error| error.bytes().into_unobserved())?;
    Ok(program::Program::compile(&mut tree, Work::default())
        .expect("inert program inspection")
        .inspect())
}

#[cfg(feature = "fixtures")]
pub struct SyntaxInspection {
    pub names: Vec<Vec<u8>>,
    pub canonical: Vec<u8>,
}

#[cfg(feature = "fixtures")]
pub fn inspect_syntax(
    pattern: &[u8],
    flags: u16,
    standard: bool,
) -> Result<SyntaxInspection, SyntaxError> {
    if standard {
        syntax::parse_standard(pattern, flags)
    } else {
        syntax::parse(pattern, flags)
    }
    .map(|tree| SyntaxInspection {
        canonical: string::canonical(&tree, Work::default())
            .expect("inert canonicalization")
            .into_unobserved(),
        names: tree
            .names
            .into_iter()
            .map(Buffer::into_unobserved)
            .collect(),
    })
}

#[cfg(test)]
mod tests {
    use super::{GoRegex, Selector};
    use crate::base::accounting::{AllocationContext, EngineAccounting, MemoryKind};

    #[test]
    fn singleton_literal_reuse_retains_every_syntax_buffer_owner() {
        use super::{Buffer, Work, syntax};
        use crate::base::accounting::QueryAccounting;

        fn bytes<T>(buffer: &Buffer<T>, account: &QueryAccounting) -> u64 {
            if buffer.capacity() > 0 {
                let context = buffer
                    .context()
                    .expect("allocated syntax buffer has an owner");
                assert_eq!(
                    context.accounting().test_identity(),
                    account.test_identity()
                );
            }
            (buffer.capacity() * size_of::<T>()) as u64
        }
        for input in [
            b"aa[b]".as_slice(),
            b"aa[b]+",
            b"(?P<x>aa[b])",
            b"aa[b]|dd[e]|ff[g]",
        ] {
            let engine = EngineAccounting::default();
            let account = engine.query();
            let context = AllocationContext::new(&account, MemoryKind::Compiled);
            let tree =
                syntax::parse_standard_in(input, syntax::PERL, Work::new(Some(&context), None))
                    .unwrap();
            let mut retained = bytes(&tree.nodes, &account) + bytes(&tree.names, &account);
            for node in &tree.nodes {
                retained += bytes(&node.runes, &account)
                    + bytes(&node.class, &account)
                    + bytes(&node.children, &account)
                    + bytes(&node.name, &account);
            }
            for name in &tree.names {
                retained += bytes(name, &account);
            }
            assert_eq!(
                account.snapshot().memory[MemoryKind::Compiled as usize].current,
                retained
            );
            drop(tree);
            account.snapshot().assert_memory_released();
            drop(context);
            drop(account);
            engine.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn nfa_construction_owns_new_buffers_independently_of_borrowed_program() {
        use super::{Work, nfa, program, syntax};
        for (tracked_source, capture_groups) in
            [(false, false), (false, true), (true, false), (true, true)]
        {
            let source_engine = EngineAccounting::default();
            let source_account = source_engine.query();
            let source_context = AllocationContext::new(&source_account, MemoryKind::Compiled);
            let original = Work::new(tracked_source.then_some(&source_context), None);
            let mut tree = syntax::parse_in(b"a", syntax::PERL, original).unwrap();
            let flat = program::Program::compile(&mut tree, original).unwrap();
            let before = source_account.snapshot();
            let engine = EngineAccounting::default();
            let account = engine.query();
            let context = AllocationContext::new(&account, MemoryKind::Workspace);
            let work = Work::new(Some(&context), None);
            let built = nfa::build(&flat, work, capture_groups).unwrap();
            let (vm, prefix, estimate) = &built;
            let expected = vm.get_nfa().memory_usage() as u64;
            assert!(expected > 0);
            assert_eq!(
                account.snapshot().memory[MemoryKind::RegexEstimate as usize].current,
                expected
            );
            assert!(estimate.is_some());
            assert_eq!(
                prefix.context().unwrap().accounting().test_identity(),
                account.test_identity()
            );
            assert_eq!(source_account.snapshot().memory, before.memory);
            drop(built);
            account.snapshot().assert_memory_released();
            drop(context);
            drop(account);
            engine.snapshot().assert_memory_released();
            drop(flat);
            drop(tree);
            source_account.snapshot().assert_memory_released();
            drop(source_context);
            drop(source_account);
            source_engine.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn partial_capture_backend_construction_releases_on_cancellation() {
        use super::{Failure, Work, nfa, program, syntax};
        use crate::{
            storage::{Control, Interrupted},
            testing::test_storage::interrupt_after_work,
        };
        let mut tree =
            syntax::parse_standard_in(b"(?P<x>([a-c]+|d?))*", syntax::PERL, Work::default())
                .unwrap();
        let flat = program::Program::compile(&mut tree, Work::default()).unwrap();
        for capture_groups in [false, true] {
            let engine = EngineAccounting::default();
            let complete = engine.query();
            let context = AllocationContext::new(&complete, MemoryKind::Workspace);
            let work = Work::new(Some(&context), None);
            let built = nfa::build(&flat, work, capture_groups).unwrap();
            // Each final patch-loop instruction charges one unit after the builder has allocated.
            let limit = complete.snapshot().work - (flat.instructions.len() / 2) as u64;
            drop(built);
            complete.snapshot().assert_memory_released();
            drop(context);
            drop(complete);

            let account = engine.query();
            let context = AllocationContext::new(&account, MemoryKind::Workspace);
            let control = Control::default();
            let result = interrupt_after_work(&account, &control, limit, || {
                let work = Work::new(Some(&context), Some(&control));
                nfa::build(&flat, work, capture_groups)
            });
            assert!(matches!(
                result,
                Err(Failure::Interrupted(Interrupted::Cancelled))
            ));
            let observed = account.snapshot();
            assert_eq!(observed.work, limit);
            assert!(observed.memory[MemoryKind::RegexEstimate as usize].acquired > 0);
            observed.assert_memory_released();
            println!(
                "{{\"partial_capture_backend\":{capture_groups},\"cancelled_work\":{limit},\"regex_estimate_acquired\":{}}}",
                observed.memory[MemoryKind::RegexEstimate as usize].acquired
            );
            drop(context);
            drop(account);
            engine.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn new_class_buffers_use_work_without_reparenting_the_consumed_input() {
        use super::{Buffer, Work, runes};
        for stage in ["clean", "complement", "folded"] {
            for tracked_source in [false, true] {
                let source_engine = EngineAccounting::default();
                let source_account = source_engine.query();
                let source_context = AllocationContext::new(&source_account, MemoryKind::Compiled);
                let ranges = Buffer::from_vec_in(
                    vec![(u32::from(b'a'), u32::from(b'a'))],
                    tracked_source.then_some(&source_context),
                );
                let engine = EngineAccounting::default();
                let account = engine.query();
                let context = AllocationContext::new(&account, MemoryKind::Workspace);
                let work = Work::new(Some(&context), None);
                let output = match stage {
                    "clean" => runes::clean(ranges, work),
                    "complement" => runes::complement(ranges, work),
                    "folded" => runes::folded(ranges, work),
                    _ => unreachable!(),
                }
                .unwrap();
                assert_eq!(
                    output
                        .context()
                        .expect("new class buffer has an owner")
                        .accounting()
                        .test_identity(),
                    account.test_identity(),
                    "{stage}"
                );
                assert_eq!(
                    account.snapshot().memory[MemoryKind::Workspace as usize].current,
                    (output.capacity() * size_of::<(u32, u32)>()) as u64
                );
                source_account.snapshot().assert_memory_released();
                drop(output);
                account.snapshot().assert_memory_released();
                drop(context);
                drop(account);
                engine.snapshot().assert_memory_released();
                drop(source_context);
                drop(source_account);
                source_engine.snapshot().assert_memory_released();
            }
        }
    }

    #[test]
    fn newly_simplified_node_buffers_use_work_while_existing_tree_keeps_its_owner() {
        use super::{Work, program, syntax};
        for tracked_source in [false, true] {
            let source_engine = EngineAccounting::default();
            let source_account = source_engine.query();
            let source_context = AllocationContext::new(&source_account, MemoryKind::Compiled);
            let mut tree = syntax::parse_in(
                b"a{2,3}",
                syntax::PERL,
                Work::new(tracked_source.then_some(&source_context), None),
            )
            .unwrap();
            let original_nodes = tree.nodes.len();
            let engine = EngineAccounting::default();
            let account = engine.query();
            let context = AllocationContext::new(&account, MemoryKind::Workspace);
            let flat =
                program::Program::compile(&mut tree, Work::new(Some(&context), None)).unwrap();
            assert!(tree.nodes.len() > original_nodes);
            for node in &tree.nodes[original_nodes..] {
                if !node.children.is_empty() {
                    assert_eq!(
                        node.children
                            .context()
                            .expect("new child buffer has an owner")
                            .accounting()
                            .test_identity(),
                        account.test_identity()
                    );
                }
            }
            assert_eq!(tree.nodes.context().is_some(), tracked_source);
            if let Some(original) = tree.nodes.context() {
                assert_eq!(
                    original.accounting().test_identity(),
                    source_account.test_identity()
                );
            }
            drop(flat);
            drop(tree);
            account.snapshot().assert_memory_released();
            source_account.snapshot().assert_memory_released();
            drop(context);
            drop(account);
            engine.snapshot().assert_memory_released();
            drop(source_context);
            drop(source_account);
            source_engine.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn owned_regex_compile_stages_release_partial_buffers_on_cancellation() {
        use super::{Buffer, Failure, Work, nfa, program, runes, string, syntax};
        use crate::{
            storage::{Control, Interrupted},
            testing::test_storage::interrupt_during,
        };
        let input = vec![b'a'; 400_000];
        for stage in ["literal", "syntax", "canonical", "program", "nfa", "class"] {
            let tree =
                syntax::parse_in(&input, syntax::PERL | syntax::LITERAL, Work::default()).unwrap();
            let flat = if stage == "nfa" {
                let mut tree = syntax::parse_in(
                    &input[..40_000],
                    syntax::PERL | syntax::LITERAL,
                    Work::default(),
                )
                .unwrap();
                Some(program::Program::compile(&mut tree, Work::default()).unwrap())
            } else {
                None
            };
            let engine = EngineAccounting::default();
            let account = engine.query();
            let context = AllocationContext::new(&account, MemoryKind::Compiled);
            let control = Control::default();
            let work = Work::new(Some(&context), Some(&control));
            let result = interrupt_during(&account, &control, || -> Result<(), Interrupted> {
                match stage {
                    "literal" => {
                        super::Selector::compile_checked(
                            &b"a|".repeat(200_000),
                            Some(&context),
                            Some(&control),
                        )?
                        .unwrap();
                    }
                    "syntax" => match syntax::parse_in(&input, syntax::PERL, work) {
                        Err(Failure::Interrupted(error)) => return Err(error),
                        other => {
                            other.unwrap();
                        }
                    },
                    "canonical" => {
                        string::canonical(&tree, work)?;
                    }
                    "program" => {
                        let mut tree = tree;
                        program::Program::compile(&mut tree, work)?;
                    }
                    "nfa" => match nfa::build(flat.as_ref().unwrap(), work, true) {
                        Err(Failure::Interrupted(error)) => return Err(error),
                        other => {
                            other.unwrap();
                        }
                    },
                    "class" => {
                        let ranges = Buffer::from_iter_in(
                            (0..40_000).rev().map(|rune| (rune, rune)),
                            Some(&context),
                        );
                        runes::clean(ranges, work)?;
                    }
                    _ => unreachable!(),
                }
                Ok(())
            });
            assert_eq!(result, Err(Interrupted::Cancelled), "{stage}");
            assert!(
                account.snapshot().memory[MemoryKind::Compiled as usize].peak > 0,
                "{stage}"
            );
            account.snapshot().assert_memory_released();
            drop(context);
            drop(account);
            engine.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn owned_subject_capture_and_replacement_walks_return_cancellation() {
        use super::Work;
        use crate::{
            storage::{Control, Interrupted},
            testing::test_storage::interrupt_during,
        };
        let original = vec![b'a'; 400_000];
        let regex = GoRegex::compile(b"(.*)").unwrap();
        let captures = regex.captures(&original).unwrap();
        let many = GoRegex::compile(&b"()".repeat(9_000)).unwrap();
        let unrestricted = |_| Ok::<(), Interrupted>(());
        for stage in [
            "subject-valid",
            "subject-invalid",
            "boolean-valid",
            "boolean-invalid",
            "capture-export",
            "replacement-copy",
            "replacement-name",
            "replacement-scan",
            "normalize",
        ] {
            let engine = EngineAccounting::default();
            let account = engine.query();
            let context = AllocationContext::new(&account, MemoryKind::Workspace);
            let control = Control::default();
            let work = Work::new(Some(&context), Some(&control));
            let result = interrupt_during(&account, &control, || -> Result<(), Interrupted> {
                match stage {
                    "subject-valid" => {
                        regex.captures_work(&original, work)?;
                    }
                    "subject-invalid" => {
                        regex.captures_work(&vec![0xff; 400_000], work)?;
                    }
                    "boolean-valid" => {
                        regex.matches_work(&original, work)?;
                    }
                    "boolean-invalid" => {
                        regex.matches_work(&vec![0xff; 400_000], work)?;
                    }
                    "capture-export" => {
                        many.captures_work(b"", work)?;
                    }
                    "replacement-copy" => {
                        regex.expand_work(b"$1", &original, &captures, work, unrestricted)?;
                    }
                    "replacement-name" => {
                        let template = [b"$".as_slice(), &original].concat();
                        regex.expand_work(&template, &original, &captures, work, unrestricted)?;
                    }
                    "replacement-scan" => {
                        regex.expand_work(&original, &original, &captures, work, unrestricted)?;
                    }
                    "normalize" => {
                        super::normalization::normalized_lower(
                            &"\u{fb03}A\u{301}".repeat(80_000).into_bytes(),
                            work,
                        )?;
                    }
                    _ => unreachable!(),
                }
                Ok(())
            });
            assert_eq!(result, Err(Interrupted::Cancelled), "{stage}");
            account.snapshot().assert_memory_released();
            drop(context);
            drop(account);
            engine.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn checked_regex_shortcuts_preserve_deadline_errors() {
        use super::Work;
        use crate::storage::{Control, Interrupted};
        let engine = EngineAccounting::default();
        let account = engine.query();
        let context = AllocationContext::new(&account, MemoryKind::Workspace);
        let control = Control {
            deadline: Some(std::time::Instant::now()),
            ..Control::default()
        };
        let work = Work::new(Some(&context), Some(&control));
        assert!(matches!(
            Selector::compile_checked(b"", Some(&context), Some(&control)),
            Err(Interrupted::Deadline)
        ));
        let regex = GoRegex::compile(b"a").unwrap();
        assert_eq!(regex.captures_work(b"", work), Err(Interrupted::Deadline));
        assert_eq!(regex.matches_work(b"", work), Err(Interrupted::Deadline));
        assert_eq!(
            regex.expand_work(b"", b"", &[], work, |_| Ok::<(), Interrupted>(())),
            Err(Interrupted::Deadline)
        );
        assert_eq!(
            super::normalization::normalized_lower(b"", work),
            Err(Interrupted::Deadline)
        );
        account.snapshot().assert_memory_released();
    }

    #[test]
    fn checked_expansion_bounds_literal_and_capture_fragments() {
        let regex = GoRegex::compile_label_replace(b"(?P<x>ab)").unwrap();
        let original = b"ab";
        let captures = regex.captures(original).unwrap();
        let control = crate::storage::Control::default();
        for (template, expected) in [
            (b"ab".as_slice(), b"ab".as_slice()),
            (b"z$$", b"z$"),
            (b"z${", b"z${"),
            (b"${x}$1", b"abab"),
            (b"$1-tail", b"ab-tail"),
        ] {
            let expand = |maximum| {
                regex.expand_checked(template, original, &captures, None, &control, |length| {
                    if length > maximum {
                        Err(crate::storage::StorageError::Invalid("expansion bound"))
                    } else {
                        Ok(())
                    }
                })
            };
            assert_eq!(&*expand(expected.len()).unwrap(), expected);
            assert!(matches!(
                expand(expected.len() - 1),
                Err(crate::storage::StorageError::Invalid("expansion bound"))
            ));
        }
    }

    #[test]
    fn search_buffers_and_returned_captures_use_the_execution_owner() {
        let engine = EngineAccounting::default();
        let compiled = engine.query();
        let compile_context = AllocationContext::new(&compiled, MemoryKind::Compiled);
        let regex =
            GoRegex::compile_label_replace_in(b"(?P<x>a[^0-9]+c)", Some(&compile_context)).unwrap();
        let retained = compiled.snapshot();
        let account = engine.query();
        let context = AllocationContext::new(&account, MemoryKind::Workspace);
        let original = b"a\xffbc";
        let captures = regex.captures_in(original, Some(&context)).unwrap();
        assert_eq!(&*captures, &[Some(0..4), Some(0..4)]);
        assert_eq!(
            account.snapshot().memory[1].current,
            (captures.capacity() * size_of::<Option<std::ops::Range<usize>>>()) as u64
        );
        assert!(account.snapshot().memory[5].peak > 0);
        assert_eq!(account.snapshot().memory[5].current, 0);
        let expanded = regex.expand_in(b"$x$1", original, &captures, Some(&context));
        assert_eq!(&*expanded, b"a\xffbca\xffbc");
        let current = account.snapshot().memory[1].current;
        assert!(regex.captures_in(b"a\xff9c", Some(&context)).is_none());
        assert_eq!(account.snapshot().memory[1].current, current);
        assert_eq!(account.snapshot().memory[5].current, 0);
        assert_eq!(compiled.snapshot(), retained);
        drop(regex);
        drop(compile_context);
        drop(compiled);
        assert_eq!(engine.snapshot().memory[0].current, 0);
        assert_eq!(engine.snapshot().memory[5].current, 0);
        drop(context);
        drop(account);
        assert_eq!(&*expanded, b"a\xffbca\xffbc");
        assert_eq!(engine.snapshot().memory[1].current, current);
        drop(expanded);
        drop(captures);
        assert_eq!(engine.snapshot().memory[1].current, 0);
    }

    #[test]
    fn regex_compilation_search_and_retained_results_release_on_unwind() {
        let engine = EngineAccounting::default();
        let compiled = engine.query();
        let searched = engine.query();
        let panic = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
            let context = AllocationContext::new(&compiled, MemoryKind::Compiled);
            let search = AllocationContext::new(&searched, MemoryKind::Workspace);
            let regex =
                GoRegex::compile_label_replace_in(b"(?P<x>a[^0-9]+c)", Some(&context)).unwrap();
            let captures = regex.captures_in(b"a\xffbc", Some(&search)).unwrap();
            let _expanded = regex.expand_in(b"$x$1", b"a\xffbc", &captures, Some(&search));
            panic!("injected ordinary regex owner unwind")
        }));
        assert!(panic.is_err());
        compiled.snapshot().assert_memory_released();
        searched.snapshot().assert_memory_released();
        engine.snapshot().assert_memory_released_with_queries(2);
    }

    #[test]
    fn deeply_nested_groups_compile_execute_and_drop() {
        let mut captures = vec![b'('; 999];
        captures.push(b'a');
        captures.extend(std::iter::repeat_n(b')', 999));
        let regex = GoRegex::compile(&captures).unwrap();
        let result = regex.captures(b"a").unwrap();
        assert_eq!(result.len(), 1000);
        assert!(result.iter().all(|range| *range == Some(0..1)));
        drop(regex);

        let mut groups = b"(?:".repeat(1500);
        groups.push(b'a');
        groups.extend(std::iter::repeat_n(b')', 1500));
        assert!(Selector::compile(&groups).unwrap().matches_in(b"a", None));
    }
}
