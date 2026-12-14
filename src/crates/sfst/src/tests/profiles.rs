//! The profiles signal's storage, end to end: the per-row `value` (`PVAL`)
//! and `stack_id` (`PSTK`) columns and the per-file stack dictionary
//! (`PDIC`). Files are written with the crate's own writer ([`RowIndex`] +
//! [`IndexWriter::write_into`]) and read back with [`IndexReader`].
//!
//! Pins:
//!
//! - rows fed out of time order come back chronological, with `value`,
//!   `stack_id` and the row's facets reordered together;
//! - the dictionary round-trips and resolves every row's stack id;
//! - a file without the profile columns reads as before: no manifest entry,
//!   no `PDIC`, and the profile accessors error;
//! - an empty dictionary writes no `PDIC` chunk;
//! - a dictionary without the `stack_id` column is refused at write time,
//!   and a structurally broken `PDIC` is rejected at read time;
//! - the frames' source files round-trip in their own chunk (`PSRC`), which
//!   is written only when a frame has one, refused without the dictionary
//!   and rejected at read time when it is not one entry per frame.
//!
//! Not pinned here: the dictionary's own invariants and the builder
//! (`stack_dictionary.rs`), chunk-order enforcement (`writer/tests.rs`).

use std::io::Cursor;

use bumpalo::Bump;

use crate::writer::{ChunkCounts, ChunkWriter, ColumnsPresent};
use crate::{
    BitmapValue, ColumnEntry, ColumnsTable, Error, Histogram, IdRanges, IndexReader, IndexWriter,
    KvId, Metadata, RowIndex, StackDictionary, StackDictionaryBuilder, StackId, StackIds,
    StreamBatch, Summary, Values,
};

/// One profile row as the producer feeds it: `(ts, value, stack id, facet)`.
type Sample = (i64, i64, u64, &'static str);

/// Rows deliberately out of time order; stack 20 is shared by two rows.
const SAMPLES: [Sample; 4] = [
    (3_000, 30, 20, "profile.type=cpu"),
    (1_000, 10, 10, "profile.type=cpu"),
    (4_000, 40, 30, "profile.type=alloc"),
    (2_000, 20, 20, "profile.type=alloc"),
];

/// The stacks [`SAMPLES`] reference, added in a non-sorted order.
fn dictionary() -> StackDictionary {
    let mut b = StackDictionaryBuilder::default();
    b.add(30, [("malloc", "native"), ("main", "native")].into_iter());
    b.add(10, [("read", "kernel"), ("main", "native")].into_iter());
    b.add(20, [("main", "native")].into_iter());
    b.finish()
}

/// Fill a [`RowIndex`] with [`SAMPLES`] in the given order and attach the
/// profile columns; the caller attaches the dictionary.
fn profile_rows<'a>(arena: &'a Bump) -> RowIndex<'a> {
    let mut ri = RowIndex::new(arena, 100);
    let mut values = Vec::new();
    let mut stack_ids = StackIds::with_capacity(SAMPLES.len());
    for (ts, value, stack, facet) in SAMPLES {
        let token = ri.intern(None, facet);
        ri.row(ts, &[token]);
        values.push(value);
        stack_ids.push(StackId::from_u64(stack));
    }
    ri.values = Some(Values(values));
    ri.stack_ids = Some(stack_ids);
    ri
}

fn write(ri: &RowIndex) -> Vec<u8> {
    let (buf, _summary, _metadata) =
        IndexWriter::write_into(ri, Cursor::new(Vec::new()), Vec::new()).unwrap();
    buf.into_inner()
}

#[test]
fn profile_columns_and_dictionary_round_trip_in_time_order() {
    let arena = Bump::new();
    let mut ri = profile_rows(&arena);
    ri.stack_dictionary = Some(dictionary());
    let bytes = write(&ri);

    let idx = IndexReader::open(&bytes).unwrap();
    assert_eq!(
        idx.columns_table().names().collect::<Vec<_>>(),
        ["value", "stack_id"]
    );
    assert_eq!(
        idx.load_timestamps().unwrap().as_slice(),
        [1_000, 2_000, 3_000, 4_000]
    );
    assert_eq!(idx.values().unwrap(), Values(vec![10, 20, 30, 40]));
    let stacks: Vec<u64> = idx
        .stack_ids()
        .unwrap()
        .iter()
        .map(|s| s.as_u64())
        .collect();
    assert_eq!(stacks, [10, 20, 20, 30]);
    // The facets moved with their rows.
    let facets: Vec<_> = idx
        .materialize_rows(&[0, 1, 2, 3])
        .unwrap()
        .into_iter()
        .map(|row| row.fields)
        .collect();
    let facet = |v: &str| vec![("profile.type".to_string(), v.to_string())];
    assert_eq!(
        facets,
        [facet("cpu"), facet("alloc"), facet("cpu"), facet("alloc")]
    );

    assert!(idx.has_stack_dictionary());
    let dict = idx.stack_dictionary().unwrap();
    assert_eq!(dict, dictionary());
    assert_eq!(dict.len(), 3);
    // Every row's stack id resolves, leaf first.
    let leaves: Vec<&str> = stacks
        .iter()
        .map(|&id| dict.frames(id).unwrap().next().unwrap().0)
        .collect();
    assert_eq!(leaves, ["read", "main", "main", "malloc"]);
    assert_eq!(
        dict.frames(30).unwrap().collect::<Vec<_>>(),
        [("malloc", "native"), ("main", "native")]
    );
    assert!(dict.frames(99).is_none());
}

/// [`dictionary`], with a source file on `malloc` and a second `malloc` in
/// another file under stack 40.
fn dictionary_with_files() -> StackDictionary {
    let mut b = StackDictionaryBuilder::default();
    b.add_with_files(
        30,
        [("malloc", "native", "alloc.c"), ("main", "native", "")].into_iter(),
    );
    b.add(10, [("read", "kernel"), ("main", "native")].into_iter());
    b.add(20, [("main", "native")].into_iter());
    b.add_with_files(
        40,
        [("malloc", "native", "other.c"), ("main", "native", "")].into_iter(),
    );
    b.finish()
}

#[test]
fn the_source_files_of_the_frames_round_trip_in_their_own_chunk() {
    let arena = Bump::new();
    let mut ri = profile_rows(&arena);
    ri.stack_dictionary = Some(dictionary_with_files());
    let bytes = write(&ri);

    let idx = IndexReader::open(&bytes).unwrap();
    assert!(idx.has_stack_dictionary() && idx.has_frame_sources());
    let dict = idx.stack_dictionary().unwrap();
    assert_eq!(dict, dictionary_with_files());
    let files = |id| -> Vec<(&str, &str)> {
        dict.frame_indexes(id)
            .unwrap()
            .iter()
            .map(|&f| (dict.frame(f).unwrap().0, dict.frame_file(f)))
            .collect()
    };
    assert_eq!(files(30), [("malloc", "alloc.c"), ("main", "")]);
    assert_eq!(files(40), [("malloc", "other.c"), ("main", "")]);
    assert_eq!(files(10), [("read", ""), ("main", "")]);
    // By name and kind, the dictionary reads as it did without files.
    assert_eq!(
        dict.frames(40).unwrap().collect::<Vec<_>>(),
        [("malloc", "native"), ("main", "native")]
    );
}

#[test]
fn a_dictionary_without_source_files_writes_the_file_it_wrote_before() {
    let arena = Bump::new();
    let mut ri = profile_rows(&arena);
    ri.stack_dictionary = Some(dictionary());
    let bytes = write(&ri);

    let idx = IndexReader::open(&bytes).unwrap();
    assert!(idx.has_stack_dictionary());
    assert!(!idx.has_frame_sources());
    let dict = idx.stack_dictionary().unwrap();
    assert!(dict.sources().is_empty());
    assert_eq!(dict.frame_file(0), "");
}

#[test]
fn a_file_without_profile_columns_reads_as_before() {
    let arena = Bump::new();
    let mut ri = RowIndex::new(&arena, 100);
    let token = ri.intern(None, "a=x");
    ri.row(1_000, &[token]);
    let bytes = write(&ri);

    let idx = IndexReader::open(&bytes).unwrap();
    assert!(!idx.has_per_row_columns());
    assert!(!idx.has_stack_dictionary());
    assert!(matches!(idx.values(), Err(Error::ColumnMismatch(_))));
    assert!(matches!(idx.stack_ids(), Err(Error::ColumnMismatch(_))));
    assert!(idx.stack_dictionary().is_err());
    assert_eq!(idx.total_logs(), 1);
}

#[test]
fn an_empty_dictionary_writes_no_chunk() {
    let arena = Bump::new();
    let mut ri = profile_rows(&arena);
    ri.stack_dictionary = Some(StackDictionary::default());
    let bytes = write(&ri);

    let idx = IndexReader::open(&bytes).unwrap();
    assert!(!idx.has_stack_dictionary());
    assert_eq!(idx.stack_ids().unwrap().len(), SAMPLES.len());
}

#[test]
fn a_dictionary_without_the_stack_id_column_is_refused() {
    let arena = Bump::new();
    let mut ri = profile_rows(&arena);
    ri.stack_ids = None;
    ri.stack_dictionary = Some(dictionary());
    assert!(matches!(
        IndexWriter::write_into(&ri, Cursor::new(Vec::new()), Vec::new()),
        Err(Error::WriterMisuse(_)),
    ));
}

#[test]
fn a_profile_column_of_the_wrong_length_is_refused() {
    let arena = Bump::new();
    let mut ri = profile_rows(&arena);
    ri.values = Some(Values(vec![1]));
    assert!(matches!(
        IndexWriter::write_into(&ri, Cursor::new(Vec::new()), Vec::new()),
        Err(Error::ColumnLengthMismatch {
            column: "value",
            ..
        }),
    ));
}

/// Write a one-row file chunk by chunk whose `PDIC` is `dictionary`, packed
/// as-is — the writer does not validate it, the reader does.
fn file_with_dictionary(dictionary: &StackDictionary) -> Vec<u8> {
    let counts = ChunkCounts {
        columns: ColumnsPresent {
            stack_id: true,
            ..Default::default()
        },
        trace_id_index: false,
        trace_id_bloom: false,
        event_index: false,
        link_index: false,
        trace_rollup: false,
        trace_rollup_stats: false,
        stack_dictionary: true,
        frame_sources: !dictionary.sources().is_empty(),
        mid_fields: 0,
        high_fields: 0,
        stream_batches: 1,
    };
    let mut stack_ids = StackIds::with_capacity(1);
    stack_ids.push(StackId::from_u64(1));

    let mut w = ChunkWriter::new(Cursor::new(Vec::new()), counts).unwrap();
    w.summary(&Summary {
        min_timestamp_s: 0,
        max_timestamp_s: 0,
        record_count: 1,
        content_meta: Vec::new(),
    })
    .unwrap();
    w.metadata(&Metadata {
        histogram: Histogram {
            timestamps: vec![0],
            counts: vec![1],
        },
        id_ranges: IdRanges {
            low_end: KvId(0),
            mid_end: KvId(0),
            high_end: KvId(0),
        },
        tree: crate::SchemaTree::flat(&Vec::new().into()),
        columns: ColumnsTable(vec![ColumnEntry {
            name: StackIds::NAME.into(),
            ty: StackIds::COLUMN_TYPE,
        }]),
    })
    .unwrap();
    w.timestamps(&[1]).unwrap();
    w.primary(Vec::<(String, BitmapValue)>::new()).unwrap();
    w.stack_ids(&stack_ids).unwrap();
    w.stack_dictionary(dictionary).unwrap();
    if !dictionary.sources().is_empty() {
        w.frame_sources(dictionary).unwrap();
    }
    w.add_stream_batch(&StreamBatch::for_write(&[Vec::new()]))
        .unwrap();
    w.finish().unwrap().into_inner()
}

#[test]
fn a_malformed_dictionary_is_rejected_on_read() {
    // The same hand-built file reads fine with a sound dictionary...
    let bytes = file_with_dictionary(&dictionary());
    let idx = IndexReader::open(&bytes).unwrap();
    assert_eq!(idx.stack_dictionary().unwrap(), dictionary());

    // ...and is rejected, not indexed out of bounds, with a broken one.
    let bytes = file_with_dictionary(&StackDictionary::malformed_for_tests());
    let idx = IndexReader::open(&bytes).unwrap();
    assert!(idx.has_stack_dictionary());
    assert!(matches!(
        idx.stack_dictionary(),
        Err(Error::CorruptIndex(_))
    ));
    // The column itself is sound and still readable.
    assert_eq!(idx.stack_ids().unwrap().len(), 1);
}

#[test]
fn malformed_frame_sources_are_rejected_on_read() {
    let bytes = file_with_dictionary(&dictionary_with_files());
    let idx = IndexReader::open(&bytes).unwrap();
    assert_eq!(idx.stack_dictionary().unwrap(), dictionary_with_files());

    // Source files that are not one per frame of the dictionary.
    let bytes = file_with_dictionary(&dictionary().with_malformed_sources_for_tests());
    let idx = IndexReader::open(&bytes).unwrap();
    assert!(idx.has_frame_sources());
    assert!(matches!(
        idx.stack_dictionary(),
        Err(Error::CorruptIndex(_))
    ));
}

#[test]
fn frame_sources_without_the_dictionary_are_refused() {
    let counts = ChunkCounts {
        columns: ColumnsPresent::default(),
        trace_id_index: false,
        trace_id_bloom: false,
        event_index: false,
        link_index: false,
        trace_rollup: false,
        trace_rollup_stats: false,
        stack_dictionary: false,
        frame_sources: true,
        mid_fields: 0,
        high_fields: 0,
        stream_batches: 1,
    };
    assert!(matches!(
        ChunkWriter::new(Cursor::new(Vec::new()), counts),
        Err(Error::WriterMisuse(_)),
    ));
}
