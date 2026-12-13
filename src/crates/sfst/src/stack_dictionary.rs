//! The stack dictionary (`PDIC` chunk): the call stacks a profiles file's
//! rows reference, resolved to frame names.
//!
//! A profile row carries only an 8-byte stack id (the `PSTK` column, see
//! [`StackIds`](crate::StackIds)); the frames behind the id are stored once per
//! file here, however many rows share the stack. The id is a content hash of
//! the frames, assigned by the producer, so the same stack has the same id in
//! every file and dictionaries from different files merge by id.
//!
//! Structure (columnar, self-contained — its own string table, no `KvId`s):
//! - `strings` — every distinct frame name and frame kind, once.
//! - `frame_names` / `frame_kinds` — one entry per distinct `(name, kind)`
//!   frame, as indexes into `strings`.
//! - `stack_ids` — the stack ids, strictly ascending, so a lookup is a binary
//!   search.
//! - `stack_offsets` / `stack_frames` — stack `i`'s frames, leaf first, are
//!   `stack_frames[stack_offsets[i]..stack_offsets[i + 1]]`, as indexes into
//!   the frame arrays.
//!
//! # Source files (`PSRC` chunk)
//!
//! A frame may also name the source file that defines its function
//! ([`FrameSources`]). The files are a second, optional chunk beside `PDIC`,
//! parallel to its frame arrays, so `PDIC` itself is what it was before
//! source files were stored: a file written before them (no `PSRC`) and a
//! reader that does not know `PSRC` both see frames of `(name, kind)`.
//! The file is part of a frame's identity — two functions of one name and
//! kind in two files are two entries of the frame arrays — and a frame
//! without a file is the `(name, kind)` frame it always was. The chunk is
//! written only when some frame of the file has a source file.
//!
//! # Lifecycle
//!
//! A producer feeds a [`StackDictionaryBuilder`] while reading its source and
//! attaches the [`finish`](StackDictionaryBuilder::finish)ed dictionary to the
//! [`RowIndex`](crate::RowIndex); `index_writer.rs` writes it as the bincode
//! `PDIC` chunk (zstd-packed, cold region, `writer.rs`) and, when it has
//! any, its source files as the `PSRC` chunk. On read, `reader.rs` decodes
//! both and rejects a dictionary that is not
//! [`well_formed`](StackDictionary::well_formed), so the lookups below index
//! without further checks.

use hashbrown::{HashMap, HashSet};
use serde::{Deserialize, Serialize};

/// Columnar, self-contained, sorted by stack id for binary search. See the
/// module docs for the layout.
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct StackDictionary {
    /// Every distinct frame name and kind.
    strings: Vec<String>,
    /// Per frame: its name, as an index into `strings`.
    frame_names: Vec<u32>,
    /// Per frame: its kind (runtime), as an index into `strings`.
    frame_kinds: Vec<u32>,
    /// The stack ids, strictly ascending.
    stack_ids: Vec<u64>,
    /// Prefix-sum offsets into `stack_frames`, one more than the stacks.
    stack_offsets: Vec<u32>,
    /// Frame indexes of every stack, leaf first, concatenated.
    stack_frames: Vec<u32>,
    /// The frames' source files. Not part of the `PDIC` payload: its own
    /// chunk (`PSRC`), attached by the reader and written by the writer.
    #[serde(skip)]
    sources: FrameSources,
}

/// The source file of each frame of a [`StackDictionary`] (`PSRC` chunk):
/// self-contained, parallel to the dictionary's frame arrays.
#[derive(Debug, Clone, Default, PartialEq, Eq, Serialize, Deserialize)]
pub struct FrameSources {
    /// Every distinct source file name, once.
    files: Vec<String>,
    /// Per frame: `0` when its source file is unknown, otherwise one more
    /// than its file's index into `files`. Empty when no frame has a file;
    /// otherwise one entry per frame of the dictionary.
    frame_files: Vec<u32>,
}

impl FrameSources {
    /// Whether no frame has a source file (nothing to store).
    pub fn is_empty(&self) -> bool {
        self.frame_files.is_empty()
    }

    /// Whether this is consistent with a dictionary of `frames` frames.
    fn well_formed(&self, frames: usize) -> bool {
        (self.frame_files.is_empty() && self.files.is_empty())
            || (self.frame_files.len() == frames
                && self
                    .frame_files
                    .iter()
                    .all(|&f| f as usize <= self.files.len()))
    }
}

impl Default for StackDictionary {
    /// The empty dictionary. Not derived: the offsets of zero stacks are the
    /// single leading `0`, which keeps the empty value
    /// [`well_formed`](Self::well_formed).
    fn default() -> Self {
        Self {
            strings: Vec::new(),
            frame_names: Vec::new(),
            frame_kinds: Vec::new(),
            stack_ids: Vec::new(),
            stack_offsets: vec![0],
            stack_frames: Vec::new(),
            sources: FrameSources::default(),
        }
    }
}

impl StackDictionary {
    /// Number of stacks.
    pub fn len(&self) -> usize {
        self.stack_ids.len()
    }

    /// Whether the dictionary holds no stacks.
    pub fn is_empty(&self) -> bool {
        self.stack_ids.is_empty()
    }

    /// Frames `(name, kind)` of a stack, leaf first; `None` if the id is not
    /// in this file.
    pub fn frames(&self, id: u64) -> Option<impl Iterator<Item = (&str, &str)> + '_> {
        let stack = self.stack_ids.binary_search(&id).ok()?;
        Some(self.stack_frames_at(stack))
    }

    /// Number of distinct `(name, kind)` frames the stacks index.
    pub fn frame_count(&self) -> usize {
        self.frame_names.len()
    }

    /// The `(name, kind)` of frame `index`; `None` past
    /// [`frame_count`](Self::frame_count).
    pub fn frame(&self, index: u32) -> Option<(&str, &str)> {
        let name = *self.frame_names.get(index as usize)?;
        let kind = *self.frame_kinds.get(index as usize)?;
        Some((
            self.strings[name as usize].as_str(),
            self.strings[kind as usize].as_str(),
        ))
    }

    /// The source file of frame `index`; empty when unknown (the frame has
    /// none, the file stores none, or `index` is past
    /// [`frame_count`](Self::frame_count)).
    pub fn frame_file(&self, index: u32) -> &str {
        match self.sources.frame_files.get(index as usize) {
            Some(&file) if file > 0 => self.sources.files[file as usize - 1].as_str(),
            _ => "",
        }
    }

    /// The frames' source files (`PSRC`); empty when no frame has one.
    pub fn sources(&self) -> &FrameSources {
        &self.sources
    }

    /// Attach the decoded `PSRC` chunk. The reader validates the result
    /// with [`well_formed`](Self::well_formed).
    pub(crate) fn set_sources(&mut self, sources: FrameSources) {
        self.sources = sources;
    }

    /// The frame indexes of a stack, leaf first, for [`frame`](Self::frame);
    /// `None` if the id is not in this file. A reader of many stacks
    /// resolves each distinct frame once instead of once per stack.
    pub fn frame_indexes(&self, id: u64) -> Option<&[u32]> {
        let stack = self.stack_ids.binary_search(&id).ok()?;
        let start = self.stack_offsets[stack] as usize;
        let end = self.stack_offsets[stack + 1] as usize;
        Some(&self.stack_frames[start..end])
    }

    /// Iterate all `(id, frames)` in ascending id order, for tests and tools.
    pub fn iter(&self) -> impl Iterator<Item = (u64, Vec<(&str, &str)>)> + '_ {
        self.stack_ids
            .iter()
            .enumerate()
            .map(|(stack, &id)| (id, self.stack_frames_at(stack).collect()))
    }

    /// The frames of the stack at position `stack` in `stack_ids`.
    fn stack_frames_at(&self, stack: usize) -> impl Iterator<Item = (&str, &str)> + '_ {
        let start = self.stack_offsets[stack] as usize;
        let end = self.stack_offsets[stack + 1] as usize;
        self.stack_frames[start..end].iter().map(|&frame| {
            let frame = frame as usize;
            (
                self.strings[self.frame_names[frame] as usize].as_str(),
                self.strings[self.frame_kinds[frame] as usize].as_str(),
            )
        })
    }

    /// This dictionary with source files that are not one per frame — for
    /// reader tests of the malformed-chunk rejection.
    #[cfg(test)]
    pub(crate) fn with_malformed_sources_for_tests(mut self) -> Self {
        self.sources = FrameSources {
            files: vec!["a.py".into()],
            frame_files: vec![1; self.frame_names.len() + 1],
        };
        self
    }

    /// A dictionary whose only stack points at a frame that does not exist —
    /// for reader tests of the malformed-chunk rejection.
    #[cfg(test)]
    pub(crate) fn malformed_for_tests() -> Self {
        Self {
            stack_ids: vec![1],
            stack_offsets: vec![0, 1],
            stack_frames: vec![0],
            ..Self::default()
        }
    }

    /// Structural validation of a decoded chunk: the frame arrays are parallel
    /// and point into `strings`, the offsets run from `0` to the frame-index
    /// count without decreasing, every frame index is in range, the ids
    /// are strictly ascending, and the source files, when present, are one
    /// per frame and in range. A decoded chunk that fails this is malformed —
    /// the reader rejects it rather than letting a lookup index out of bounds
    /// or a binary search miss a present id.
    pub fn well_formed(&self) -> bool {
        let strings = self.strings.len();
        let frames = self.frame_names.len();
        self.frame_kinds.len() == frames
            && self.frame_names.iter().all(|&s| (s as usize) < strings)
            && self.frame_kinds.iter().all(|&s| (s as usize) < strings)
            && self.stack_offsets.len() == self.stack_ids.len() + 1
            && self.stack_offsets.first() == Some(&0)
            && self.stack_offsets.last().map(|&o| o as usize) == Some(self.stack_frames.len())
            && self.stack_offsets.windows(2).all(|w| w[0] <= w[1])
            && self.stack_frames.iter().all(|&f| (f as usize) < frames)
            && self.stack_ids.windows(2).all(|w| w[0] < w[1])
            && self.sources.well_formed(frames)
    }
}

/// Builds a [`StackDictionary`] from stacks in any order, interning strings
/// and frames across them. Stacks from several sources (the frames of one WAL
/// file) go into one builder; a stack id seen before is not stored again.
#[derive(Default)]
pub struct StackDictionaryBuilder {
    strings: Vec<String>,
    string_index: HashMap<String, u32>,
    frame_names: Vec<u32>,
    frame_kinds: Vec<u32>,
    /// Per frame: `0`, or one more than its index into `files`.
    frame_files: Vec<u32>,
    frame_index: HashMap<(u32, u32, u32), u32>,
    files: Vec<String>,
    file_index: HashMap<String, u32>,
    /// The stacks in insertion order: id and the end of its run in
    /// `stack_frames` (its start is the previous stack's end).
    stacks: Vec<(u64, u32)>,
    stack_frames: Vec<u32>,
    seen: HashSet<u64>,
}

impl StackDictionaryBuilder {
    /// Add a stack of frames without source files; a repeated id is ignored
    /// (first wins). Frames are `(name, kind)`, leaf first.
    pub fn add<'a>(&mut self, id: u64, frames: impl Iterator<Item = (&'a str, &'a str)>) {
        self.add_with_files(id, frames.map(|(name, kind)| (name, kind, "")));
    }

    /// Add a stack; a repeated id is ignored (first wins). Frames are
    /// `(name, kind, source file)`, leaf first; the file is empty when
    /// unknown.
    pub fn add_with_files<'a>(
        &mut self,
        id: u64,
        frames: impl Iterator<Item = (&'a str, &'a str, &'a str)>,
    ) {
        if !self.seen.insert(id) {
            return;
        }
        for (name, kind, file) in frames {
            let frame = self.frame(name, kind, file);
            self.stack_frames.push(frame);
        }
        self.stacks.push((id, index_u32(self.stack_frames.len())));
    }

    /// Whether a stack with this id was already added.
    pub fn contains(&self, id: u64) -> bool {
        self.seen.contains(&id)
    }

    /// Seal the dictionary: stacks sorted by id, strings and frames in
    /// first-seen order (so the same stacks added in the same order produce
    /// the same bytes).
    pub fn finish(self) -> StackDictionary {
        // Each stack's run in the insertion-order `stack_frames`, then the
        // stacks sorted by id (ids are distinct, so the order is total).
        let mut start = 0u32;
        let mut runs: Vec<(u64, u32, u32)> = self
            .stacks
            .iter()
            .map(|&(id, end)| {
                let run = (id, start, end);
                start = end;
                run
            })
            .collect();
        runs.sort_unstable_by_key(|&(id, _, _)| id);

        let mut stack_ids = Vec::with_capacity(runs.len());
        let mut stack_offsets = Vec::with_capacity(runs.len() + 1);
        let mut stack_frames = Vec::with_capacity(self.stack_frames.len());
        stack_offsets.push(0);
        for (id, start, end) in runs {
            stack_ids.push(id);
            stack_frames.extend_from_slice(&self.stack_frames[start as usize..end as usize]);
            stack_offsets.push(index_u32(stack_frames.len()));
        }
        // No frame with a file: no sources at all (and no `PSRC` chunk).
        let sources = match self.files.is_empty() {
            true => FrameSources::default(),
            false => FrameSources {
                files: self.files,
                frame_files: self.frame_files,
            },
        };
        StackDictionary {
            strings: self.strings,
            frame_names: self.frame_names,
            frame_kinds: self.frame_kinds,
            stack_ids,
            stack_offsets,
            stack_frames,
            sources,
        }
    }

    fn string(&mut self, s: &str) -> u32 {
        if let Some(&i) = self.string_index.get(s) {
            return i;
        }
        let i = index_u32(self.strings.len());
        self.strings.push(s.to_string());
        self.string_index.insert(s.to_string(), i);
        i
    }

    /// `0` for no file, otherwise one more than the file's index.
    fn file(&mut self, file: &str) -> u32 {
        if file.is_empty() {
            return 0;
        }
        if let Some(&i) = self.file_index.get(file) {
            return i;
        }
        self.files.push(file.to_string());
        let i = index_u32(self.files.len());
        self.file_index.insert(file.to_string(), i);
        i
    }

    fn frame(&mut self, name: &str, kind: &str, file: &str) -> u32 {
        let key = (self.string(name), self.string(kind), self.file(file));
        if let Some(&i) = self.frame_index.get(&key) {
            return i;
        }
        let i = index_u32(self.frame_names.len());
        self.frame_names.push(key.0);
        self.frame_kinds.push(key.1);
        self.frame_files.push(key.2);
        self.frame_index.insert(key, i);
        i
    }
}

/// A dictionary position as the `u32` the chunk stores.
fn index_u32(n: usize) -> u32 {
    u32::try_from(n).expect("stack dictionary section exceeds u32::MAX entries")
}

#[cfg(test)]
mod tests {
    use super::*;

    fn frames_of(dict: &StackDictionary, id: u64) -> Option<Vec<(&str, &str)>> {
        dict.frames(id).map(Iterator::collect)
    }

    #[test]
    fn the_source_file_is_part_of_a_frame() {
        let mut b = StackDictionaryBuilder::default();
        b.add_with_files(
            1,
            [("run", "cpython", "a.py"), ("main", "native", "")].into_iter(),
        );
        b.add_with_files(
            2,
            [("run", "cpython", "b.py"), ("main", "native", "")].into_iter(),
        );
        b.add_with_files(3, [("run", "cpython", "a.py")].into_iter());
        b.add(4, [("run", "cpython")].into_iter());
        let dict = b.finish();

        assert!(dict.well_formed());
        // `run` in a.py, in b.py and without a file are three frames; `main`
        // is one.
        assert_eq!(dict.frame_count(), 4);
        let frames = |id| -> Vec<(&str, &str, &str)> {
            dict.frame_indexes(id)
                .unwrap()
                .iter()
                .map(|&f| {
                    let (name, kind) = dict.frame(f).unwrap();
                    (name, kind, dict.frame_file(f))
                })
                .collect()
        };
        assert_eq!(
            frames(1),
            [("run", "cpython", "a.py"), ("main", "native", "")]
        );
        assert_eq!(
            frames(2),
            [("run", "cpython", "b.py"), ("main", "native", "")]
        );
        assert_eq!(frames(3), [("run", "cpython", "a.py")]);
        assert_eq!(frames(4), [("run", "cpython", "")]);
        assert_eq!(
            dict.frame_indexes(1).unwrap()[0],
            dict.frame_indexes(3).unwrap()[0]
        );
        assert_eq!(dict.sources().files, ["a.py", "b.py"]);
        assert_eq!(dict.frame_file(99), "");
        // The (name, kind) view is unchanged.
        assert_eq!(
            frames_of(&dict, 2),
            Some(vec![("run", "cpython"), ("main", "native")])
        );
    }

    #[test]
    fn a_dictionary_without_source_files_has_no_sources() {
        let mut b = StackDictionaryBuilder::default();
        b.add(1, [("leaf", "native"), ("main", "native")].into_iter());
        b.add_with_files(2, [("main", "native", "")].into_iter());
        let dict = b.finish();
        assert!(dict.sources().is_empty());
        assert_eq!(dict.sources(), &FrameSources::default());
        assert_eq!(dict.frame_file(0), "");
        // Its `PDIC` payload is the six columns it always was: the sources
        // are not in it.
        let bytes = bincode::serde::encode_to_vec(&dict, bincode::config::standard()).unwrap();
        let columns = (
            &dict.strings,
            &dict.frame_names,
            &dict.frame_kinds,
            &dict.stack_ids,
            &dict.stack_offsets,
            &dict.stack_frames,
        );
        assert_eq!(
            bytes,
            bincode::serde::encode_to_vec(columns, bincode::config::standard()).unwrap()
        );
    }

    #[test]
    fn builder_sorts_by_id_and_interns() {
        let mut b = StackDictionaryBuilder::default();
        b.add(30, [("leaf", "native"), ("main", "native")].into_iter());
        b.add(10, [("read", "kernel"), ("main", "native")].into_iter());
        b.add(20, std::iter::empty());
        assert!(b.contains(10) && b.contains(20) && b.contains(30));
        assert!(!b.contains(11));
        let dict = b.finish();

        assert!(dict.well_formed());
        assert_eq!(dict.len(), 3);
        assert!(!dict.is_empty());
        assert_eq!(dict.stack_ids, vec![10, 20, 30]);
        assert_eq!(
            dict.iter().collect::<Vec<_>>(),
            vec![
                (10, vec![("read", "kernel"), ("main", "native")]),
                (20, vec![]),
                (30, vec![("leaf", "native"), ("main", "native")]),
            ]
        );
        assert_eq!(frames_of(&dict, 20), Some(vec![]));
        assert_eq!(frames_of(&dict, 11), None);
        // "native" and "main" are stored once, and so is the shared frame.
        assert_eq!(
            dict.strings,
            vec!["leaf", "native", "main", "read", "kernel"]
        );
        assert_eq!(dict.frame_names.len(), 3);
    }

    #[test]
    fn frame_indexes_resolve_to_the_frames_of_the_stack() {
        let mut b = StackDictionaryBuilder::default();
        b.add(30, [("leaf", "native"), ("main", "native")].into_iter());
        b.add(10, [("read", "kernel"), ("main", "native")].into_iter());
        let dict = b.finish();
        assert_eq!(dict.frame_count(), 3);
        for id in [10, 30] {
            let by_index: Vec<(&str, &str)> = dict
                .frame_indexes(id)
                .unwrap()
                .iter()
                .map(|&f| dict.frame(f).unwrap())
                .collect();
            assert_eq!(Some(by_index), frames_of(&dict, id));
        }
        // The shared frame has one index in both stacks.
        assert_eq!(
            dict.frame_indexes(10).unwrap()[1],
            dict.frame_indexes(30).unwrap()[1]
        );
        assert_eq!(dict.frame_indexes(11), None);
        assert_eq!(dict.frame(3), None);
    }

    #[test]
    fn builder_ignores_a_repeated_id() {
        let mut b = StackDictionaryBuilder::default();
        b.add(7, [("first", "")].into_iter());
        b.add(7, [("second", ""), ("third", "")].into_iter());
        let dict = b.finish();
        assert_eq!(dict.len(), 1);
        assert_eq!(frames_of(&dict, 7), Some(vec![("first", "")]));
        // The ignored stack left nothing behind.
        assert_eq!(dict.strings, vec!["first", ""]);
    }

    #[test]
    fn same_name_different_kind_are_distinct_frames() {
        let mut b = StackDictionaryBuilder::default();
        b.add(1, [("f", "jvm"), ("f", "native")].into_iter());
        let dict = b.finish();
        assert_eq!(dict.frame_names.len(), 2);
        assert_eq!(
            frames_of(&dict, 1),
            Some(vec![("f", "jvm"), ("f", "native")])
        );
    }

    #[test]
    fn empty_dictionaries_are_well_formed() {
        let built = StackDictionaryBuilder::default().finish();
        assert!(built.well_formed());
        assert!(built.is_empty());
        assert_eq!(built, StackDictionary::default());
        assert_eq!(frames_of(&built, 0), None);
        assert_eq!(built.iter().count(), 0);
    }

    fn sample() -> StackDictionary {
        let mut b = StackDictionaryBuilder::default();
        b.add(1, [("a", "k"), ("b", "k")].into_iter());
        b.add(2, [("b", "k")].into_iter());
        b.finish()
    }

    #[test]
    fn well_formed_rejects_each_structural_break() {
        assert!(sample().well_formed());
        type Break = fn(&mut StackDictionary);
        let broken: [(&str, Break); 9] = [
            ("unparallel frame arrays", |d| {
                d.frame_kinds.pop();
            }),
            ("frame name out of range", |d| d.frame_names[0] = 99),
            ("frame kind out of range", |d| d.frame_kinds[0] = 99),
            ("missing offset", |d| {
                d.stack_offsets.pop();
            }),
            ("nonzero first offset", |d| d.stack_offsets[0] = 1),
            ("offsets past the frames", |d| d.stack_offsets[2] = 99),
            ("decreasing offsets", |d| d.stack_offsets[1] = 99),
            ("frame index out of range", |d| d.stack_frames[0] = 99),
            ("ids not strictly ascending", |d| d.stack_ids[1] = 1),
        ];
        for (what, break_it) in broken {
            let mut dict = sample();
            break_it(&mut dict);
            assert!(!dict.well_formed(), "{what} must be rejected");
        }
    }
}
