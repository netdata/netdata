//! Phase 1 of indexing: the in-memory [`RowIndex`] a producer fills
//! while reading its source — for the in-tree producer, decoding WAL frames
//! (`src/crates/ng-index/src/indexing.rs`) — before Phase 2 (`index_writer.rs`,
//! behind [`crate::IndexWriter`]) streams it out as on-disk chunks.
//!
//! Core structures, plus the optional per-row columns on [`RowIndex`]:
//!
//! 1. **KeyValueInterner** — assigns a [`KvSlot`] to each unique `key=value` string.
//! 2. **kv_bitmaps: Vec\<RoaringBitmap\>** — one bitmap per [`KvSlot`], tracking
//!    which row positions contain that `key=value` pair.
//! 3. **row_entries: Vec\<Vec\<KvSlot\>\>** — per row position, the slots its
//!    attributes produced (the Phase-2 stream-batch serialization input).
//! 4. **timestamps: Vec\<i64\>** — nanosecond timestamp per row position, feeding
//!    the time-sort remap and the sparse histogram.
//!
//! # Insertion order
//!
//! [`row`](RowIndex::row) appends each row at the next position, so positions
//! number rows in read order, not by time. Every bitmap, row entry, and
//! column is parallel to that numbering, and Phase 2 relies on it: it builds
//! the [`TimeOrder`] remap from the timestamps and translates every structure
//! to chronological order, so contiguous positions mean contiguous time on
//! disk.
//!
//! # Lifecycle
//!
//! [`RowIndex::new`] → intern pairs (`lookup_hash`/`intern`) and call `row`
//! per record → attach whichever optional columns/accumulators apply → hand
//! the value to [`crate::IndexWriter::write_file`]. Only `index_writer.rs` reads the
//! struct's fields. Interned strings live in the caller's [`Bump`] arena, so
//! the index borrows it through filling and writing; Phase 1 materializes
//! every row in memory, and Phase 2's peak beyond the `RowIndex` itself is a
//! single packed chunk.

use bumpalo::Bump;
use roaring::RoaringBitmap;

use crate::kv_interner::{KeyValueInterner, KvSlot};
use crate::{
    DroppedAttributeCounts, Durations, Flags, Histogram, ObservedTimestamps, ParentSpanIds,
    SpanIds, StackDictionary, StackIds, TraceIds, Values,
};

/// The output of Phase 1: everything a producer extracts from its source,
/// handed to Phase 2 as one value. See the module docs for the structure
/// list, the insertion-order contract, and the lifecycle.
pub struct RowIndex<'a> {
    /// The `key=value` interner: a unique [`KvSlot`] per distinct string, plus
    /// the per-field grouping and cardinality tiers the `*_fields` and
    /// [`tier_assignment`](Self::tier_assignment) queries read.
    pub(crate) kv_interner: KeyValueInterner<'a>,
    /// One bitmap per key=value slot: `kv_bitmaps[slot.idx()]` holds the row
    /// positions (insertion order) that contain that pair.
    pub(crate) kv_bitmaps: Vec<RoaringBitmap>,
    /// Per-row slot lists: `row_entries[pos]` holds every key=value slot the
    /// row at that position carries — the input Phase 2 serializes into
    /// stream batches.
    pub(crate) row_entries: Vec<Vec<KvSlot>>,
    /// Nanosecond timestamp per row position (insertion order).
    pub(crate) timestamps: Vec<i64>,
    /// Optional per-row columns, **insertion order**, parallel to `timestamps`.
    /// Each field below is independently optional — a producer fills whichever
    /// it has, in any combination (or none, feeding rows only via
    /// [`row`](RowIndex::row)). Phase 2 reorders each present column to
    /// chronological order and writes its chunk (`OBTS`/`TRCE`/`SPAN`/`FLAG`/
    /// `DRAC`, plus the traces-only `PSPN`/`DURN` and the profiles-only
    /// `PVAL`/`PSTK`) in the cold region; an
    /// absent column writes no chunk and gets no manifest entry. Every present
    /// column MUST have one value per row ([`crate::Error::ColumnLengthMismatch`]
    /// at write time).
    pub observed_timestamps: Option<ObservedTimestamps>,
    /// Per-row trace ids (`TRCE`).
    pub trace_ids: Option<TraceIds>,
    /// Per-row span ids (`SPAN`).
    pub span_ids: Option<SpanIds>,
    /// Per-row flag words (`FLAG`).
    pub flags: Option<Flags>,
    /// Per-row dropped-attribute counts (`DRAC`).
    pub dropped_attribute_counts: Option<DroppedAttributeCounts>,
    /// Span `parent_span_id` column (`PSPN`; traces signal; logs leave it `None`).
    pub parent_span_ids: Option<ParentSpanIds>,
    /// Span `duration` column (`DURN`; traces signal; logs leave it `None`).
    pub durations: Option<Durations>,
    /// Profile sample `value` column (`PVAL`; profiles signal; logs and
    /// traces leave it `None`).
    pub values: Option<Values>,
    /// Profile sample `stack_id` column (`PSTK`; profiles signal; logs and
    /// traces leave it `None`).
    pub stack_ids: Option<StackIds>,
    /// Producer signal: write the `trace_id` index (`TIDX`). The index
    /// is built in Phase 2 from the chronological `trace_ids` column, so this
    /// MUST only be set together with `trace_ids` (enforced in `index_writer.rs`).
    /// The logs path leaves it `false` — its `trace_ids` are per-record
    /// correlation ids, not a trace key to group rows by.
    pub write_trace_id_index: bool,
    /// Producer signal: write the per-file trace-id bloom (`TBLM`).
    /// Derived from the trace-id index, so this MUST only be set together with
    /// [`write_trace_id_index`](Self::write_trace_id_index); the chunk is also
    /// skipped when the file has no set trace id. The logs path leaves it
    /// `false`.
    pub write_trace_id_bloom: bool,
    /// Span event structure accumulator (`EVNB` chunk; traces indexing only).
    /// When present it MUST have exactly one ended row per
    /// [`row`](RowIndex::row) call ([`crate::Error::ColumnLengthMismatch`] at
    /// write time). See [`crate::EventRows`].
    pub events: Option<crate::EventRows>,
    /// Span link structure accumulator (`LNKB` chunk; traces indexing only).
    /// Same row protocol as [`events`](Self::events). See
    /// [`crate::LinkRows`].
    pub links: Option<crate::LinkRows>,
    /// Per-file trace rollup accumulator (`TRSU` chunk; traces indexing
    /// only). Trace-keyed (no per-row protocol); skipped at write time when
    /// it holds no rows. See [`crate::TraceRollupRows`].
    pub trace_rollup: Option<crate::TraceRollupRows>,
    /// The call stacks the `stack_ids` column references (`PDIC` chunk;
    /// profiles indexing only). File-keyed (no per-row protocol); skipped at
    /// write time when it holds no stacks, and MUST only be set together with
    /// `stack_ids` (enforced in `writer.rs`). See [`StackDictionary`].
    pub stack_dictionary: Option<StackDictionary>,
    /// The typed schema tree to persist as the on-disk field descriptor
    /// (`Metadata.tree`). `Some` when a producer with typed flattening supplies
    /// it (the `ng-index` path) — structure + per-leaf `ValueKind`, leaf stats
    /// filled at write time from the per-field cardinality/tier. `None` for a
    /// producer that feeds only raw `(ts, key=value)` rows and supplies no typed
    /// tree; the writer then synthesizes a flat `Str`-typed tree from the derived
    /// field table so every file carries a valid descriptor.
    pub tree: Option<crate::SchemaTree>,
}

impl<'a> RowIndex<'a> {
    /// An empty index. `arena` owns the interned strings for the lifetime
    /// of filling and writing; `cardinality_threshold` sets the
    /// interner's low/mid/high field tiers.
    pub fn new(arena: &'a Bump, cardinality_threshold: u32) -> Self {
        Self {
            kv_interner: KeyValueInterner::new(arena, cardinality_threshold),
            kv_bitmaps: Vec::new(),
            row_entries: Vec::new(),
            timestamps: Vec::new(),
            observed_timestamps: None,
            trace_ids: None,
            span_ids: None,
            flags: None,
            dropped_attribute_counts: None,
            parent_span_ids: None,
            durations: None,
            values: None,
            stack_ids: None,
            write_trace_id_index: false,
            write_trace_id_bloom: false,
            events: None,
            links: None,
            trace_rollup: None,
            stack_dictionary: None,
            tree: None,
        }
    }

    /// Total number of rows processed so far.
    pub fn num_rows(&self) -> usize {
        self.row_entries.len()
    }

    /// Build a permutation table mapping insertion-order positions to
    /// time-sorted positions.
    pub(crate) fn time_order(&self) -> TimeOrder {
        build_time_order(&self.timestamps)
    }

    /// Build a sparse histogram from the timestamps in chronological order.
    /// Phase 2 reuses it for both the `Summary` min/max and the `META` payload.
    pub(crate) fn sparse_histogram(&self, time_order: &TimeOrder) -> Histogram {
        build_sparse_histogram(&self.timestamps, time_order)
    }

    /// Resolve a key=value slot to its string.
    pub fn resolve(&self, slot: KvSlot) -> &str {
        self.kv_interner.resolve(slot)
    }

    /// The per-slot bitmap: which row positions (insertion order) contain the
    /// pair interned under `slot`.
    pub(crate) fn bitmap(&self, slot: KvSlot) -> &RoaringBitmap {
        &self.kv_bitmaps[slot.idx()]
    }

    /// Low-cardinality fields (< threshold), sorted by field name.
    pub(crate) fn low_fields(&self) -> Vec<(&str, &[KvSlot])> {
        self.kv_interner.low_fields()
    }

    /// Mid-cardinality fields ([threshold, 10*threshold)), sorted by field name.
    pub(crate) fn mid_fields(&self) -> Vec<(&str, &[KvSlot])> {
        self.kv_interner.mid_fields()
    }

    /// High-cardinality fields (>= 10*threshold), sorted by field name.
    pub(crate) fn high_fields(&self) -> Vec<(&str, &[KvSlot])> {
        self.kv_interner.high_fields()
    }

    /// All slots in canonical order — low → mid → high tier, fields by name,
    /// values sorted — the ordering `index_writer.rs`'s `KvId` translation depends
    /// on. Delegates to the interner; the [`FieldTier`](crate::FieldTier)
    /// labels themselves are assigned in `index_writer.rs`.
    pub(crate) fn tier_assignment(&self) -> [Vec<KvSlot>; 3] {
        self.kv_interner.tier_assignment()
    }

    /// Ensure kv_bitmaps vec has an entry for the given key=value ID.
    fn ensure_bitmap(&mut self, kv_slot: KvSlot) {
        if kv_slot.idx() >= self.kv_bitmaps.len() {
            self.kv_bitmaps
                .resize_with(kv_slot.idx() + 1, RoaringBitmap::new);
        }
    }
}

/// Row ingestion: the producer interns each `key=value` pair to a [`KvSlot`]
/// (directly or via the hash fast path) and hands the per-row slot list back;
/// each call lands the row in the per-row Phase-1 structures (timestamps,
/// slot list, per-slot bitmaps).
impl<'a> RowIndex<'a> {
    /// Hash-only fast-path lookup: returns the slot a `key=value` was
    /// interned under if the producer's `xxhash64` is unambiguous, letting
    /// the caller skip formatting the string. Returns `None` (forcing
    /// [`intern`](Self::intern)) for an unseen or collision-ambiguous hash —
    /// the interner answers `None` for any hash it has seen more than one
    /// distinct string for, so a hit is always collision-safe.
    pub fn lookup_hash(&mut self, hash: u64) -> Option<KvSlot> {
        self.kv_interner.lookup_hash(hash)
    }

    /// Intern a `key=value` pair, deduplicating by the **full string**.
    /// `hash` is the producer's pre-computed `xxhash64(kv)` when available
    /// (collision-safe: a hash hit re-checks the stored string), `None`
    /// otherwise.
    pub fn intern(&mut self, hash: Option<u64>, kv: &str) -> KvSlot {
        match hash {
            Some(h) => self.kv_interner.intern_with_hash(h, kv),
            None => self.kv_interner.intern(kv),
        }
    }

    /// One row: its timestamp and the interned slots of every
    /// `key=value` pair it carries (duplicates allowed — a multi-valued
    /// field emits one pair per value).
    pub fn row(&mut self, ts_ns: i64, tokens: &[KvSlot]) {
        let pos = self.row_entries.len() as u32;
        self.timestamps.push(ts_ns);
        for &kv_slot in tokens {
            self.ensure_bitmap(kv_slot);
            self.kv_bitmaps[kv_slot.idx()].insert(pos);
        }
        self.row_entries.push(tokens.to_vec());
    }
}

// ---------------------------------------------------------------------------
// Time-sort remap and sparse histogram
// ---------------------------------------------------------------------------

/// Bidirectional mapping between insertion order and chronological order,
/// built from the Phase-1 timestamps.
pub struct TimeOrder {
    /// `sorted_position[insertion_pos] = sorted_pos`
    sorted_position: Vec<u32>,
    /// `insertion_position[sorted_pos] = insertion_pos`
    insertion_position: Vec<u32>,
}

impl TimeOrder {
    /// Map an insertion-order position to its chronological position.
    #[inline]
    pub fn to_sorted(&self, insertion_pos: u32) -> u32 {
        self.sorted_position[insertion_pos as usize]
    }

    /// Iterate insertion-order positions in chronological order.
    pub fn iter_by_time(&self) -> impl Iterator<Item = u32> + '_ {
        self.insertion_position.iter().copied()
    }

    /// Total number of row positions (universe size).
    pub fn len(&self) -> u32 {
        self.sorted_position.len() as u32
    }
}

/// Build a permutation table that maps insertion-order positions to
/// time-sorted positions.
///
/// # Example
///
/// Five rows indexed in insertion order carry timestamps
/// `10:03, 10:01, 10:05, 10:00, 10:02`. Chronologically they sort to
/// positions `3, 1, 4, 0, 2`, so `sorted_position[0] = 3` (the 10:03 row is
/// 4th in time) and `insertion_position[0] = 3` (the earliest row, 10:00,
/// sits at insertion position 3). A bitmap holding `{0, 2}` — the 10:03 and
/// 10:05 rows — translates to `{3, 4}`, the last two events chronologically.
///
fn build_time_order(timestamps: &[i64]) -> TimeOrder {
    let n = timestamps.len();

    let mut insertion_position: Vec<u32> = (0..n as u32).collect();
    insertion_position.sort_by_key(|&i| timestamps[i as usize]);

    let mut sorted_position = vec![0u32; n];
    for (sorted_pos, &original_pos) in insertion_position.iter().enumerate() {
        sorted_position[original_pos as usize] = sorted_pos as u32;
    }

    TimeOrder {
        sorted_position,
        insertion_position,
    }
}

/// Build a sparse histogram from the rows in chronological order.
///
/// Timestamps truncate to whole seconds; each entry records
/// (second, cumulative count of rows up to and including that second) — one
/// entry per second that has at least one row.
fn build_sparse_histogram(timestamps: &[i64], time_order: &TimeOrder) -> Histogram {
    if timestamps.is_empty() {
        return Histogram {
            timestamps: Vec::new(),
            counts: Vec::new(),
        };
    }

    let mut hist_ts: Vec<u32> = Vec::new();
    let mut hist_counts: Vec<u32> = Vec::new();
    let mut prev_sec = u32::MAX;

    for (i, ins_pos) in time_order.iter_by_time().enumerate() {
        let sec = (timestamps[ins_pos as usize] / 1_000_000_000) as u32;
        if sec != prev_sec {
            if prev_sec != u32::MAX {
                hist_ts.push(prev_sec);
                hist_counts.push(i as u32);
            }
            prev_sec = sec;
        }
    }

    // Emit the final bucket — the loop above only flushes a second once the
    // next differing second appears.
    hist_ts.push(prev_sec);
    hist_counts.push(timestamps.len() as u32);

    Histogram {
        timestamps: hist_ts,
        counts: hist_counts,
    }
}
