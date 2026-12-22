// SPDX-License-Identifier: GPL-3.0-or-later
// Go-compatible frontend over an explicit regex-automata NFA; see NOTICE.
use std::ops::Range;

use regex_automata::{Input, nfa::thompson::pikevm::PikeVM, util::captures::Captures};

#[cfg(test)]
use crate::frontend::selector::{Selector, normalization};
use env::{Control, Interrupted, QueryAccounting, Work, decode_rune};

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
) -> Result<T, Failure<Vec<u8>>> {
    match result {
        Ok(value) => Ok(value),
        Err(Failure::Error(error)) => Err(Failure::Error(error.bytes_checked(work)?)),
        Err(Failure::Interrupted(error)) => Err(Failure::Interrupted(error)),
    }
}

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
    bytes: Option<Vec<u8>>,
    original_offsets: Vec<usize>,
}

impl<'a> Subject<'a> {
    fn new(original: &'a [u8], work: Work<'_>) -> Result<Self, Interrupted> {
        work.step(0)?;
        if work.valid_utf8(original)? {
            return Ok(Self {
                original,
                bytes: None,
                original_offsets: Vec::new(),
            });
        }
        let mut bytes = Vec::new();
        let mut offsets = vec![0];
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
    pub(super) prefix: Vec<u8>,
    names: Vec<Vec<u8>>,
}

impl GoRegex {
    fn compile_work(
        pattern: &[u8],
        work: Work<'_>,
        capture_groups: bool,
    ) -> Result<Self, Failure<Vec<u8>>> {
        work.step(0)?;
        let tree = syntax_result(syntax::parse_standard_in(pattern, syntax::PERL, work), work)?;
        Self::from_tree(tree, work, capture_groups)
    }
    pub(crate) fn compile_label_replace_checked(
        pattern: &[u8],
        account: Option<&QueryAccounting>,
        control: &Control,
    ) -> Result<Result<Self, Vec<u8>>, Interrupted> {
        separate(Self::compile_anchored_work(
            pattern,
            Work::new(account, Some(control)),
            true,
        ))
    }
    pub(super) fn compile_anchored_work(
        pattern: &[u8],
        work: Work<'_>,
        capture_groups: bool,
    ) -> Result<Self, Failure<Vec<u8>>> {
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
    ) -> Result<Self, Failure<Vec<u8>>> {
        let flat = program::Program::compile(&mut tree, work)?;
        let (program, prefix) = nfa::build(&flat, work, capture_groups)?;
        work.step(0)?;
        Ok(Self {
            program,
            prefix,
            names: tree.names,
        })
    }

    pub(crate) fn captures_checked(
        &self,
        original: &[u8],
        account: Option<&QueryAccounting>,
        control: &Control,
    ) -> Result<Option<Vec<Option<Range<usize>>>>, Interrupted> {
        self.captures_work(original, Work::new(account, Some(control)))
    }
    fn captures_work(
        &self,
        original: &[u8],
        work: Work<'_>,
    ) -> Result<Option<Vec<Option<Range<usize>>>>, Interrupted> {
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
    ) -> Result<Option<Vec<Option<Range<usize>>>>, Interrupted> {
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
                result.push(captures);
            }
        }
        result
    }

    pub(crate) fn expand_checked<E: From<Interrupted>>(
        &self,
        template: &[u8],
        original: &[u8],
        captures: &[Option<Range<usize>>],
        account: Option<&QueryAccounting>,
        control: &Control,
        check_length: impl Fn(usize) -> Result<(), E>,
    ) -> Result<Vec<u8>, E> {
        self.expand_work(
            template,
            original,
            captures,
            Work::new(account, Some(control)),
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
    ) -> Result<Vec<u8>, E> {
        work.step(0)?;
        let mut output = Vec::new();
        let append = |output: &mut Vec<u8>, bytes: &[u8]| -> Result<(), E> {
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
        Self::compile_in(pattern, None)
    }

    pub(crate) fn compile_in(
        pattern: &[u8],
        account: Option<&QueryAccounting>,
    ) -> Result<Self, Vec<u8>> {
        inert(Self::compile_work(pattern, Work::new(account, None), true))
    }
    pub fn compile_label_replace(pattern: &[u8]) -> Result<Self, Vec<u8>> {
        Self::compile_label_replace_in(pattern, None)
    }
    pub(crate) fn compile_label_replace_in(
        pattern: &[u8],
        account: Option<&QueryAccounting>,
    ) -> Result<Self, Vec<u8>> {
        inert(Self::compile_anchored_work(
            pattern,
            Work::new(account, None),
            true,
        ))
    }
    pub fn names(&self) -> &[Vec<u8>] {
        &self.names
    }

    pub fn captures(&self, original: &[u8]) -> Option<Vec<Option<Range<usize>>>> {
        self.captures_in(original, None)
    }

    pub(crate) fn captures_in(
        &self,
        original: &[u8],
        account: Option<&QueryAccounting>,
    ) -> Option<Vec<Option<Range<usize>>>> {
        self.captures_work(original, Work::new(account, None))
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
    }

    pub(crate) fn expand_in(
        &self,
        template: &[u8],
        original: &[u8],
        captures: &[Option<Range<usize>>],
        account: Option<&QueryAccounting>,
    ) -> Vec<u8> {
        self.expand_work(
            template,
            original,
            captures,
            Work::new(account, None),
            |_| Ok::<(), Interrupted>(()),
        )
        .expect("inert regex expansion")
    }
}

#[cfg(feature = "fixtures")]
pub fn inspect_program(pattern: &[u8]) -> Result<ProgramInspection, Vec<u8>> {
    let mut tree = syntax::parse_standard(pattern, syntax::PERL).map_err(|error| error.bytes())?;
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
        canonical: string::canonical(&tree, Work::default()).expect("inert canonicalization"),
        names: tree.names.into_iter().collect(),
    })
}

#[cfg(test)]
mod tests {
    use super::{GoRegex, Selector};
    use crate::base::accounting::EngineAccounting;

    #[test]
    fn cancellation_interrupts_capture_backend_construction() {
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
            let work = Work::new(Some(&complete), None);
            let built = nfa::build(&flat, work, capture_groups).unwrap();
            // Each final patch-loop instruction charges one unit after the builder has allocated.
            let limit = complete.snapshot().work - (flat.instructions.len() / 2) as u64;
            drop(built);
            drop(complete);

            let account = engine.query();
            let control = Control::default();
            let result = interrupt_after_work(&account, &control, limit, || {
                let work = Work::new(Some(&account), Some(&control));
                nfa::build(&flat, work, capture_groups)
            });
            assert!(matches!(
                result,
                Err(Failure::Interrupted(Interrupted::Cancelled))
            ));
            let observed = account.snapshot();
            assert_eq!(observed.work, limit);
        }
    }

    #[test]
    fn cancellation_interrupts_every_regex_compile_stage() {
        use super::{Failure, Work, nfa, program, runes, string, syntax};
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
            let control = Control::default();
            let work = Work::new(Some(&account), Some(&control));
            let result = interrupt_during(&account, &control, || -> Result<(), Interrupted> {
                match stage {
                    "literal" => {
                        super::Selector::compile_checked(
                            &b"a|".repeat(200_000),
                            Some(&account),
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
                        let ranges = Vec::from_iter((0..40_000).rev().map(|rune| (rune, rune)));
                        runes::clean(ranges, work)?;
                    }
                    _ => unreachable!(),
                }
                Ok(())
            });
            assert_eq!(result, Err(Interrupted::Cancelled), "{stage}");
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
            let control = Control::default();
            let work = Work::new(Some(&account), Some(&control));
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
        }
    }

    #[test]
    fn checked_regex_shortcuts_preserve_deadline_errors() {
        use super::Work;
        use crate::storage::{Control, Interrupted};
        let engine = EngineAccounting::default();
        let account = engine.query();
        let control = Control {
            deadline: Some(std::time::Instant::now()),
            ..Control::default()
        };
        let work = Work::new(Some(&account), Some(&control));
        assert!(matches!(
            Selector::compile_checked(b"", Some(&account), Some(&control)),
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
    fn searches_count_into_the_account_they_are_given() {
        let engine = EngineAccounting::default();
        let compiled = engine.query();
        let regex =
            GoRegex::compile_label_replace_in(b"(?P<x>a[^0-9]+c)", Some(&compiled)).unwrap();
        let retained = compiled.snapshot();
        let account = engine.query();
        let original = b"a\xffbc";
        let captures = regex.captures_in(original, Some(&account)).unwrap();
        assert_eq!(&*captures, &[Some(0..4), Some(0..4)]);
        let expanded = regex.expand_in(b"$x$1", original, &captures, Some(&account));
        assert_eq!(&*expanded, b"a\xffbca\xffbc");
        assert!(regex.captures_in(b"a\xff9c", Some(&account)).is_none());
        assert_eq!(compiled.snapshot(), retained);
        drop(regex);
        drop(compiled);
        drop(account);
        assert_eq!(&*expanded, b"a\xffbca\xffbc");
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
        let selector = Selector::compile(&groups).unwrap();
        assert_eq!(selector.matches(b"a", None, None), Ok(true));
    }
}
