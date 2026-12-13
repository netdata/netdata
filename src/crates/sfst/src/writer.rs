//! SFST format writer.
//!
//! [`ChunkWriter`] is **the** writer for the format: it owns the
//! container magic, version, chunk ids, the canonical hot-prefix chunk
//! order, and the payload encoding (bincode + zstd at the level the
//! format pairs with each chunk kind), so producers hand it typed
//! payloads and can neither misorder nor underfill a file.
//!
//! Production plumbing: the only driver is Phase 2 in
//! `index_writer.rs`; the `lib.rs`
//! re-export is `test-util`-gated for test fixtures and raw-format
//! introspection. The read-side counterpart is `reader.rs`
//! (`ChunkReader`), and the container framing underneath is chunk-file's
//! `StreamingWriter`.

use std::io::{Seek, Write};

use crate::PrefixMap;
use chunk_file::container::StreamingWriter;
use serde::Serialize;

use crate::{
    ALL_COLUMNS, BitmapValue, CHUNK_DROPPED_ATTRS, CHUNK_DURATION, CHUNK_EVENTS, CHUNK_FLAGS,
    CHUNK_FRAME_SOURCES, CHUNK_LINKS, CHUNK_META, CHUNK_OBSERVED_TS, CHUNK_PARENT_SPAN_IDS,
    CHUNK_PRIMARY, CHUNK_SPAN_IDS, CHUNK_STACK_DICTIONARY, CHUNK_STACK_IDS, CHUNK_SUMMARY,
    CHUNK_TIMS, CHUNK_TRACE_BLOOM, CHUNK_TRACE_IDS, CHUNK_TRACE_INDEX, CHUNK_TRACE_ROLLUP,
    CHUNK_TRACE_ROLLUP_STATS, CHUNK_VALUES, ColumnSpec, ColumnsTable, DroppedAttributeCounts,
    Durations, Error, Flags, HighField, MAGIC, MAX_STREAM_BATCHES, Metadata, ObservedTimestamps,
    ParentSpanIds, SpanIds, StackDictionary, StackIds, StreamBatch, Summary, TraceIdIndex,
    TraceIds, VERSION, Values, ZSTD_LEVEL_DEFAULT, ZSTD_LEVEL_FST, high_field_id, mid_field_id,
    stream_batch_id,
};

/// Serialize a value with bincode, then compress with zstd at
/// `zstd_level`. Errors: [`Error::BincodeEncode`] if bincode rejects
/// the value, [`Error::Zstd`] if the compressor fails. The `?Sized`
/// bound lets callers pass slice references directly (e.g.
/// `pack(timestamps, ..)` where `timestamps: &[i64]`) without
/// materialising an owned `Vec`.
pub(crate) fn pack<T: Serialize + ?Sized>(value: &T, zstd_level: i32) -> Result<Vec<u8>, Error> {
    let serialized = bincode::serde::encode_to_vec(value, bincode::config::standard())?;
    zstd::encode_all(&serialized[..], zstd_level).map_err(|e| Error::Zstd(e.to_string()))
}

/// Write a minimal, content-light SFST containing only the `SUMR` summary chunk.
///
/// [`ChunkWriter`] cannot express this shape — a file always carries at
/// least one stream batch — so this writes the format's floor (the
/// smallest valid SFST a reader must accept) directly through the
/// container's `StreamingWriter`. Test-only: summary-only files stay
/// valid on the read side (registry recovery reads just the summary),
/// and the reader/writer boundary tests pin that.
#[cfg(test)]
pub fn write_summary_only<W: Write + Seek>(sink: W, summary: &Summary) -> Result<W, Error> {
    let mut inner = StreamingWriter::new(sink, *MAGIC, VERSION, 1)?;
    inner.write_chunk(CHUNK_SUMMARY, &pack(summary, ZSTD_LEVEL_DEFAULT)?)?;
    Ok(inner.finish()?)
}

/// Which optional per-row column chunks a file carries. Each column is
/// **independently** optional (a file may have any subset, or none) — there is
/// no "all-or-none" rule. The writer reserves one cold-region chunk per present
/// column and the META `ColumnsTable` must list exactly these.
#[derive(Debug, Clone, Copy, Default, PartialEq, Eq)]
pub struct ColumnsPresent {
    pub observed_ts: bool,
    pub trace_id: bool,
    pub span_id: bool,
    pub flags: bool,
    pub dropped_attributes_count: bool,
    /// Span `parent_span_id` (traces signal) — see [`ParentSpanIds`].
    pub parent_span_id: bool,
    /// Span `duration` (traces signal) — see [`Durations`].
    pub duration: bool,
    /// Profile sample `value` (profiles signal) — see [`Values`].
    pub value: bool,
    /// Profile sample `stack_id` (profiles signal) — see [`StackIds`].
    pub stack_id: bool,
}

impl ColumnsPresent {
    /// Whether the column described by `spec` is present — the `ALL_COLUMNS`
    /// ordinal → named-field match every spec-driven site asks through
    /// (`present()`, the manifest-vs-counts check, and the test pinning it
    /// against `ALL_COLUMNS`). The per-column write methods pair the same
    /// ordinals with the same fields, so the two must stay in sync.
    pub fn has(self, spec: &ColumnSpec) -> bool {
        match spec.ordinal {
            0 => self.observed_ts,
            1 => self.trace_id,
            2 => self.span_id,
            3 => self.flags,
            4 => self.dropped_attributes_count,
            5 => self.parent_span_id,
            6 => self.duration,
            7 => self.value,
            8 => self.stack_id,
            _ => false,
        }
    }

    /// The present columns, in canonical (ordinal) order — the manifest order.
    pub fn present(self) -> impl Iterator<Item = &'static ColumnSpec> {
        ALL_COLUMNS.iter().filter(move |s| self.has(s))
    }

    /// Number of present columns.
    pub fn count(self) -> u32 {
        self.present().count() as u32
    }

    /// Whether any per-row column is present.
    pub fn any(self) -> bool {
        self.count() > 0
    }
}

/// The chunk counts an SFST file carries beyond its always-present chunks
/// (SUMR, META, TIMS, PRIM): the optional per-row columns (cold region, after
/// PRIM) plus the mid/high field and stream-batch sections. Declared up front
/// because the writer reserves the TOC before the first chunk is written.
#[derive(Debug, Clone, Copy)]
pub struct ChunkCounts {
    /// Which per-row column chunks the file carries (independently optional).
    pub columns: ColumnsPresent,
    /// Whether the file carries the optional `trace_id` index (`TIDX`),
    /// after the per-row columns. Built from the `TRCE` column, so a file
    /// that sets this must also carry the `trace_id` column.
    pub trace_id_index: bool,
    /// Whether the file carries the optional per-file trace-id bloom
    /// (`TBLM`), after the trace_id index.
    pub trace_id_bloom: bool,
    /// Whether the file carries the optional span event structure (`EVNB`),
    /// after the trace-id bloom.
    pub event_index: bool,
    /// Whether the file carries the optional span link structure (`LNKB`),
    /// after the event structure.
    pub link_index: bool,
    /// Whether the file carries the optional per-file trace rollup (`TRSU`),
    /// after the span structures. Row-derived from the `TRCE` column's
    /// data, so a file that sets this must also carry the trace_id column.
    pub trace_rollup: bool,
    /// Whether the file carries the optional per-row rollup stats
    /// (`TRSS`), right after the rollup it is index-parallel to; requires
    /// `trace_rollup`.
    pub trace_rollup_stats: bool,
    /// Whether the file carries the optional per-file stack dictionary
    /// (`PDIC`), after the trace chunks. Resolves the `PSTK` column's ids,
    /// so a file that sets this must also carry the stack_id column.
    pub stack_dictionary: bool,
    /// Whether the file carries the optional source files of the stack
    /// dictionary's frames (`PSRC`), right after the dictionary they are
    /// parallel to; requires `stack_dictionary`.
    pub frame_sources: bool,
    /// Mid-cardinality per-field FST chunks (`MF{i}`).
    pub mid_fields: u16,
    /// High-cardinality per-field sorted-list chunks (`HF{i}`).
    pub high_fields: u16,
    /// Stream-batch chunks (`SB0{i}`), `1..=`[`MAX_STREAM_BATCHES`].
    pub stream_batches: u8,
}

/// Where the writer is in the canonical chunk order. The four prefix
/// chunks each have their own step; the optional cold-region sections
/// each have their own step and are skipped when undeclared; the
/// counted sections share `Stage::Secondary` and are ordered by the
/// per-section counters.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
enum Stage {
    Summary,
    Metadata,
    Timestamps,
    Primary,
    /// The cold-region per-row column chunks, after PRIM. Present columns
    /// are written here in any order; skipped when none are declared.
    Columns,
    TraceIndex,
    TraceBloom,
    EventIndex,
    LinkIndex,
    TraceRollup,
    TraceRollupStats,
    StackDictionary,
    FrameSources,
    Secondary,
}

impl Stage {
    fn expects(self) -> &'static str {
        match self {
            Stage::Summary => "summary",
            Stage::Metadata => "metadata",
            Stage::Timestamps => "timestamps",
            Stage::Primary => "primary",
            Stage::Columns => "a declared per-row column chunk",
            Stage::TraceIndex => "the declared trace_id index chunk",
            Stage::TraceBloom => "the declared trace_id bloom chunk",
            Stage::EventIndex => "the declared span event structure chunk",
            Stage::LinkIndex => "the declared span link structure chunk",
            Stage::TraceRollup => "the declared trace rollup chunk",
            Stage::TraceRollupStats => "the declared trace rollup stats chunk",
            Stage::StackDictionary => "the declared stack dictionary chunk",
            Stage::FrameSources => "the declared frame sources chunk",
            Stage::Secondary => "a mid-field, high-field, or stream-batch chunk",
        }
    }
}

/// Streams an SFST file to a sink, one typed payload at a time.
///
/// The writer enforces the format's canonical chunk order — SUMR →
/// META → TIMS → PRIM, then the declared optional cold-region sections
/// (per-row columns, `TIDX`/`TBLM`, `EVNB`/`LNKB`, `TRSU`/`TRSS`, `PDIC`),
/// then mid-card fields → high-card fields → stream batches — by accepting
/// chunks only through typed methods called in that order; a call out
/// of order, beyond a declared count, or before the previous section is
/// complete returns [`Error::WriterMisuse`], and
/// [`finish`](Self::finish) refuses an underfilled file. The
/// always-read chunks lead so they form a hot page-cache prefix ahead
/// of the touch-then-drop cold region (see
/// `IndexReader::cold_region`); SUMR stays first so a recovery-only
/// reader can stop after the summary.
///
/// Each payload is packed (bincode + zstd, at the level the format
/// pairs with its chunk kind) and written immediately, so peak memory
/// is one packed chunk. The TOC is reserved at [`new`](Self::new)
/// (hence the declared [`ChunkCounts`]) and patched at
/// [`finish`](Self::finish), which requires `Seek`.
pub struct ChunkWriter<W: Write + Seek> {
    inner: StreamingWriter<W>,
    counts: ChunkCounts,
    stage: Stage,
    /// Bitmask of per-row columns already written (one bit per column ordinal),
    /// used to reject duplicates and to detect when the column phase is complete.
    /// A `u16` caps the format at 16 per-row columns (9 used today, ordinals
    /// 0–8); a seventeenth needs a wider mask here.
    cols_written: u16,
    mids: u16,
    highs: u16,
    batches: u8,
}

impl<W: Write + Seek> ChunkWriter<W> {
    /// Start an SFST file on `sink`: writes the header and reserves the
    /// TOC for every chunk `counts` implies — the 4 prefix chunks plus
    /// one per declared column, optional section, field, and stream
    /// batch. The container starts at the sink's current position.
    ///
    /// Returns [`Error::InvalidStreamBatchCount`] unless
    /// `stream_batches` is in `1..=`[`MAX_STREAM_BATCHES`].
    pub fn new(sink: W, counts: ChunkCounts) -> Result<Self, Error> {
        if counts.stream_batches == 0 || counts.stream_batches > MAX_STREAM_BATCHES {
            return Err(Error::InvalidStreamBatchCount(counts.stream_batches));
        }
        // The trace_id index resolves positions by comparing against the `TRCE`
        // column, so it is meaningless without it. Reject the inconsistent
        // declaration up front rather than producing a file whose index can't be
        // used.
        if counts.trace_id_index && !counts.columns.trace_id {
            return Err(Error::WriterMisuse(
                "trace_id index declared without the trace_id column it indexes".into(),
            ));
        }
        // The bloom is derived from the index's sorted permutation at write
        // time, so a file cannot carry TBLM without TIDX.
        if counts.trace_id_bloom && !counts.trace_id_index {
            return Err(Error::WriterMisuse(
                "trace_id bloom declared without the trace_id index it derives from".into(),
            ));
        }
        // The rollup aggregates the trace_id column's rows, so it is
        // meaningless without it either.
        if counts.trace_rollup && !counts.columns.trace_id {
            return Err(Error::WriterMisuse(
                "trace rollup declared without the trace_id column it derives from".into(),
            ));
        }
        if counts.trace_rollup_stats && !counts.trace_rollup {
            return Err(Error::WriterMisuse(
                "trace rollup stats declared without the trace rollup they extend".into(),
            ));
        }
        // The dictionary resolves the stack_id column's ids, so it is
        // meaningless without it.
        if counts.stack_dictionary && !counts.columns.stack_id {
            return Err(Error::WriterMisuse(
                "stack dictionary declared without the stack_id column it resolves".into(),
            ));
        }
        if counts.frame_sources && !counts.stack_dictionary {
            return Err(Error::WriterMisuse(
                "frame sources declared without the stack dictionary they extend".into(),
            ));
        }
        // TOC size: the 4 prefix chunks, one chunk per declared optional
        // (per-row columns, TIDX/TBLM, EVNB/LNKB, TRSU/TRSS, PDIC/PSRC), and the
        // mid/high-field and stream-batch chunks.
        let num_chunks = 4u32
            + counts.columns.count()
            + u32::from(counts.trace_id_index)
            + u32::from(counts.trace_id_bloom)
            + u32::from(counts.event_index)
            + u32::from(counts.link_index)
            + u32::from(counts.trace_rollup)
            + u32::from(counts.trace_rollup_stats)
            + u32::from(counts.stack_dictionary)
            + u32::from(counts.frame_sources)
            + u32::from(counts.mid_fields)
            + u32::from(counts.high_fields)
            + u32::from(counts.stream_batches);
        let inner = StreamingWriter::new(sink, *MAGIC, VERSION, num_chunks)?;
        Ok(Self {
            inner,
            counts,
            stage: Stage::Summary,
            cols_written: 0,
            mids: 0,
            highs: 0,
            batches: 0,
        })
    }

    /// Shared enforcement for the four prefix chunks: reject an
    /// out-of-order call, write the chunk, advance the stage.
    fn prefix_chunk(
        &mut self,
        at: Stage,
        next: Stage,
        id: chunk_file::ChunkId,
        packed: &[u8],
    ) -> Result<(), Error> {
        if self.stage != at {
            return Err(Error::WriterMisuse(format!(
                "{} chunk out of order: the writer expects {} next",
                at.expects(),
                self.stage.expects(),
            )));
        }
        self.inner.write_chunk(id, packed)?;
        self.stage = next;
        Ok(())
    }

    /// Write the summary chunk. Always the first call.
    pub fn summary(&mut self, summary: &Summary) -> Result<(), Error> {
        let packed = pack(summary, ZSTD_LEVEL_DEFAULT)?;
        self.prefix_chunk(Stage::Summary, Stage::Metadata, CHUNK_SUMMARY, &packed)
    }

    /// Write the metadata chunk. Follows the summary.
    ///
    /// The per-row columns manifest ([`Metadata::columns`]) MUST list **exactly**
    /// the columns declared in [`ChunkCounts::columns`], each with its canonical
    /// type — no missing, extra, or mistyped entry. This keeps the META manifest and
    /// the actual per-row column chunks from disagreeing.
    pub fn metadata(&mut self, metadata: &Metadata) -> Result<(), Error> {
        if !self.columns_manifest_matches(&metadata.columns) {
            return Err(Error::WriterMisuse(format!(
                "per-row columns mismatch: ChunkCounts declares {} column(s) but \
                 Metadata.columns = {:?}",
                self.counts.columns.count(),
                metadata.columns.names().collect::<Vec<_>>(),
            )));
        }
        let packed = pack(metadata, ZSTD_LEVEL_DEFAULT)?;
        self.prefix_chunk(Stage::Metadata, Stage::Timestamps, CHUNK_META, &packed)
    }

    /// Whether `manifest` lists exactly the declared-present columns with their
    /// canonical types (and nothing else).
    fn columns_manifest_matches(&self, manifest: &ColumnsTable) -> bool {
        let c = self.counts.columns;
        manifest.len() == c.count() as usize
            && ALL_COLUMNS.iter().all(|s| {
                if c.has(s) {
                    manifest.get(s.name) == Some(s.column_type)
                } else {
                    manifest.get(s.name).is_none()
                }
            })
    }

    /// Write the per-log timestamps chunk (chronological nanosecond timestamps,
    /// parallel-indexed to the stream batches). Completes the hot prefix together
    /// with the primary; the optional per-row columns follow PRIM in the cold region.
    pub fn timestamps(&mut self, timestamps: &[i64]) -> Result<(), Error> {
        let packed = pack(timestamps, ZSTD_LEVEL_DEFAULT)?;
        self.prefix_chunk(Stage::Timestamps, Stage::Primary, CHUNK_TIMS, &packed)
    }

    /// The stage after the per-row columns: the `trace_id` index if declared,
    /// otherwise whatever follows it.
    fn after_columns(&self) -> Stage {
        if self.counts.trace_id_index {
            Stage::TraceIndex
        } else {
            self.after_trace_index()
        }
    }

    /// The stage after the `trace_id` index: the trace-id bloom if declared,
    /// otherwise whatever follows it.
    fn after_trace_index(&self) -> Stage {
        if self.counts.trace_id_bloom {
            Stage::TraceBloom
        } else {
            self.after_trace_bloom()
        }
    }

    /// The stage after the trace-id bloom: the span event structure if
    /// declared, otherwise whatever follows it.
    fn after_trace_bloom(&self) -> Stage {
        if self.counts.event_index {
            Stage::EventIndex
        } else {
            self.after_event_index()
        }
    }

    /// The stage after the span event structure: the span link structure if
    /// declared, otherwise whatever follows it.
    fn after_event_index(&self) -> Stage {
        if self.counts.link_index {
            Stage::LinkIndex
        } else {
            self.after_link_index()
        }
    }

    /// The stage after the span link structure: the trace rollup if
    /// declared, otherwise whatever follows it and its stats.
    fn after_link_index(&self) -> Stage {
        if self.counts.trace_rollup {
            Stage::TraceRollup
        } else {
            self.after_trace_rollup()
        }
    }

    /// The stage after the trace rollup and its stats: the stack dictionary
    /// if declared, otherwise the secondary sections.
    fn after_trace_rollup(&self) -> Stage {
        if self.counts.stack_dictionary {
            Stage::StackDictionary
        } else {
            Stage::Secondary
        }
    }

    /// The stage after PRIM: the per-row columns if any are declared, else
    /// whatever follows the (empty) column region.
    fn after_primary(&self) -> Stage {
        if self.counts.columns.any() {
            Stage::Columns
        } else {
            self.after_columns()
        }
    }

    /// Write the primary (low-cardinality) FST chunk from its `key=value`
    /// entries, completing the hot prefix. Declared optional cold-region
    /// sections (if any) come next; `after_primary` picks the stage.
    pub fn primary<K: Ord + AsRef<[u8]>>(
        &mut self,
        entries: impl IntoIterator<Item = (K, BitmapValue)>,
    ) -> Result<(), Error> {
        let packed = pack(&PrefixMap::build(entries)?, ZSTD_LEVEL_FST)?;
        let next = self.after_primary();
        self.prefix_chunk(Stage::Primary, next, CHUNK_PRIMARY, &packed)
    }

    /// Write one declared per-row column chunk (cold region, after PRIM). Columns
    /// may be written in any order; the writer rejects an undeclared or duplicate
    /// column, and once every declared column is written advances past the column
    /// region (`after_columns` picks the stage). `ordinal` is the column's bit
    /// position in `Self::cols_written` (`1 << ordinal`).
    fn write_column(
        &mut self,
        ordinal: u8,
        declared: bool,
        id: chunk_file::ChunkId,
        packed: &[u8],
    ) -> Result<(), Error> {
        if self.stage != Stage::Columns {
            return Err(Error::WriterMisuse(format!(
                "per-row column chunk out of order: the writer expects {} next",
                self.stage.expects(),
            )));
        }
        if !declared {
            return Err(Error::WriterMisuse(
                "per-row column chunk not declared in ChunkCounts.columns".into(),
            ));
        }
        let bit = 1u16 << ordinal;
        if self.cols_written & bit != 0 {
            return Err(Error::WriterMisuse("per-row column written twice".into()));
        }
        self.inner.write_chunk(id, packed)?;
        self.cols_written |= bit;
        if self.cols_written.count_ones() == self.counts.columns.count() {
            self.stage = self.after_columns();
        }
        Ok(())
    }

    /// Write the per-row observed-timestamps column (`OBTS`).
    pub fn observed_timestamps(&mut self, observed: &ObservedTimestamps) -> Result<(), Error> {
        let packed = pack(&observed.0, ZSTD_LEVEL_DEFAULT)?;
        self.write_column(
            0,
            self.counts.columns.observed_ts,
            CHUNK_OBSERVED_TS,
            &packed,
        )
    }

    /// Write the per-row trace-ids column (`TRCE`).
    pub fn trace_ids(&mut self, trace_ids: &TraceIds) -> Result<(), Error> {
        let packed = pack(trace_ids, ZSTD_LEVEL_DEFAULT)?;
        self.write_column(1, self.counts.columns.trace_id, CHUNK_TRACE_IDS, &packed)
    }

    /// Write the per-row span-ids column (`SPAN`).
    pub fn span_ids(&mut self, span_ids: &SpanIds) -> Result<(), Error> {
        let packed = pack(span_ids, ZSTD_LEVEL_DEFAULT)?;
        self.write_column(2, self.counts.columns.span_id, CHUNK_SPAN_IDS, &packed)
    }

    /// Write the per-row flags column (`FLAG`).
    pub fn flags(&mut self, flags: &Flags) -> Result<(), Error> {
        let packed = pack(&flags.0, ZSTD_LEVEL_DEFAULT)?;
        self.write_column(3, self.counts.columns.flags, CHUNK_FLAGS, &packed)
    }

    /// Write the per-row dropped-attributes-count column (`DRAC`).
    pub fn dropped_attribute_counts(
        &mut self,
        dropped: &DroppedAttributeCounts,
    ) -> Result<(), Error> {
        let packed = pack(&dropped.0, ZSTD_LEVEL_DEFAULT)?;
        self.write_column(
            4,
            self.counts.columns.dropped_attributes_count,
            CHUNK_DROPPED_ATTRS,
            &packed,
        )
    }

    /// Write the per-row parent-span-ids column (`PSPN`).
    pub fn parent_span_ids(&mut self, parent_span_ids: &ParentSpanIds) -> Result<(), Error> {
        let packed = pack(parent_span_ids, ZSTD_LEVEL_DEFAULT)?;
        self.write_column(
            5,
            self.counts.columns.parent_span_id,
            CHUNK_PARENT_SPAN_IDS,
            &packed,
        )
    }

    /// Write the per-row span-duration column (`DURN`).
    pub fn durations(&mut self, durations: &Durations) -> Result<(), Error> {
        let packed = pack(&durations.0, ZSTD_LEVEL_DEFAULT)?;
        self.write_column(6, self.counts.columns.duration, CHUNK_DURATION, &packed)
    }

    /// Write the per-row profile sample-value column (`PVAL`).
    pub fn values(&mut self, values: &Values) -> Result<(), Error> {
        let packed = pack(&values.0, ZSTD_LEVEL_DEFAULT)?;
        self.write_column(7, self.counts.columns.value, CHUNK_VALUES, &packed)
    }

    /// Write the per-row profile stack-ids column (`PSTK`).
    pub fn stack_ids(&mut self, stack_ids: &StackIds) -> Result<(), Error> {
        let packed = pack(stack_ids, ZSTD_LEVEL_DEFAULT)?;
        self.write_column(8, self.counts.columns.stack_id, CHUNK_STACK_IDS, &packed)
    }

    /// Write the optional `trace_id` index chunk (`TIDX`, declared via
    /// [`ChunkCounts::trace_id_index`]), after the per-row columns. The
    /// payload is packed as-is — the reader validates it against the
    /// `TRCE` column it indexes.
    pub fn trace_id_index(&mut self, index: &TraceIdIndex) -> Result<(), Error> {
        if self.stage != Stage::TraceIndex {
            return Err(Error::WriterMisuse(format!(
                "trace_id index chunk out of order: the writer expects {} next",
                self.stage.expects(),
            )));
        }
        let packed = pack(index, ZSTD_LEVEL_DEFAULT)?;
        self.inner.write_chunk(CHUNK_TRACE_INDEX, &packed)?;
        self.stage = self.after_trace_index();
        Ok(())
    }

    /// Write the optional per-file trace-id bloom chunk (`TBLM`, declared
    /// via [`ChunkCounts::trace_id_bloom`]), after the `trace_id` index.
    pub fn trace_id_bloom(&mut self, bloom: &crate::TraceIdBloom) -> Result<(), Error> {
        if self.stage != Stage::TraceBloom {
            return Err(Error::WriterMisuse(format!(
                "trace_id bloom chunk out of order: the writer expects {} next",
                self.stage.expects(),
            )));
        }
        let packed = pack(bloom, ZSTD_LEVEL_DEFAULT)?;
        self.inner.write_chunk(CHUNK_TRACE_BLOOM, &packed)?;
        self.stage = self.after_trace_bloom();
        Ok(())
    }

    /// Write the optional span event structure chunk (`EVNB`, declared
    /// via [`ChunkCounts::event_index`]), after the trace-id bloom.
    pub fn event_index(&mut self, index: &crate::EventIndex) -> Result<(), Error> {
        if self.stage != Stage::EventIndex {
            return Err(Error::WriterMisuse(format!(
                "span event structure chunk out of order: the writer expects {} next",
                self.stage.expects(),
            )));
        }
        let packed = pack(index, ZSTD_LEVEL_DEFAULT)?;
        self.inner.write_chunk(CHUNK_EVENTS, &packed)?;
        self.stage = self.after_event_index();
        Ok(())
    }

    /// Write the optional span link structure chunk (`LNKB`, declared via
    /// [`ChunkCounts::link_index`]), after the span event structure.
    pub fn link_index(&mut self, index: &crate::LinkIndex) -> Result<(), Error> {
        if self.stage != Stage::LinkIndex {
            return Err(Error::WriterMisuse(format!(
                "span link structure chunk out of order: the writer expects {} next",
                self.stage.expects(),
            )));
        }
        let packed = pack(index, ZSTD_LEVEL_DEFAULT)?;
        self.inner.write_chunk(CHUNK_LINKS, &packed)?;
        self.stage = self.after_link_index();
        Ok(())
    }

    /// Write the optional per-file trace rollup chunk (`TRSU`, declared
    /// via [`ChunkCounts::trace_rollup`]), after the span structures.
    pub fn trace_rollup(&mut self, rollup: &crate::TraceRollup) -> Result<(), Error> {
        if self.stage != Stage::TraceRollup {
            return Err(Error::WriterMisuse(format!(
                "trace rollup chunk out of order: the writer expects {} next",
                self.stage.expects(),
            )));
        }
        let packed = pack(rollup, ZSTD_LEVEL_DEFAULT)?;
        self.inner.write_chunk(CHUNK_TRACE_ROLLUP, &packed)?;
        self.stage = if self.counts.trace_rollup_stats {
            Stage::TraceRollupStats
        } else {
            self.after_trace_rollup()
        };
        Ok(())
    }

    /// Write the optional per-row rollup stats chunk (`TRSS`, declared
    /// via [`ChunkCounts::trace_rollup_stats`]), right after the rollup.
    pub fn trace_rollup_stats(&mut self, stats: &crate::TraceRollupStats) -> Result<(), Error> {
        if self.stage != Stage::TraceRollupStats {
            return Err(Error::WriterMisuse(format!(
                "trace rollup stats chunk out of order: the writer expects {} next",
                self.stage.expects(),
            )));
        }
        let packed = pack(stats, ZSTD_LEVEL_DEFAULT)?;
        self.inner.write_chunk(CHUNK_TRACE_ROLLUP_STATS, &packed)?;
        self.stage = self.after_trace_rollup();
        Ok(())
    }

    /// Write the optional per-file stack dictionary chunk (`PDIC`, declared
    /// via [`ChunkCounts::stack_dictionary`]), after the trace chunks.
    pub fn stack_dictionary(&mut self, dictionary: &StackDictionary) -> Result<(), Error> {
        if self.stage != Stage::StackDictionary {
            return Err(Error::WriterMisuse(format!(
                "stack dictionary chunk out of order: the writer expects {} next",
                self.stage.expects(),
            )));
        }
        let packed = pack(dictionary, ZSTD_LEVEL_DEFAULT)?;
        self.inner.write_chunk(CHUNK_STACK_DICTIONARY, &packed)?;
        self.stage = match self.counts.frame_sources {
            true => Stage::FrameSources,
            false => Stage::Secondary,
        };
        Ok(())
    }

    /// Write the optional source files of the stack dictionary's frames
    /// (`PSRC`, declared via [`ChunkCounts::frame_sources`]), right after
    /// the dictionary: `dictionary` is the one just written.
    pub fn frame_sources(&mut self, dictionary: &StackDictionary) -> Result<(), Error> {
        if self.stage != Stage::FrameSources {
            return Err(Error::WriterMisuse(format!(
                "frame sources chunk out of order: the writer expects {} next",
                self.stage.expects(),
            )));
        }
        let packed = pack(dictionary.sources(), ZSTD_LEVEL_DEFAULT)?;
        self.inner.write_chunk(CHUNK_FRAME_SOURCES, &packed)?;
        self.stage = Stage::Secondary;
        Ok(())
    }

    fn check_secondary(&self, what: &str) -> Result<(), Error> {
        if self.stage != Stage::Secondary {
            return Err(Error::WriterMisuse(format!(
                "{what} chunk out of order: the writer expects {} next",
                self.stage.expects(),
            )));
        }
        Ok(())
    }

    /// Write the next mid-cardinality field FST chunk from its `key=value`
    /// entries and return its index. Mid-field chunks follow the primary and
    /// precede every high-field chunk.
    pub fn add_mid_field<K: Ord + AsRef<[u8]>>(
        &mut self,
        entries: impl IntoIterator<Item = (K, BitmapValue)>,
    ) -> Result<u16, Error> {
        self.check_secondary("mid-field")?;
        if self.highs > 0 || self.batches > 0 {
            return Err(Error::WriterMisuse(
                "mid-field chunk after a high-field or stream-batch chunk".into(),
            ));
        }
        if self.mids == self.counts.mid_fields {
            return Err(Error::WriterMisuse(format!(
                "mid-field chunk beyond the declared count ({})",
                self.counts.mid_fields,
            )));
        }
        let packed = pack(&PrefixMap::build(entries)?, ZSTD_LEVEL_FST)?;
        let idx = self.mids;
        self.inner.write_chunk(mid_field_id(idx), &packed)?;
        self.mids += 1;
        Ok(idx)
    }

    /// Write the next high-cardinality field chunk and return its
    /// index. High-field chunks follow the declared mid-field chunks
    /// and precede every stream batch.
    pub fn add_high_field(&mut self, field: &HighField) -> Result<u16, Error> {
        self.check_secondary("high-field")?;
        if self.batches > 0 {
            return Err(Error::WriterMisuse(
                "high-field chunk after a stream-batch chunk".into(),
            ));
        }
        if self.mids != self.counts.mid_fields {
            return Err(Error::WriterMisuse(format!(
                "high-field chunk before all declared mid-field chunks ({}/{} written)",
                self.mids, self.counts.mid_fields,
            )));
        }
        if self.highs == self.counts.high_fields {
            return Err(Error::WriterMisuse(format!(
                "high-field chunk beyond the declared count ({})",
                self.counts.high_fields,
            )));
        }
        let packed = pack(field, ZSTD_LEVEL_DEFAULT)?;
        let idx = self.highs;
        self.inner.write_chunk(high_field_id(idx), &packed)?;
        self.highs += 1;
        Ok(idx)
    }

    /// Write the next stream-batch chunk (chronological order) and
    /// return its index. Stream batches are the file's tail and follow
    /// the declared mid- and high-field chunks.
    pub fn add_stream_batch(&mut self, batch: &StreamBatch) -> Result<u8, Error> {
        self.check_secondary("stream-batch")?;
        if self.mids != self.counts.mid_fields || self.highs != self.counts.high_fields {
            return Err(Error::WriterMisuse(format!(
                "stream-batch chunk before all declared field chunks \
                 (mid {}/{}, high {}/{} written)",
                self.mids, self.counts.mid_fields, self.highs, self.counts.high_fields,
            )));
        }
        if self.batches == self.counts.stream_batches {
            return Err(Error::WriterMisuse(format!(
                "stream-batch chunk beyond the declared count ({})",
                self.counts.stream_batches,
            )));
        }
        let packed = pack(batch, ZSTD_LEVEL_DEFAULT)?;
        let idx = self.batches;
        self.inner.write_chunk(stream_batch_id(idx), &packed)?;
        self.batches += 1;
        Ok(idx)
    }

    /// Patch the TOC and return the sink. Errors unless every declared
    /// chunk was written — a truncated file cannot be produced.
    pub fn finish(self) -> Result<W, Error> {
        if self.stage != Stage::Secondary
            || self.mids != self.counts.mid_fields
            || self.highs != self.counts.high_fields
            || self.batches != self.counts.stream_batches
        {
            return Err(Error::WriterMisuse(format!(
                "finish before the file is complete: the writer expects {} next \
                 (mid {}/{}, high {}/{}, batches {}/{} written)",
                self.stage.expects(),
                self.mids,
                self.counts.mid_fields,
                self.highs,
                self.counts.high_fields,
                self.batches,
                self.counts.stream_batches,
            )));
        }
        Ok(self.inner.finish()?)
    }
}

#[cfg(test)]
mod tests;
