// SPDX-License-Identifier: GPL-3.0-or-later
//! Regular expressions that behave as Go's `regexp` package, over bytes: its syntax, errors, captures and
//! replacement text. [`Selector`] matches label values as Prometheus's `FastRegexMatcher` does. The search runs on
//! an NFA of `regex-automata` that this crate builds from Go's program; see NOTICE.
//!
//! Compiling and matching run to the end: a caller that must stop a long query checks between two calls. There
//! is no limit on the compiled size, and a repeated Unicode class is stored once per repeat, so a short pattern
//! such as `\pL{1000}` can take hundreds of megabytes.
use std::ops::Range;

use regex_automata::{Input, nfa::thompson::pikevm::PikeVM, util::captures::Captures};

mod nfa;
mod printable;
mod program;
pub mod quote;
mod runes;
mod selector;
mod string;
mod syntax;
mod unicode;

pub use printable::is_print;
pub use runes::decode_rune;
pub use selector::Selector;
#[cfg(feature = "fixtures")]
pub use selector::inspect_normalization;

fn find(bytes: &[u8], needle: &[u8]) -> Option<usize> {
    if needle.is_empty() {
        return Some(0);
    }
    bytes
        .windows(needle.len())
        .position(|window| window == needle)
}

struct Subject<'a> {
    original: &'a [u8],
    bytes: Option<Vec<u8>>,
    original_offsets: Vec<usize>,
}

impl<'a> Subject<'a> {
    fn new(original: &'a [u8]) -> Self {
        if std::str::from_utf8(original).is_ok() {
            return Self {
                original,
                bytes: None,
                original_offsets: Vec::new(),
            };
        }
        let mut bytes = Vec::new();
        let mut offsets = vec![0];
        let mut position = 0;
        while position < original.len() {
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
        Self {
            original,
            bytes: Some(bytes),
            original_offsets: offsets,
        }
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

    fn normalized_offset(&self, original: usize) -> usize {
        if self.original_offsets.is_empty() {
            original
        } else {
            self.original_offsets
                .partition_point(|&offset| offset < original)
        }
    }
}

#[derive(Debug)]
pub struct GoRegex {
    program: PikeVM,
    prefix: Vec<u8>,
    names: Vec<Vec<u8>>,
}

impl GoRegex {
    /// The pattern as Go's `regexp.Compile` takes it. An error is the text of Go's error.
    #[cfg(any(test, feature = "fixtures"))]
    pub fn compile(pattern: &[u8]) -> Result<Self, Vec<u8>> {
        Self::compile_groups(pattern, true)
    }

    /// The pattern of `label_replace()`: it must match the complete subject, and `.` matches a newline.
    pub fn compile_label_replace(pattern: &[u8]) -> Result<Self, Vec<u8>> {
        Self::compile_anchored(pattern, true)
    }

    fn compile_anchored(pattern: &[u8], capture_groups: bool) -> Result<Self, Vec<u8>> {
        let anchored = [b"^(?s:", pattern, b")$"].concat();
        Self::compile_groups(&anchored, capture_groups)
    }

    fn compile_groups(pattern: &[u8], capture_groups: bool) -> Result<Self, Vec<u8>> {
        let mut tree =
            syntax::parse_standard(pattern, syntax::PERL).map_err(|error| error.bytes())?;
        let flat = program::Program::compile(&mut tree);
        let (program, prefix) = nfa::build(&flat, capture_groups)?;
        Ok(Self {
            program,
            prefix,
            names: tree.names,
        })
    }

    #[cfg(any(test, feature = "fixtures"))]
    pub fn names(&self) -> &[Vec<u8>] {
        &self.names
    }

    /// The byte ranges of the first match and its groups. None: no match.
    pub fn captures(&self, original: &[u8]) -> Option<Vec<Option<Range<usize>>>> {
        self.captures_at(&Subject::new(original), 0)
    }

    fn is_match(&self, original: &[u8]) -> bool {
        self.search(&Subject::new(original), 0, None)
    }

    fn captures_at(
        &self,
        subject: &Subject<'_>,
        start: usize,
    ) -> Option<Vec<Option<Range<usize>>>> {
        let mut captures = self.program.create_captures();
        self.search(subject, start, Some(&mut captures)).then(|| {
            (0..self.names.len())
                .map(|index| {
                    captures
                        .get_group(index)
                        .map(|span| subject.offset(span.start)..subject.offset(span.end))
                })
                .collect()
        })
    }

    fn search(&self, subject: &Subject<'_>, start: usize, captures: Option<&mut Captures>) -> bool {
        if !subject.original.starts_with(&self.prefix) {
            return false;
        }
        let mut cache = self.program.create_cache();
        let input = Input::new(subject.bytes())
            .span(subject.normalized_offset(start)..subject.bytes().len());
        if let Some(captures) = captures {
            self.program.search(&mut cache, &input, captures);
            captures.is_match()
        } else {
            self.program
                .search_slots(&mut cache, &input, &mut [])
                .is_some()
        }
    }

    /// Supplemental Go FindAll qualification; label replacement uses one anchored match.
    #[cfg(feature = "fixtures")]
    pub fn captures_all(&self, original: &[u8]) -> Vec<Vec<Option<Range<usize>>>> {
        let subject = Subject::new(original);
        let mut result = Vec::new();
        let mut position = 0;
        let mut previous_end = None;
        while position <= original.len() {
            let Some(captures) = self.captures_at(&subject, position) else {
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

    /// Go's `Regexp.Expand`. None: the text would be longer than `maximum` bytes.
    pub fn expand(
        &self,
        template: &[u8],
        original: &[u8],
        captures: &[Option<Range<usize>>],
        maximum: usize,
    ) -> Option<Vec<u8>> {
        let mut output = Vec::new();
        let append = |output: &mut Vec<u8>, bytes: &[u8]| {
            let fits = bytes.len() <= maximum - output.len();
            fits.then(|| output.extend_from_slice(bytes))
        };
        let mut position = 0;
        while let Some(relative) = find(&template[position..], b"$") {
            let dollar = position + relative;
            append(&mut output, &template[position..dollar])?;
            position = dollar + 1;
            if template.get(position) == Some(&b'$') {
                append(&mut output, b"$")?;
                position += 1;
                continue;
            }
            let brace = template.get(position) == Some(&b'{');
            let begin = position + usize::from(brace);
            let mut end = begin;
            while end < template.len() {
                let (rune, width) = decode_rune(&template[end..]);
                if rune != i32::from(b'_') && !runes::is_letter_or_digit(rune as u32) {
                    break;
                }
                end += width;
            }
            if end == begin || brace && template.get(end) != Some(&b'}') {
                append(&mut output, b"$")?;
                continue;
            }
            let name = &template[begin..end];
            position = end + usize::from(brace);
            let mut number = Some(0usize);
            for &byte in name {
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
                // Go takes the first group of this name that matched.
                self.names
                    .iter()
                    .zip(captures)
                    .filter(|(candidate, _)| *candidate == name)
                    .find_map(|(_, range)| range.as_ref())
            };
            if let Some(range) = range {
                append(&mut output, &original[range.clone()])?;
            }
        }
        append(&mut output, &template[position..])?;
        Some(output)
    }
}

#[cfg(feature = "fixtures")]
pub use syntax::Error as SyntaxError;

#[cfg(feature = "fixtures")]
pub use program::Inspection as ProgramInspection;

#[cfg(feature = "fixtures")]
pub fn inspect_program(pattern: &[u8]) -> Result<ProgramInspection, Vec<u8>> {
    let mut tree = syntax::parse_standard(pattern, syntax::PERL).map_err(|error| error.bytes())?;
    Ok(program::Program::compile(&mut tree).inspect())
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
    let tree = if standard {
        syntax::parse_standard(pattern, flags)
    } else {
        syntax::parse(pattern, flags)
    }?;
    Ok(SyntaxInspection {
        canonical: string::canonical(&tree),
        names: tree.names,
    })
}

#[cfg(test)]
mod tests {
    use super::{GoRegex, Selector};

    #[test]
    fn expansion_stops_at_the_length_limit() {
        let regex = GoRegex::compile_label_replace(b"(?P<x>ab)").unwrap();
        let original = b"ab";
        let captures = regex.captures(original).unwrap();
        for (template, expected) in [
            (b"ab".as_slice(), b"ab".as_slice()),
            (b"z$$", b"z$"),
            (b"z${", b"z${"),
            (b"${x}$1", b"abab"),
            (b"$1-tail", b"ab-tail"),
        ] {
            let expand = |maximum| regex.expand(template, original, &captures, maximum);
            assert_eq!(expand(expected.len()).as_deref(), Some(expected));
            assert_eq!(expand(expected.len() - 1), None);
        }
    }

    #[test]
    fn malformed_bytes_match_as_one_rune_and_keep_their_offsets() {
        let regex = GoRegex::compile_label_replace(b"(?P<x>a[^0-9]+c)").unwrap();
        let original = b"a\xffbc";
        let captures = regex.captures(original).unwrap();
        assert_eq!(captures, [Some(0..4), Some(0..4)]);
        let expanded = regex.expand(b"$x$1", original, &captures, usize::MAX);
        assert_eq!(expanded.as_deref(), Some(b"a\xffbca\xffbc".as_slice()));
        assert!(regex.captures(b"a\xff9c").is_none());
        let literal = GoRegex::compile_label_replace(b"abc").unwrap();
        assert!(literal.captures(b"\xffbc").is_none());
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
        assert!(selector.matches(b"a"));
    }
}
