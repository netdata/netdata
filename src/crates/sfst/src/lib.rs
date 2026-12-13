//! Container format for split-FST log indexes.
//!
//! An SFST file holds one **primary** FST of
//! low-cardinality `key=value` pairs, zero or more **secondary** chunks
//! (mid-cardinality per-field FSTs, high-cardinality per-field sorted lists),
//! and one or more **stream-batch** chunks carrying the log entries
//! themselves — every chunk addressed by id through a [`chunk_file`] TOC,
//! so a reader can mmap the file and fetch any chunk in O(1). Each SFST
//! covers exactly one content stream — the producer's partition, opaque to
//! this crate.
//!
//! The complete on-disk specification — chunk layout, ids, encoding,
//! version compatibility, and reader access patterns — lives in
//! `FORMAT.md` alongside this crate. Treat it as the source of truth;
//! the rustdoc here covers only the public API.
//!
//! # Two planes
//!
//! **Fill/write** — a producer fills a [`RowIndex`] with interned
//! `(timestamp, key=value)` rows, and `build` turns them into chunks
//! through the container-level `ChunkWriter`, wrapped by [`IndexWriter`].
//! Decoding WAL frames into rows is the producer's concern (`ng-index`
//! is the in-tree producer), so that stack stays out of this crate's
//! dependency graph.
//!
//! **Read/query** — [`IndexReader`] is the query API; [`read_summary`]
//! the cheap header+TOC+`SUMR` scan (it also serves summary-only files,
//! which [`IndexReader::open`](IndexReader::open) rejects); [`query`]
//! the query vocabulary; [`registry`] the per-directory file registry.
//!
//! The chunk-level writer and reader stay internal — test fixtures and
//! the `inspect` example reach them via the `test-util` feature.
//!
//! Per-value bitmaps are [`treight::Bitmap`]s embedded in the on-disk
//! payloads — one `Copy` descriptor plus tree-bytes blob per distinct
//! `key=value`, over the file's time-sorted positions. This crate
//! enables treight's `roaring` + `serde` features for them.
//!
//! # Modules
//!
//! - Write plane: `row_index` (the Phase-1 index the producer fills),
//!   `kv_interner` (xxhash64 `key=value` interner), `prefix_map` (the
//!   FST-backed prefix map the primary and mid-card chunks build on),
//!   `bitset` (O(n) ordering of dense u32 values), `build` (Phase 2,
//!   private), `writer` (container mechanics), `index_writer`.
//! - Read plane: `reader` (chunk decode + [`read_summary`]),
//!   `index_reader` ([`IndexReader`]), `query` (public query types).
//! - Shared: `schema` (typed chunk payloads), `error` ([`Error`]),
//!   `registry`.
//! - Traces signal: `trace_index`, `trace_bloom`, `span_extras`,
//!   `trace_rollup` (the TIDX / TBLM / EVNB+LNKB / TRSU chunks),
//!   `trace_combine` (the one trace assembler, shared with `sfsq`).
//! - Profiles signal: `stack_dictionary` (the PDIC and PSRC chunks).
//!
//! The re-exports below are the public surface: those entry points plus
//! the data vocabulary they exchange.
//!
//! Consumers (grep-verified): `ng-index` produces SFSTs from the
//! flattened WAL; `sfsq` / `sfsq-cli` query them; `otel-ledger` composes
//! the per-tenant registries; `file-lifecycle` embeds [`Registry`];
//! `otel-ingestor` recovers the startup seq via
//! [`scan_max_sequence_recursive`].
//!
//! # Example
//!
//! ```
//! use bumpalo::Bump;
//! use sfst::{IndexReader, IndexWriter, RowIndex};
//!
//! // Phase 1: a producer interns rows into a RowIndex.
//! let arena = Bump::new();
//! let mut rows = RowIndex::new(&arena, sfst::DEFAULT_CARDINALITY_THRESHOLD);
//! let token = rows.intern(None, "level=info");
//! rows.row(1_700_000_000_000_000_000, &[token]);
//!
//! // Phase 2: write the SFST (content_meta is the producer's opaque
//! // identity blob; the partition key lives in the file name, not here).
//! let (buf, summary, _metadata) =
//!     IndexWriter::write_into(&rows, std::io::Cursor::new(Vec::new()), Vec::new()).unwrap();
//! assert_eq!(summary.record_count, 1);
//!
//! // Read back through the query API.
//! let idx = IndexReader::open(buf.get_ref()).unwrap();
//! assert!(idx.primary_lookup(b"level=info").is_some());
//! ```

mod bitset;
mod error;
mod index_reader;
mod index_writer;
mod kv_interner;
mod prefix_map;
pub mod query;
mod reader;
mod row_index;
mod schema;
mod span_extras;
mod stack_dictionary;
mod trace_bloom;
pub mod trace_combine;
mod trace_index;
mod trace_rollup;
mod vocab_match;
mod writer;

pub mod registry;

pub use error::Error;
pub use index_reader::{
    BitmapFilter, CompiledTracePlan, GroupCondition, IdColumnKind, IndexReader, MetaReader,
    NumberCmp, NumberValue, PartEvidence, PlanMatcher, PlanTerm, RollupEvidence, RollupRefOutcome,
    RollupRefResolver, ScanLimits, ScanWork, Trace, TraceEvent, TraceFileSession, TraceLink,
    TracePlan, TraceSpan, numeric_token_matches,
};
pub use index_writer::IndexWriter;
pub use kv_interner::KvSlot;
pub(crate) use prefix_map::{BuildError, PrefixMap};
pub use query::{
    Bucket, FacetResult, Filter, Grid, Matcher, MaterializedRow, Timeline, Timestamps,
    compile_pattern, compile_query,
};
pub use reader::{read_summary, read_summary_path};
pub use registry::{Evictions, File, Registry, RetentionPolicy};
pub use row_index::RowIndex;
pub use span_extras::{EventIndex, EventRef, EventRows, LinkIndex, LinkRef, LinkRows};
pub use stack_dictionary::{FrameSources, StackDictionary, StackDictionaryBuilder};
pub use trace_bloom::{RepeatFilter, TraceIdBloom};
pub use trace_combine::{CombineOutcome, LoadedSources, SpanRef, SpanSource};
pub use trace_index::TraceIdIndex;
pub use trace_rollup::{
    ROLLUP_NO_REF, ROOT_CLAIM_NONE, ROOT_CLAIM_TRUE, ROOT_CLAIM_WITHHELD, RollupRow, StatsRow,
    TraceRollup, TraceRollupRows, TraceRollupStats,
};
pub use vocab_match::{ContainsMatcher, MatchClass, ValueMatcher};

/// Deterministic opaque partition key for tests. SFST treats `partition_key` as
/// an opaque `u64` and never decodes it, so tests fabricate distinct keys per
/// logical stream without depending on the content-plane identity codec — same
/// label → same key, different label → (almost surely) different key.
#[cfg(test)]
pub(crate) fn opaque_partition_key(namespace: &str, name: &str) -> u64 {
    use std::hash::{Hash, Hasher};
    let mut h = std::collections::hash_map::DefaultHasher::new();
    namespace.hash(&mut h);
    name.hash(&mut h);
    h.finish()
}

/// Highest SFST sequence on disk across every tenant subdir of
/// `base`. Returns `0` when `base` is missing or empty.
pub fn scan_max_sequence_recursive(base: &std::path::Path) -> std::io::Result<u64> {
    file_registry::scan_max_sequence_recursive(base, registry::SFST_EXT)
}
pub use schema::{
    BitmapValue, ColumnEntry, ColumnType, ColumnsTable, DEFAULT_CARDINALITY_THRESHOLD,
    DroppedAttributeCounts, Durations, FieldEntry, FieldTable, FieldTier, Flags, HighField,
    Histogram, IdRanges, KvId, LeafStats, Metadata, NodeId, ObservedTimestamps, ParentSpanIds,
    SchemaEdge, SchemaNode, SchemaTree, SpanId, SpanIds, StackId, StackIds, Step, StreamBatch,
    Summary, TraceId, TraceIds, ValueKind, ValueKinds, Values,
};
// Writer-input-only vocabulary stays crate-internal (Phase 2 owns the writer).
pub(crate) use schema::{ALL_COLUMNS, ColumnSpec};

// The chunk-level reader/writer surface, exposed only for test fixtures and
// raw-format introspection (the `inspect` example).
#[cfg(feature = "test-util")]
pub use reader::ChunkReader;
#[cfg(feature = "test-util")]
pub use writer::{ChunkCounts, ChunkWriter, ColumnsPresent};

// ── Format constants ─────────────────────────────────────────────
//
// The container's magic, version, and chunk ids never leave this
// crate: producers write through [`ChunkWriter`]'s typed methods, so
// the canonical chunk order and the id encoding exist in exactly one
// place. `FORMAT.md` is the source of truth for what each id carries.

const MAGIC: &[u8; 4] = b"SFST";

// Current on-disk version. Readers accept exactly this version; any other
// is rejected on open. FORMAT.md documents the format and the bump policy.
const VERSION: u32 = 1;

const CHUNK_SUMMARY: chunk_file::ChunkId = *b"SUMR";
const CHUNK_META: chunk_file::ChunkId = *b"META";
const CHUNK_PRIMARY: chunk_file::ChunkId = *b"PRIM";
const CHUNK_TIMS: chunk_file::ChunkId = *b"TIMS";
// Optional per-row column chunks (one per column), written in the COLD region
// (after PRIM) so a query decodes a column only on demand. Each present column is
// listed in the META `ColumnsTable`; a file with no per-row columns carries none of
// these.
const CHUNK_OBSERVED_TS: chunk_file::ChunkId = *b"OBTS";
const CHUNK_TRACE_IDS: chunk_file::ChunkId = *b"TRCE";
const CHUNK_SPAN_IDS: chunk_file::ChunkId = *b"SPAN";
const CHUNK_FLAGS: chunk_file::ChunkId = *b"FLAG";
const CHUNK_DROPPED_ATTRS: chunk_file::ChunkId = *b"DRAC";
// Span-only per-row columns (traces signal): the parent span id and the span
// duration. Same cold-region placement and independent-optionality as the
// columns above; logs files carry neither.
const CHUNK_PARENT_SPAN_IDS: chunk_file::ChunkId = *b"PSPN";
const CHUNK_DURATION: chunk_file::ChunkId = *b"DURN";
// Optional `trace_id` index (cold region, after the per-row columns): a
// first-byte fanout + a position permutation sorted by `trace_id`, for O(log)
// trace-by-id lookup over the chronological `TRCE` column (see `trace_index`).
// Additive and TOC-indexed — a file without it simply lacks the chunk, and a
// reader that ignores it reads the rest unchanged, so its presence needs no
// version bump.
const CHUNK_TRACE_INDEX: chunk_file::ChunkId = *b"TIDX";
// Optional span event / link structures (cold region, after TIDX): per-row
// prefix-sum skeletons whose token refs point at the same interned KvIds the
// rows carry — grouping/order/per-item scalars for OTLP `Span.events[]` /
// `Span.links[]`. Same additive TOC-indexed contract as TIDX (see
// `span_extras`).
const CHUNK_EVENTS: chunk_file::ChunkId = *b"EVNB";
const CHUNK_LINKS: chunk_file::ChunkId = *b"LNKB";
// Optional per-file trace rollup (cold region, after the span structures —
// matching the writer stage order): one row per distinct set trace id — the
// trace-level aggregate for the overview fold and the search gate, without
// assembly.
// Same additive TOC-indexed contract as TIDX (see `trace_rollup`).
const CHUNK_TRACE_ROLLUP: chunk_file::ChunkId = *b"TRSU";
const CHUNK_TRACE_ROLLUP_STATS: chunk_file::ChunkId = *b"TRSS";
// Optional per-file trace-id bloom (cold region, after TIDX): a serialized
// fastbloom filter over the file's distinct set trace ids — "definitely not in
// this file" for cross-file trace-by-id, at a 0.001% write-time FP target. Same
// additive TOC-indexed contract as TIDX (see `trace_bloom`).
const CHUNK_TRACE_BLOOM: chunk_file::ChunkId = *b"TBLM";
// Profile per-row columns (profiles signal): the sample value and the id of
// its call stack. Same cold-region placement and independent-optionality as
// the other per-row columns; logs and traces files carry neither.
const CHUNK_VALUES: chunk_file::ChunkId = *b"PVAL";
const CHUNK_STACK_IDS: chunk_file::ChunkId = *b"PSTK";
// Optional per-file stack dictionary (cold region, after the trace chunks —
// matching the writer stage order): the call stacks the `PSTK` column
// references, resolved to frame names. Same additive TOC-indexed contract as
// TIDX (see `stack_dictionary`).
const CHUNK_STACK_DICTIONARY: chunk_file::ChunkId = *b"PDIC";
// Optional source file per frame of the stack dictionary, right after it:
// parallel to PDIC's frame arrays, written only when a frame has a file.
// Additive: PDIC is unchanged by it, and a reader that does not know PSRC
// ignores it.
const CHUNK_FRAME_SOURCES: chunk_file::ChunkId = *b"PSRC";

/// Minimum number of logs in each stream batch. Files with fewer than
/// `MIN_LOGS_PER_BATCH` total logs use a single batch; otherwise the
/// batch count grows up to [`MAX_STREAM_BATCHES`] so that no batch ever
/// holds fewer than ~`MIN_LOGS_PER_BATCH` entries.
pub const MIN_LOGS_PER_BATCH: u32 = 1024;

/// Hard cap on the number of stream-batch chunks per SFST. Chosen so the
/// per-value batch-membership mask fits in a `u8` (one bit per batch).
pub const MAX_STREAM_BATCHES: u8 = 8;

/// Default zstd compression level used for most chunk payloads —
/// high-card values, stream batches, timestamps, summary, metadata.
/// These payloads either carry random data (string columns, KvId
/// sequences) or are small enough that higher zstd levels don't recoup
/// their CPU cost. Private: [`ChunkWriter`] owns the level-to-chunk
/// pairing.
pub(crate) const ZSTD_LEVEL_DEFAULT: i32 = 1;

/// Elevated zstd compression level for FST chunks (primary +
/// mid-card). FSTs share prefix structure across many `key=value`
/// strings; the higher level lets zstd's longer-range match search
/// find that redundancy and pay off the extra CPU with a noticeably
/// smaller payload. Private: [`ChunkWriter`] owns the pairing.
pub(crate) const ZSTD_LEVEL_FST: i32 = 3;

/// Number of stream-batch (`SB{i}`) chunks in a file with `record_count`
/// log entries. Both writer and reader call this; the rule is the
/// format invariant, not stored in the file.
pub fn num_stream_batches(record_count: u32) -> u8 {
    (record_count / MIN_LOGS_PER_BATCH).clamp(1, MAX_STREAM_BATCHES as u32) as u8
}

/// Logical batch size for a file with `record_count` log entries. Used by
/// the writer to partition log positions into batches and by the reader
/// to decide which batch a given position belongs to.
///
/// Returns `1` for an empty file (`record_count == 0`) — there are no
/// positions to partition, but a non-zero divisor lets callers compose
/// the result with integer division without a separate `record_count == 0`
/// branch.
pub fn stream_batch_size(record_count: u32) -> u32 {
    if record_count == 0 {
        return 1;
    }
    record_count.div_ceil(num_stream_batches(record_count) as u32)
}

/// Chunk id for the mid-card field FST at `index`. The id encodes the
/// index in its trailing two bytes, big-endian, so each mid-card chunk
/// has a unique 4-byte id of the form `b"MF{hi}{lo}"`.
fn mid_field_id(index: u16) -> chunk_file::ChunkId {
    [b'M', b'F', (index >> 8) as u8, (index & 0xff) as u8]
}

/// Chunk id for the high-card field sorted list at `index`. Same shape
/// as [`mid_field_id`] but with prefix `b"HF"`.
fn high_field_id(index: u16) -> chunk_file::ChunkId {
    [b'H', b'F', (index >> 8) as u8, (index & 0xff) as u8]
}

/// Chunk id for the stream-batch chunk at `index` (0..[`MAX_STREAM_BATCHES`]).
/// Encodes the index as a single ASCII digit in the trailing byte, e.g.
/// `b"SB00"` through `b"SB07"`.
fn stream_batch_id(index: u8) -> chunk_file::ChunkId {
    // Out of range, `b'0' + index` still yields plausible bytes — index 8
    // gives `b"SB08"`, index 10 a non-digit `b':'` — but no reader ever
    // asks for those ids. The cap is a format invariant, so catch misuse
    // in debug rather than pay for it at runtime.
    debug_assert!(index < MAX_STREAM_BATCHES, "batch index out of range");
    [b'S', b'B', b'0', b'0' + index]
}

#[cfg(test)]
mod tests;
