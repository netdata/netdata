//! SFST format reader.
//!
//! [`ChunkReader`] opens a byte slice (typically an mmap) and exposes the
//! log-index file's chunks as typed values. Decompression and
//! deserialization happen lazily — `open` only parses the header and
//! TOC. The metadata chunk is cached on first access since it carries
//! the schema tree (the field descriptor); the flat field table — used
//! to bucket secondary chunks into mid/high subtypes — is derived from
//! it and cached alongside.
//!
//! Consumers (grep-verified): the query plane —
//! [`IndexReader`](crate::IndexReader) (`index_reader.rs`) — wraps a
//! [`ChunkReader`] and is the only non-test user of the crate-internal
//! accessors (`primary`, `mid_field`, `high_field`); `registry` recovers
//! through [`read_summary_path`]; [`ChunkReader`] itself is re-exported
//! under `test-util` for fixtures, the `inspect` example, and
//! `benches/decode.rs`.

use std::cell::OnceCell;

use crate::PrefixMap;
use chunk_file::container::{self, Container};
use serde::de::DeserializeOwned;

use crate::{
    BitmapValue, CHUNK_DROPPED_ATTRS, CHUNK_DURATION, CHUNK_FLAGS, CHUNK_FRAME_SOURCES, CHUNK_META,
    CHUNK_OBSERVED_TS, CHUNK_PARENT_SPAN_IDS, CHUNK_PRIMARY, CHUNK_SPAN_IDS,
    CHUNK_STACK_DICTIONARY, CHUNK_STACK_IDS, CHUNK_SUMMARY, CHUNK_TIMS, CHUNK_TRACE_IDS,
    CHUNK_TRACE_INDEX, CHUNK_VALUES, ColumnType, ColumnsTable, DroppedAttributeCounts, Durations,
    Error, FieldTable, FieldTier, Flags, HighField, MAGIC, MAX_STREAM_BATCHES, Metadata,
    ObservedTimestamps, ParentSpanIds, SchemaTree, SpanIds, StackDictionary, StackIds, StreamBatch,
    Summary, TraceIdIndex, TraceIds, VERSION, Values, high_field_id, mid_field_id,
    num_stream_batches, stream_batch_id,
};

/// Read just the [`Summary`] of an SFST from its bytes.
///
/// Touches only the header, TOC, and `SUMR` chunk, and works on **every**
/// SFST — including summary-only files (the format's minimal valid shape),
/// which [`IndexReader::open`](crate::IndexReader::open) refuses because
/// they carry no queryable chunks. The cheap path for recovery/registry-style
/// scans that need identity + time range + record count without a query.
pub fn read_summary(data: &[u8]) -> Result<Summary, Error> {
    ChunkReader::open(data)?.summary()
}

/// Read ONLY the [`Summary`] of a sealed SFST on disk, cheaply: the file
/// is memory-mapped and just the header + TOC + `SUMR` pages fault in —
/// never the whole file (`Advice::Random` suppresses readahead, on unix).
/// The pattern the registry's recovery uses, exposed for tools that need
/// a summary without loading the file (e.g. building query candidates).
///
/// Sealed SFSTs are immutable once finalized, so the short-lived read-only
/// mapping is sound.
pub fn read_summary_path(path: &std::path::Path) -> Result<Summary, Error> {
    let file = std::fs::File::open(path)?;
    // SAFETY: sealed SFSTs are immutable (the ingestor rolls new files
    // rather than mutating); a read-only map for the duration of this
    // call cannot observe concurrent modification.
    let mmap = unsafe { memmap2::Mmap::map(&file) }?;
    #[cfg(unix)]
    let _ = mmap.advise(memmap2::Advice::Random);
    read_summary(&mmap)
}

/// Decompress zstd, then deserialize with bincode (the standard config).
/// Crate-internal: consumers read through [`ChunkReader`]'s typed
/// accessors. `benches/decode.rs` mirrors this exact pipeline for its
/// baselines — keep the two in sync.
pub(crate) fn unpack<T: DeserializeOwned>(data: &[u8]) -> Result<T, Error> {
    let decompressed = zstd::decode_all(data).map_err(|e| Error::Zstd(e.to_string()))?;
    let (val, _len) =
        bincode::serde::decode_from_slice(&decompressed, bincode::config::standard())?;
    Ok(val)
}

/// The FST of a packed [`PrefixMap`](crate::PrefixMap) payload. The
/// payload serializes the FST bytes first (a bincode length, then the
/// bytes) and the values after them, so decompression streams only up
/// to the FST's end: listing a dictionary's keys never decompresses its
/// position bitmaps.
fn unpack_fst(data: &[u8]) -> Result<fst::Map<Vec<u8>>, Error> {
    use std::io::Read;
    let zstd_err = |e: std::io::Error| Error::Zstd(e.to_string());
    let mut decoder = zstd::stream::read::Decoder::with_buffer(data).map_err(zstd_err)?;
    let len: u64 = bincode::decode_from_std_read(&mut decoder, bincode::config::standard())?;
    // `take` bounds the read by the stream, not by a length a corrupt
    // payload could inflate.
    let mut fst_bytes = Vec::new();
    decoder
        .take(len)
        .read_to_end(&mut fst_bytes)
        .map_err(zstd_err)?;
    if fst_bytes.len() as u64 != len {
        return Err(Error::CorruptIndex(
            "dictionary FST shorter than its declared length".into(),
        ));
    }
    fst::Map::new(fst_bytes).map_err(|e| Error::CorruptIndex(format!("dictionary FST: {e}")))
}

/// Zero-copy reader over a memory-mapped (or in-memory) SFST file.
///
/// `open` parses only the header and TOC. Typed accessors decode their
/// chunks on demand. The [`Metadata`] chunk (histogram, id ranges,
/// schema tree, per-row column manifest) is cached after first access
/// so the bucketing of secondary chunks doesn't repeatedly decompress
/// META.
pub struct ChunkReader<'a> {
    data: &'a [u8],
    container: Container<'a>,
    /// Lazily-decoded META payload. Populated on first call to any
    /// method that needs it (e.g. `metadata`, `fields`, `num_mid`,
    /// `num_high`).
    metadata: OnceCell<Metadata>,
    /// Flat [`FieldTable`] **derived** from the META schema tree
    /// (`metadata().tree`), cached on first access. The on-disk descriptor is
    /// the tree; the tier machinery and legacy consumers read this derived
    /// view. Same lazy-decode rationale as `metadata`.
    fields: OnceCell<FieldTable>,
}

// The accessor surface is intentionally wider than what the lib alone calls:
// it serves the `test-util` consumers (fixtures, the `inspect` example, the
// decode bench) and the internal format tests, so a feature-off lib build
// sees unused methods.
#[cfg_attr(not(feature = "test-util"), allow(dead_code))]
impl<'a> ChunkReader<'a> {
    /// Open an SFST file from a byte slice (typically an mmap).
    ///
    /// Header, magic, version and TOC validation — including the
    /// num_chunks sanity bound — happen in the shared
    /// [`chunk_file::container`] helper; chunk payloads are
    /// crc32-verified lazily on access.
    pub fn open(data: &'a [u8]) -> Result<Self, Error> {
        let container = Container::open(data, MAGIC, VERSION)?;
        Ok(Self {
            data,
            container,
            metadata: OnceCell::new(),
            fields: OnceCell::new(),
        })
    }

    // ── SUMR ─────────────────────────────────────────────────────────

    /// Decompress and deserialize the summary chunk.
    pub fn summary(&self) -> Result<Summary, Error> {
        unpack(self.summary_raw()?)
    }

    /// Raw compressed bytes of the summary chunk.
    pub fn summary_raw(&self) -> Result<&'a [u8], Error> {
        self.chunk_raw_by_id(CHUNK_SUMMARY)
    }

    /// Whether a summary chunk is present.
    pub fn has_summary(&self) -> bool {
        self.container.has_chunk(CHUNK_SUMMARY)
    }

    // ── META ─────────────────────────────────────────────────────────

    /// Index metadata (histogram + id ranges + schema tree + the
    /// per-row columns manifest). Decoded on first access; cached for
    /// the lifetime of this `ChunkReader`.
    pub fn metadata(&self) -> Result<&Metadata, Error> {
        if let Some(m) = self.metadata.get() {
            return Ok(m);
        }
        let decoded = unpack::<Metadata>(self.metadata_raw()?)?;
        // Validate the decoded schema tree at the trust boundary: a malformed
        // tree (bad root, out-of-range or non-decreasing parent) must surface
        // as CorruptIndex so the query layer skips the file, not panic/hang the
        // unchecked path/steps walk that derives the field table.
        decoded.tree.validate()?;
        Ok(self.metadata.get_or_init(|| decoded))
    }

    /// Raw compressed bytes of the metadata chunk.
    pub fn metadata_raw(&self) -> Result<&'a [u8], Error> {
        self.chunk_raw_by_id(CHUNK_META)
    }

    /// Whether a metadata chunk is present.
    pub fn has_metadata(&self) -> bool {
        self.container.has_chunk(CHUNK_META)
    }

    /// The typed schema tree (META `tree`) — the on-disk field descriptor.
    pub fn tree(&self) -> Result<&SchemaTree, Error> {
        Ok(&self.metadata()?.tree)
    }

    /// Field table — the flat view **derived** from the schema tree
    /// (`metadata().tree`), cached on first access. Ordered low → mid → high
    /// then by name.
    pub fn fields(&self) -> Result<&FieldTable, Error> {
        if let Some(f) = self.fields.get() {
            return Ok(f);
        }
        let derived = self.metadata()?.tree.derive_field_table();
        Ok(self.fields.get_or_init(|| derived))
    }

    /// Number of mid-cardinality fields (one secondary chunk per mid
    /// field, at tier-relative chunk indices `0..num_mid`).
    pub fn num_mid(&self) -> Result<u16, Error> {
        let count = self
            .fields()?
            .iter()
            .filter(|f| f.tier == FieldTier::Mid)
            .count();
        Ok(u16::try_from(count).expect("mid-card field count exceeds u16::MAX"))
    }

    /// Number of high-cardinality fields (one secondary chunk per high
    /// field, at tier-relative chunk indices `0..num_high` — each tier
    /// has its own index space, not one shared offset).
    pub fn num_high(&self) -> Result<u16, Error> {
        let count = self
            .fields()?
            .iter()
            .filter(|f| f.tier == FieldTier::High)
            .count();
        Ok(u16::try_from(count).expect("high-card field count exceeds u16::MAX"))
    }

    /// Byte span `(offset, len)` of the **cold suffix** — everything after
    /// the hot prefix (`SUMR`/`META`/`TIMS`/`PRIM`): the optional per-row
    /// column chunks (`OBTS`/`TRCE`/`SPAN`/`FLAG`/`DRAC`/`PSPN`/`DURN`/
    /// `PVAL`/`PSTK`, when present), the optional trace signal chunks
    /// (`TIDX`/`TBLM`/`EVNB`/`LNKB`/`TRSU`/`TRSS`), the optional profile
    /// stack dictionary (`PDIC`), the mid/high field chunks, and the stream
    /// batches.
    ///
    /// Offsets are relative to the start of the slice, so the span is
    /// usable directly with an mmap's `advise_range`. In the canonical
    /// layout PRIM is the last hot-prefix chunk and the chunk bodies run to
    /// EOF, so the span is `[end of PRIM's span (crc32 trailer included),
    /// end of file)`. Resolved from the TOC alone — no payload byte is
    /// read or verified, so computing the boundary never faults pages in
    /// or pays a CRC pass over PRIM. Returns `None` when the primary
    /// chunk is absent, or when nothing follows it. The span is **not**
    /// page-aligned — a caller advising the kernel should align it inward
    /// to avoid touching the primary's edge page.
    pub fn cold_region(&self) -> Option<(usize, usize)> {
        let meta = self.container.chunk_meta(CHUNK_PRIMARY)?;
        let start = (meta.offset + meta.size) as usize;
        let end = self.data.len();
        if end > start {
            Some((start, end - start))
        } else {
            None
        }
    }

    // ── PRIM ─────────────────────────────────────────────────────────

    /// Decompress and deserialize the primary FST. Crate-internal:
    /// [`IndexReader`](crate::IndexReader)::open is the only non-test
    /// caller, and it caches the decode.
    pub(crate) fn primary(&self) -> Result<PrefixMap<BitmapValue>, Error> {
        unpack(self.primary_raw()?)
    }

    /// The primary chunk's FST alone, without the position bitmaps
    /// that follow it in the payload (see [`unpack_fst`]).
    pub(crate) fn primary_fst(&self) -> Result<fst::Map<Vec<u8>>, Error> {
        unpack_fst(self.primary_raw()?)
    }

    /// Raw compressed bytes of the primary chunk.
    pub fn primary_raw(&self) -> Result<&'a [u8], Error> {
        self.chunk_raw_by_id(CHUNK_PRIMARY)
    }

    // ── Mid-card per-field FSTs ──────────────────────────────────────

    /// Decompress and deserialize a mid-card field FST by index.
    pub(crate) fn mid_field(&self, index: u16) -> Result<PrefixMap<BitmapValue>, Error> {
        unpack(self.mid_field_raw(index)?)
    }

    /// A mid-card field chunk's FST alone, without its position bitmaps
    /// (see [`unpack_fst`]).
    pub(crate) fn mid_field_fst(&self, index: u16) -> Result<fst::Map<Vec<u8>>, Error> {
        unpack_fst(self.mid_field_raw(index)?)
    }

    /// Raw compressed bytes of a mid-card field chunk (crc32-verified).
    pub fn mid_field_raw(&self, index: u16) -> Result<&'a [u8], Error> {
        self.container
            .chunk(mid_field_id(index))
            .map_err(|e| chunk_err(e, index))
    }

    // ── High-card per-field columnar chunks ──────────────────────────

    /// Decompress and deserialize a high-card field's sorted columnar
    /// data: parallel `keys` and `masks` vectors.
    ///
    /// `masks[j]` is a bitmask over the file's stream batches (see
    /// [`crate::num_stream_batches`]): bit `b` is set iff the value
    /// `keys[j]` appears in stream batch `b`. Callers walk the set
    /// bits to decide which [`stream_batch`](Self::stream_batch)
    /// chunks to decompress when materialising matching log positions.
    pub(crate) fn high_field(&self, index: u16) -> Result<HighField, Error> {
        let mut high: HighField = unpack(self.high_field_raw(index)?)?;
        // `offsets` is `#[serde(skip)]`, so it deserializes empty — derive it
        // from the decoded `key_lens` before the chunk is used. A length
        // mismatch is corruption the CRC cannot catch alone.
        if !high.rebuild_offsets() {
            return Err(Error::CorruptIndex(
                "high-card field chunk key lengths disagree with its key blob".into(),
            ));
        }
        Ok(high)
    }

    /// Raw compressed bytes of a high-card field chunk (crc32-verified).
    pub fn high_field_raw(&self, index: u16) -> Result<&'a [u8], Error> {
        self.container
            .chunk(high_field_id(index))
            .map_err(|e| chunk_err(e, index))
    }

    // ── Per-log timestamps ───────────────────────────────────────────

    /// Decompress and deserialize the per-log timestamps chunk.
    ///
    /// Returns a `Vec<i64>` of nanosecond timestamps in chronological
    /// order, parallel-indexed to the concatenation of every
    /// [`stream_batch`](Self::stream_batch) chunk: `timestamps[i]` is
    /// the timestamp of the log whose attribute list lives at global
    /// position `i` in the concatenated stream.
    pub fn timestamps(&self) -> Result<Vec<i64>, Error> {
        unpack(self.timestamps_raw()?)
    }

    /// Raw compressed bytes of the timestamps chunk.
    pub fn timestamps_raw(&self) -> Result<&'a [u8], Error> {
        self.chunk_raw_by_id(CHUNK_TIMS)
    }

    // ── Per-row columns (OBTS/TRCE/SPAN/FLAG/DRAC/PSPN/DURN/PVAL/PSTK) ──
    //
    // Each column is its own chunk, so a reader decodes only the one it needs.
    // All are chronological, parallel to `timestamps` and the stream batches:
    // entry `i` is global row `i`. Presence + type are recorded in the META
    // `ColumnsTable` (the authoritative manifest), not by probing for chunks.

    /// The per-row columns manifest (META `columns`): which columns this file
    /// carries and their types. Empty when none. Served from the cached
    /// META decode — no chunk work once `metadata` has run once.
    pub fn columns_table(&self) -> Result<&ColumnsTable, Error> {
        Ok(&self.metadata()?.columns)
    }

    /// Whether this file carries any per-row columns, per the `ColumnsTable`.
    pub fn has_per_row_columns(&self) -> Result<bool, Error> {
        Ok(!self.metadata()?.columns.is_empty())
    }

    /// Confirm the named column is declared with the expected type before its
    /// chunk is decoded — the manifest is authoritative, so a missing or
    /// mistyped entry is an [`Error::ColumnMismatch`] rather than a chunk probe.
    fn require_column(&self, name: &str, expected: ColumnType) -> Result<(), Error> {
        match self.metadata()?.columns.get(name) {
            Some(ty) if ty == expected => Ok(()),
            Some(ty) => Err(Error::ColumnMismatch(format!(
                "column {name:?} has type {ty:?}, expected {expected:?}"
            ))),
            None => Err(Error::ColumnMismatch(format!(
                "column {name:?} not present"
            ))),
        }
    }

    /// The file's row count (`SUMR.record_count`), used to check that each per-row
    /// column has exactly one value per row and to bound the trace-signal
    /// validations. Not cached — every call re-decodes the `SUMR` chunk.
    fn record_count(&self) -> Result<usize, Error> {
        Ok(self.summary()?.record_count as usize)
    }

    /// Reject a column whose decoded row count disagrees with `SUMR.record_count`
    /// — a malformed (but CRC-valid) chunk that would misalign rows.
    fn check_rows(&self, name: &str, got: usize) -> Result<(), Error> {
        let want = self.record_count()?;
        if got != want {
            return Err(Error::ColumnMismatch(format!(
                "column {name:?} has {got} rows, expected {want}"
            )));
        }
        Ok(())
    }

    /// Decode the per-row observed-timestamps column (`OBTS`). Errors with
    /// [`Error::ColumnMismatch`] if the file does not declare it or its row count
    /// disagrees with the record count.
    pub fn observed_timestamps(&self) -> Result<ObservedTimestamps, Error> {
        self.require_column(ObservedTimestamps::NAME, ObservedTimestamps::COLUMN_TYPE)?;
        let col = ObservedTimestamps(unpack(self.chunk_raw_by_id(CHUNK_OBSERVED_TS)?)?);
        self.check_rows(ObservedTimestamps::NAME, col.len())?;
        Ok(col)
    }

    /// Decode the per-row trace-ids column (`TRCE`), a fixed-stride 16-byte arena.
    pub fn trace_ids(&self) -> Result<TraceIds, Error> {
        self.require_column(TraceIds::NAME, TraceIds::COLUMN_TYPE)?;
        let col: TraceIds = unpack(self.chunk_raw_by_id(CHUNK_TRACE_IDS)?)?;
        if !col.well_formed() {
            return Err(Error::ColumnMismatch(
                "trace_id arena is not a whole number of ids".into(),
            ));
        }
        self.check_rows(TraceIds::NAME, col.len())?;
        Ok(col)
    }

    /// Decode the per-row span-ids column (`SPAN`), a fixed-stride 8-byte arena.
    pub fn span_ids(&self) -> Result<SpanIds, Error> {
        self.require_column(SpanIds::NAME, SpanIds::COLUMN_TYPE)?;
        let col: SpanIds = unpack(self.chunk_raw_by_id(CHUNK_SPAN_IDS)?)?;
        if !col.well_formed() {
            return Err(Error::ColumnMismatch(
                "span_id arena is not a whole number of ids".into(),
            ));
        }
        self.check_rows(SpanIds::NAME, col.len())?;
        Ok(col)
    }

    /// Decode the per-row flags column (`FLAG`).
    pub fn flags(&self) -> Result<Flags, Error> {
        self.require_column(Flags::NAME, Flags::COLUMN_TYPE)?;
        let col = Flags(unpack(self.chunk_raw_by_id(CHUNK_FLAGS)?)?);
        self.check_rows(Flags::NAME, col.len())?;
        Ok(col)
    }

    /// Decode the per-row dropped-attributes-count column (`DRAC`).
    pub fn dropped_attribute_counts(&self) -> Result<DroppedAttributeCounts, Error> {
        self.require_column(
            DroppedAttributeCounts::NAME,
            DroppedAttributeCounts::COLUMN_TYPE,
        )?;
        let col = DroppedAttributeCounts(unpack(self.chunk_raw_by_id(CHUNK_DROPPED_ATTRS)?)?);
        self.check_rows(DroppedAttributeCounts::NAME, col.len())?;
        Ok(col)
    }

    /// Decode the per-row parent-span-ids column (`PSPN`), a fixed-stride 8-byte arena.
    pub fn parent_span_ids(&self) -> Result<ParentSpanIds, Error> {
        self.require_column(ParentSpanIds::NAME, ParentSpanIds::COLUMN_TYPE)?;
        let col: ParentSpanIds = unpack(self.chunk_raw_by_id(CHUNK_PARENT_SPAN_IDS)?)?;
        if !col.well_formed() {
            return Err(Error::ColumnMismatch(
                "parent_span_id arena is not a whole number of ids".into(),
            ));
        }
        self.check_rows(ParentSpanIds::NAME, col.len())?;
        Ok(col)
    }

    /// Decode the per-row span-duration column (`DURN`).
    pub fn durations(&self) -> Result<Durations, Error> {
        self.require_column(Durations::NAME, Durations::COLUMN_TYPE)?;
        let col = Durations(unpack(self.chunk_raw_by_id(CHUNK_DURATION)?)?);
        self.check_rows(Durations::NAME, col.len())?;
        Ok(col)
    }

    /// Decode the per-row profile sample-value column (`PVAL`).
    pub fn values(&self) -> Result<Values, Error> {
        self.require_column(Values::NAME, Values::COLUMN_TYPE)?;
        let col = Values(unpack(self.chunk_raw_by_id(CHUNK_VALUES)?)?);
        self.check_rows(Values::NAME, col.len())?;
        Ok(col)
    }

    /// Decode the per-row profile stack-ids column (`PSTK`), a fixed-stride 8-byte arena.
    pub fn stack_ids(&self) -> Result<StackIds, Error> {
        self.require_column(StackIds::NAME, StackIds::COLUMN_TYPE)?;
        let col: StackIds = unpack(self.chunk_raw_by_id(CHUNK_STACK_IDS)?)?;
        if !col.well_formed() {
            return Err(Error::ColumnMismatch(
                "stack_id arena is not a whole number of ids".into(),
            ));
        }
        self.check_rows(StackIds::NAME, col.len())?;
        Ok(col)
    }

    // ── TIDX (trace_id index) ────────────────────────────────────────

    /// Whether this file carries the optional `trace_id` index (`TIDX`).
    pub fn has_trace_id_index(&self) -> bool {
        self.container.has_chunk(CHUNK_TRACE_INDEX)
    }

    /// Decode and validate the `trace_id` index (`TIDX`). Errors with
    /// [`Error::CorruptIndex`] if the decoded fanout/permutation is structurally
    /// inconsistent or references a row beyond `SUMR.record_count`; a file
    /// without the chunk surfaces the container's not-found error (the
    /// `From` mapping lands it on [`Error::Toc`]).
    ///
    /// Validation is **panic-safety only** — it does NOT re-verify that
    /// `sort_perm` is actually sorted by `trace_id` (a trusted-producer
    /// invariant enforced at write time; see `TraceIdIndex::validate`). A
    /// CRC-valid file from a non-conforming producer would yield wrong lookup
    /// results, never a panic.
    pub fn trace_id_index(&self) -> Result<TraceIdIndex, Error> {
        // The index resolves positions against the `TRCE` column, so the column
        // must be present — the writer guarantees TIDX ⟹ trace_id at write
        // time; this is the symmetric read-side guard for a file produced
        // out-of-band.
        self.require_column(TraceIds::NAME, TraceIds::COLUMN_TYPE)?;
        let index: TraceIdIndex = unpack(self.chunk_raw_by_id(CHUNK_TRACE_INDEX)?)?;
        index.validate(self.record_count()?)?;
        Ok(index)
    }

    // ── TBLM (trace-id bloom) ────────────────────────────────────────

    /// Whether this file carries the optional per-file trace-id bloom (`TBLM`).
    pub fn has_trace_id_bloom(&self) -> bool {
        self.container.has_chunk(crate::CHUNK_TRACE_BLOOM)
    }

    /// Decode and validate the trace-id bloom (`TBLM`). Same trust-boundary
    /// contract as [`trace_id_index`](Self::trace_id_index); callers gate on
    /// [`has_trace_id_bloom`](Self::has_trace_id_bloom).
    pub fn trace_id_bloom(&self) -> Result<crate::TraceIdBloom, Error> {
        // Guard the full dependency chain TBLM ⟹ TIDX ⟹ TRCE — the writer
        // guarantees it at write time; this is the read-side check for
        // files produced out-of-band. Without it, a definite bloom miss on
        // such a file would silently answer "trace absent" instead of
        // surfacing the corruption.
        if !self.has_trace_id_index() {
            return Err(Error::CorruptIndex(
                "trace_id bloom without the trace_id index it derives from".into(),
            ));
        }
        self.require_column(TraceIds::NAME, TraceIds::COLUMN_TYPE)?;
        let bloom: crate::TraceIdBloom = unpack(self.chunk_raw_by_id(crate::CHUNK_TRACE_BLOOM)?)?;
        bloom.validate(self.record_count()?)?;
        Ok(bloom)
    }

    // ── EVNB / LNKB (span event / link structures) ───────────────────

    /// Whether this file carries the optional span event structure (`EVNB`).
    pub fn has_event_index(&self) -> bool {
        self.container.has_chunk(crate::CHUNK_EVENTS)
    }

    /// Whether this file carries the optional span link structure (`LNKB`).
    pub fn has_link_index(&self) -> bool {
        self.container.has_chunk(crate::CHUNK_LINKS)
    }

    /// Decode and validate the span event structure (`EVNB`). Same trust-boundary
    /// contract as [`trace_id_index`](Self::trace_id_index): panic-safety-only
    /// validation (skeleton consistency + token refs in range); callers gate on
    /// [`has_event_index`](Self::has_event_index).
    pub fn event_index(&self) -> Result<crate::EventIndex, Error> {
        let index: crate::EventIndex = unpack(self.chunk_raw_by_id(crate::CHUNK_EVENTS)?)?;
        let kv_total = self.metadata()?.id_ranges.high_end.0;
        index.validate(self.record_count()?, kv_total)?;
        Ok(index)
    }

    /// Whether the file carries the optional per-file trace rollup (`TRSU`).
    pub fn has_trace_rollup(&self) -> bool {
        self.container.has_chunk(crate::CHUNK_TRACE_ROLLUP)
    }

    /// Decode and validate the per-file trace rollup (`TRSU`): every
    /// struct-of-arrays field must be index-parallel (the corrupt-file
    /// guard — a length mismatch is a decode error, not a panic later).
    pub fn trace_rollup(&self) -> Result<crate::TraceRollup, Error> {
        // The rollup summarizes the `TRCE` column — the writer guarantees
        // TRSU ⟹ trace_id at write time; this is the read-side guard for
        // files produced out-of-band, same as TIDX and TBLM (without it a
        // missing rollup row would answer "trace absent" instead of
        // surfacing it).
        self.require_column(TraceIds::NAME, TraceIds::COLUMN_TYPE)?;
        let rollup: crate::TraceRollup = unpack(self.chunk_raw_by_id(crate::CHUNK_TRACE_ROLLUP)?)?;
        // Structural validation lives on the type (unit-tested there):
        // index-parallelism, ref ranges, flags, strictly increasing ids.
        rollup.validate(self.metadata()?.id_ranges.high_end.0)?;
        Ok(rollup)
    }

    /// Whether the file carries the optional per-row rollup stats (`TRSS`).
    pub fn has_trace_rollup_stats(&self) -> bool {
        self.container.has_chunk(crate::CHUNK_TRACE_ROLLUP_STATS)
    }

    /// Decode the per-row rollup stats (`TRSS`) and validate them against
    /// the file's decoded `rollup` (`trace_rollup`).
    pub fn trace_rollup_stats(
        &self,
        rollup: &crate::TraceRollup,
    ) -> Result<crate::TraceRollupStats, Error> {
        let stats: crate::TraceRollupStats =
            unpack(self.chunk_raw_by_id(crate::CHUNK_TRACE_ROLLUP_STATS)?)?;
        stats.validate(rollup, self.metadata()?.id_ranges.high_end.0)?;
        Ok(stats)
    }

    /// Decode and validate the span link structure (`LNKB`). See
    /// [`event_index`](Self::event_index).
    pub fn link_index(&self) -> Result<crate::LinkIndex, Error> {
        let index: crate::LinkIndex = unpack(self.chunk_raw_by_id(crate::CHUNK_LINKS)?)?;
        let kv_total = self.metadata()?.id_ranges.high_end.0;
        index.validate(self.record_count()?, kv_total)?;
        Ok(index)
    }

    // ── PDIC (stack dictionary) ──────────────────────────────────────

    /// Whether this file carries the optional per-file stack dictionary (`PDIC`).
    pub fn has_stack_dictionary(&self) -> bool {
        self.container.has_chunk(CHUNK_STACK_DICTIONARY)
    }

    /// Whether this file carries the source files of the stack dictionary's
    /// frames (`PSRC`); a file written before they were stored does not.
    pub fn has_frame_sources(&self) -> bool {
        self.container.has_chunk(CHUNK_FRAME_SOURCES)
    }

    /// Decode and validate the stack dictionary (`PDIC`), with its frames'
    /// source files when the file carries them (`PSRC`). Errors with
    /// [`Error::CorruptIndex`] if the decoded dictionary is structurally
    /// inconsistent (see [`StackDictionary::well_formed`]); callers gate on
    /// [`has_stack_dictionary`](Self::has_stack_dictionary).
    ///
    /// Validation covers the dictionary alone — it does NOT check that every
    /// id in the `PSTK` column has an entry (a trusted-producer invariant); a
    /// row whose id is missing resolves to no frames, never a panic.
    pub fn stack_dictionary(&self) -> Result<StackDictionary, Error> {
        // The dictionary resolves the `PSTK` column's ids — the writer
        // guarantees PDIC ⟹ stack_id at write time; this is the read-side
        // guard for files produced out-of-band.
        self.require_column(StackIds::NAME, StackIds::COLUMN_TYPE)?;
        let mut dictionary: StackDictionary =
            unpack(self.chunk_raw_by_id(CHUNK_STACK_DICTIONARY)?)?;
        // The frames' source files, where the file stores them (`PSRC`); a
        // file written before them has none, and its frames have no file.
        if self.has_frame_sources() {
            dictionary.set_sources(unpack(self.chunk_raw_by_id(CHUNK_FRAME_SOURCES)?)?);
        }
        if !dictionary.well_formed() {
            return Err(Error::CorruptIndex(
                "stack dictionary is structurally inconsistent".into(),
            ));
        }
        Ok(dictionary)
    }

    // ── Stream-batch chunks ──────────────────────────────────────────

    /// Decompress and deserialize one stream-batch chunk by index.
    ///
    /// `index` must be in `0..num_stream_batches(summary.record_count)`
    /// (see [`crate::num_stream_batches`]). The returned [`StreamBatch`]
    /// holds the attribute lists for the logs in that batch, in
    /// chronological order; concatenating all batches in order yields the
    /// full chronological log stream.
    pub fn stream_batch(&self, index: u8) -> Result<StreamBatch, Error> {
        let mut batch: StreamBatch = unpack(self.stream_batch_raw(index)?)?;
        // `row_offsets` is `#[serde(skip)]`, so it deserializes empty —
        // derive it from the decoded `row_lens` before the batch is used.
        // A length mismatch is corruption the CRC cannot catch alone.
        if !batch.rebuild_offsets() {
            return Err(Error::CorruptIndex(
                "stream batch row lengths disagree with its kv bytes".into(),
            ));
        }
        Ok(batch)
    }

    /// Raw compressed bytes of one stream-batch chunk (crc32-verified).
    pub fn stream_batch_raw(&self, index: u8) -> Result<&'a [u8], Error> {
        if index >= MAX_STREAM_BATCHES {
            return Err(Error::ChunkNotFound(index as u16));
        }
        self.container
            .chunk(stream_batch_id(index))
            .map_err(|e| chunk_err(e, index as u16))
    }

    /// Number of stream-batch chunks in this file, derived from
    /// `summary.record_count` via [`crate::num_stream_batches`].
    ///
    /// Reads the `SUMR` chunk; callers that already hold a [`Summary`]
    /// should call [`crate::num_stream_batches`] directly.
    pub fn num_stream_batches(&self) -> Result<u8, Error> {
        Ok(num_stream_batches(self.summary()?.record_count))
    }

    /// Resolve a chunk's payload through the shared container, letting
    /// container errors convert with `From`. The crc32 check itself
    /// lives in `Container::chunk`, which the index-addressed accessors
    /// call directly — every read path stays verified.
    fn chunk_raw_by_id(&self, id: chunk_file::ChunkId) -> Result<&'a [u8], Error> {
        self.container.chunk(id).map_err(Error::from)
    }
}

/// Map a container error for an index-addressed chunk (mid/high field,
/// stream batch): a TOC miss keeps the historical
/// [`Error::ChunkNotFound`] shape with the caller's index; everything
/// else (CRC mismatch, malformed span) converts via `From`.
fn chunk_err(e: container::Error, index: u16) -> Error {
    match e {
        container::Error::ChunkNotFound { .. } => Error::ChunkNotFound(index),
        other => other.into(),
    }
}

#[cfg(test)]
mod tests;
