//! The SFST writer, [`IndexWriter`]: the write-side counterpart of
//! [`IndexReader`](crate::IndexReader), and Phase 2 (writing) of the
//! split-FST indexing pipeline. It consumes the
//! in-memory [`RowIndex`] that Phase 1 produced (per-slot roaring bitmaps,
//! per-row interned slots, timestamps, optional per-row columns) and
//! streams out the on-disk format specified in `sfst/FORMAT.md`.
//!
//! Pipeline, in the order `write_into` writes chunks:
//!
//! 1. **Time order + ID translation** — the insertion→chronological
//!    remap and the tier-aligned `key=value` → [`KvId`] table.
//! 2. **Hot prefix** — `SUMR`, `META`, `TIMS`, then `PRIM` (all low-card
//!    `key=value` entries with bitmaps, one FST chunk).
//! 3. **Cold region** — the optional per-row column chunks, then the
//!    optional trace index/bloom (`TIDX`/`TBLM`), span event/link
//!    structures (`EVNB`/`LNKB`), and trace rollup (`TRSU`).
//! 4. **Secondary chunks** — one FST chunk per mid-card field
//!    (`MF{hi}{lo}`), one bincode + zstd chunk per high-card field
//!    (`HF{hi}{lo}`), then the time-sorted stream batches (`SB...`).
//!
//! The low/mid/high tiering is the interner's cardinality classification
//! (`RowIndex::low_fields` and friends). Beyond the `RowIndex` itself, the
//! stream-batch stage materialises every row's translated id list before
//! writing the batch chunks.
//!
//! The entry points are [`IndexWriter::write_file`] (durable temp + fsync +
//! rename) and [`IndexWriter::write_into`] (any `Write + Seek` sink); the
//! functions of the same names below are their bodies. Production callers:
//! `ng-index/src/indexing.rs` (indexing of closed WAL files and chunk
//! indexing over active ones) and this crate's own tests. The low-level
//! container writer is in `writer.rs`.

use std::io::{Seek, Write};
use std::path::Path;
use std::time::Instant;

use roaring::RoaringBitmap;
use treight::Bitmap;

use crate::bitset::Bitset;
use crate::kv_interner::KvSlot;
use crate::row_index::{RowIndex, TimeOrder};
use crate::writer::{ChunkCounts, ChunkWriter, ColumnsPresent};
use crate::{
    BitmapValue, ColumnEntry, ColumnsTable, DroppedAttributeCounts, Durations, Error, FieldEntry,
    FieldTier, Flags, IdRanges, KvId, Metadata, ObservedTimestamps, ParentSpanIds, SpanIds,
    StackIds, TraceIdIndex, TraceIds, Values,
};

/// Writes complete SFST files from a producer-filled [`RowIndex`].
///
/// A producer fills a [`RowIndex`] (interned `key=value` attributes,
/// timestamps, optional per-row columns — see `row_index.rs`) and hands
/// it to [`write_file`](Self::write_file) (durable file) or
/// [`write_into`](Self::write_into) (any `Write + Seek` sink). The writer
/// owns the whole of Phase 2 — time-sorting, FST construction, chunk
/// packing, the canonical chunk order — all driven by the cardinality
/// tiers the [`RowIndex`] already carries; callers never touch chunk
/// mechanics.
///
/// `content_meta` is the producer's opaque identity blob, stored verbatim in
/// the [`Summary`](crate::Summary) — never derived or inspected here.
pub struct IndexWriter;

impl IndexWriter {
    /// Durably write an SFST file at `out_path`: stream the
    /// chunks to `<out_path>.tmp`, then fsync → rename → parent-dir fsync
    /// (`file_registry::durable::AtomicFile`). Any failure or crash reaps
    /// the temp, so `out_path` never holds a partial file.
    ///
    /// Returns the cheap-to-read [`Summary`](crate::Summary) (the per-file
    /// summary a registry stores inline) and the heavier [`Metadata`] (the
    /// `META` chunk's query-time payload) — callers that only register the file
    /// can drop the metadata.
    pub fn write_file(
        row_index: &RowIndex,
        out_path: &Path,
        content_meta: Vec<u8>,
    ) -> Result<(crate::Summary, Metadata), Error> {
        write_file(row_index, out_path, content_meta)
    }

    /// Stream an SFST into `sink` (positioned at offset 0), returning the sink
    /// plus the [`Summary`](crate::Summary) / [`Metadata`] the file carries —
    /// the in-memory writes feed a `Cursor` and open the resulting bytes with
    /// [`IndexReader::open`](crate::IndexReader::open). Beyond the [`RowIndex`]
    /// itself, the stream-batch stage materialises every row's translated id
    /// list before writing the batch chunks; the file itself is streamed, never
    /// buffered whole.
    pub fn write_into<W: Write + Seek>(
        row_index: &RowIndex,
        sink: W,
        content_meta: Vec<u8>,
    ) -> Result<(W, crate::Summary, Metadata), Error> {
        write_into(row_index, sink, content_meta)
    }
}

/// Build the tier-aligned `key=value` → file-ID translation table.
///
/// `RowIndex::tier_assignment` yields each tier's slots in canonical
/// order (fields by name, values sorted); concatenated low → mid → high,
/// position `i` is file ID `i`. `table[slot.idx()] = KvId(i)`, and the
/// returned [`IdRanges`] carries the cumulative tier boundaries.
fn build_id_translation(row_index: &RowIndex) -> (Vec<KvId>, IdRanges) {
    let [low_kv_slots, mid_kv_slots, high_kv_slots] = row_index.tier_assignment();

    let total_kv_slots = low_kv_slots.len() + mid_kv_slots.len() + high_kv_slots.len();
    let mut table = vec![KvId(0); total_kv_slots];

    for (curr_id, &kv_slot) in low_kv_slots
        .iter()
        .chain(mid_kv_slots.iter())
        .chain(high_kv_slots.iter())
        .enumerate()
    {
        table[kv_slot.idx()] = KvId(curr_id as u32);
    }

    let low_end = KvId(low_kv_slots.len() as u32);
    let mid_end = KvId(low_end.0 + mid_kv_slots.len() as u32);
    let high_end = KvId(mid_end.0 + high_kv_slots.len() as u32);

    tracing::debug!(
        "kv id ranges: {} total (low 0..{}, mid {}..{}, high {}..{})",
        high_end.0,
        low_end.0,
        low_end.0,
        mid_end.0,
        mid_end.0,
        high_end.0,
    );

    (
        table,
        IdRanges {
            low_end,
            mid_end,
            high_end,
        },
    )
}

/// Stream the file's stream-batch chunks in chronological order.
///
/// Materialises every log's `KvId` list in chronological order, splits
/// the result into [`num_stream_batches`](crate::num_stream_batches)
/// slices of at most `batch_size` entries each, and emits one chunk per
/// slice — packed by the writer, written, and dropped in turn.
///
/// `total_rows == 0` is handled explicitly: a single empty batch is
/// emitted so the file always carries at least one `SB{i}` chunk.
fn write_stream_batches<W: Write + Seek>(
    row_entries: &[Vec<KvSlot>],
    time_order: &TimeOrder,
    kv_to_file: &[KvId],
    total_rows: u32,
    w: &mut ChunkWriter<W>,
) -> Result<(), Error> {
    let entries: Vec<Vec<KvId>> = time_order
        .iter_by_time()
        .map(|ins| {
            row_entries[ins as usize]
                .iter()
                .map(|&kv_slot| kv_to_file[kv_slot.idx()])
                .collect()
        })
        .collect();

    if entries.is_empty() {
        w.add_stream_batch(&crate::StreamBatch::for_write(&[]))?;
    } else {
        let batch_size = crate::stream_batch_size(total_rows) as usize;
        for batch in entries.chunks(batch_size) {
            // The batch-size rule guarantees ≤ MAX_STREAM_BATCHES slices,
            // and the writer's declared count enforces it: one slice too
            // many is a WriterMisuse error, never an aliased chunk id.
            w.add_stream_batch(&crate::StreamBatch::for_write(batch))?;
        }
    }

    Ok(())
}

/// Pack and stream the primary FST: every low-card `key=value` entry with
/// its remapped bitmap, into the single `PRIM` chunk.
fn write_primary_chunk<W: Write + Seek>(
    row_index: &RowIndex,
    time_order: &TimeOrder,
    w: &mut ChunkWriter<W>,
) -> Result<(), Error> {
    let t = Instant::now();
    let mut entries: Vec<(&str, BitmapValue)> = Vec::new();

    let low = row_index.low_fields();
    for (_, kv_slots) in &low {
        entries.reserve(kv_slots.len());

        for &kv_slot in *kv_slots {
            let kv_pair = row_index.resolve(kv_slot);
            let (desc, data) = remap_one_bitmap(row_index.bitmap(kv_slot), time_order);
            entries.push((kv_pair, BitmapValue { desc, data }));
        }
    }

    w.primary(entries)?;
    tracing::debug!(
        "primary chunk written: {} fields, {}ms",
        low.len(),
        t.elapsed().as_millis(),
    );
    Ok(())
}

/// Pack and stream the secondary FST chunks: one per mid-cardinality
/// field (`MF{hi}{lo}` in `FORMAT.md`), with the entry buffer reused
/// across fields.
fn write_mid_card_chunks<W: Write + Seek>(
    row_index: &RowIndex,
    time_order: &TimeOrder,
    w: &mut ChunkWriter<W>,
) -> Result<(), Error> {
    let t = Instant::now();

    let mut entries: Vec<(&str, BitmapValue)> = Vec::new();

    let mid = row_index.mid_fields();
    for (i, &(_, kv_slots)) in mid.iter().enumerate() {
        entries.clear();

        for &kv_slot in kv_slots {
            let kv_pair = row_index.resolve(kv_slot);
            let (desc, data) = remap_one_bitmap(row_index.bitmap(kv_slot), time_order);
            entries.push((kv_pair, BitmapValue { desc, data }));
        }

        let idx = w.add_mid_field(entries.drain(..))?;
        debug_assert_eq!(idx as usize, i);
    }

    tracing::debug!(
        "mid-card chunks written: {} fields, {}ms",
        mid.len(),
        t.elapsed().as_millis(),
    );

    Ok(())
}

/// Write high-cardinality field chunks (bincode + zstd).
///
/// Each chunk is a [`crate::HighField`] — a string arena of sorted
/// `key=value` keys plus their per-key `u8` batch-mask. Bit `b` of the mask
/// is set iff the value appears in stream batch `b`. Batch boundaries
/// are defined by `batch_size` over time-sorted positions;
/// `time_order` translates each insertion-order position from the
/// roaring bitmap into its chronological position before bucketing.
fn write_high_card_chunks<W: Write + Seek>(
    row_index: &RowIndex,
    time_order: &TimeOrder,
    batch_size: u32,
    w: &mut ChunkWriter<W>,
) -> Result<(), Error> {
    let t = Instant::now();

    let mut paired: Vec<(&str, u8)> = Vec::new();

    let high = row_index.high_fields();
    for (i, &(_, slots)) in high.iter().enumerate() {
        paired.clear();
        for &slot in slots {
            let key = row_index.resolve(slot);
            let mask = batch_mask(row_index.bitmap(slot), time_order, batch_size);
            paired.push((key, mask));
        }
        paired.sort_unstable_by_key(|&(key, _)| key);

        // Transpose to parallel columns, then pack as the arena layout.
        let (keys, masks): (Vec<&str>, Vec<u8>) = paired.iter().copied().unzip();
        let high = crate::HighField::for_write(&keys, masks);
        let idx = w.add_high_field(&high)?;
        debug_assert_eq!(idx as usize, i);
    }

    tracing::debug!(
        "high-card chunks written: {} fields, {}ms",
        high.len(),
        t.elapsed().as_millis(),
    );

    Ok(())
}

/// Compute the per-value batch-membership mask for a high-card value.
///
/// Walks the roaring bitmap's insertion-order positions, remaps each
/// through `time_order` to its chronological position, divides by
/// `batch_size` to get the batch index, and sets the corresponding bit
/// in the returned `u8`.
fn batch_mask(rb: &RoaringBitmap, time_order: &TimeOrder, batch_size: u32) -> u8 {
    debug_assert!(
        batch_size > 0,
        "batch_size must be > 0 when high-card values exist"
    );
    let mut mask: u8 = 0;
    for ins_pos in rb.iter() {
        let sorted_pos = time_order.to_sorted(ins_pos);
        let bit = (sorted_pos / batch_size) as u8;
        debug_assert!(bit < crate::MAX_STREAM_BATCHES, "batch index out of range");
        mask |= 1u8 << bit;
    }
    mask
}

/// Write a split-fst index file — the body of
/// [`IndexWriter::write_file`](crate::IndexWriter::write_file).
fn write_file(
    row_index: &RowIndex,
    out_path: &Path,
    content_meta: Vec<u8>,
) -> Result<(crate::Summary, Metadata), Error> {
    let t_start = Instant::now();

    let t = Instant::now();
    // The guard owns the temp file's lifecycle: any failure before
    // commit reaps the partial temp (the boot-time sweep remains the
    // backstop for panic/power loss); commit performs fsync + rename +
    // parent-dir fsync. The rename must be durable: by then the WAL
    // that produced this index may already be durably deleted, and
    // losing the new directory entry would lose the seq's data with no
    // recovery path.
    let (guard, file) = file_registry::durable::AtomicFile::create(out_path)?;
    // The streaming writes happen through the file handle, outside the
    // guard's own annotated steps — annotate their failures (ENOSPC mid
    // chunk stream is a realistic production event) with the temp path
    // being written, like every other durable-write step.
    let annotate_io = |e: Error, op: &str| match e {
        Error::Io(io) => Error::Io(file_registry::durable::annotate(io, op, guard.tmp_path())),
        other => other,
    };
    let (buf, summary, metadata) =
        write_into(row_index, std::io::BufWriter::new(file), content_meta)
            .map_err(|e| annotate_io(e, "write SFST chunks to temp file"))?;
    let file = buf
        .into_inner()
        .map_err(|e| annotate_io(e.into_error().into(), "flush temp file"))?;
    let file_size = file
        .metadata()
        .map_err(|e| file_registry::durable::annotate(e, "stat temp file", guard.tmp_path()))?
        .len();
    guard.commit(file)?;
    tracing::info!(
        "index written path={} size_kb={} write_ms={} total_ms={}",
        out_path.display(),
        file_size / 1024,
        t.elapsed().as_millis(),
        t_start.elapsed().as_millis(),
    );

    Ok((summary, metadata))
}

/// Phase 2 proper: consume a [`RowIndex`] and **stream** the SFST into
/// `sink` (positioned at offset 0), returning the sink plus the
/// [`crate::Summary`] / [`Metadata`] the file carries — the body of
/// [`IndexWriter::write_into`](crate::IndexWriter::write_into).
///
/// Everything the `SUMR`/`META` chunks need (content identity, id
/// ranges, field table, histogram) is available before any chunk is
/// packed, and the chunk *count* is fixed by the presence flags and the
/// stream-batch rule — so the writer reserves the TOC up front and each
/// chunk is packed, written, and dropped in the canonical stage order —
/// `SUMR`, `META`, `TIMS`, `PRIM`, then the optional per-row columns,
/// `TIDX`/`TBLM`, `EVNB`/`LNKB`, `TRSU`/`TRSS`, `PDIC`, then mid-card, high-card, and
/// the stream batches — which `ChunkWriter` enforces. Beyond the
/// `RowIndex` itself, the stream-batch stage materialises every row's
/// translated id list before writing the batch chunks; the file itself
/// is streamed, never buffered whole.
fn write_into<W: Write + Seek>(
    row_index: &RowIndex,
    sink: W,
    content_meta: Vec<u8>,
) -> Result<(W, crate::Summary, Metadata), Error> {
    let t = Instant::now();

    let time_order = row_index.time_order();
    tracing::debug!("time order built: {}ms", t.elapsed().as_millis());

    // Total row count drives the stream-batch partitioning.
    let total_rows = row_index.num_rows() as u32;
    let batch_size = crate::stream_batch_size(total_rows);

    let (kv_to_file, id_ranges) = build_id_translation(row_index);

    // Field table, ordered low → mid → high (each tier sorted by name).
    let fields: crate::FieldTable = row_index
        .low_fields()
        .iter()
        .map(|(name, ids)| FieldEntry {
            name: name.to_string(),
            cardinality: ids.len() as u32,
            tier: FieldTier::Low,
        })
        .chain(row_index.mid_fields().iter().map(|(name, ids)| FieldEntry {
            name: name.to_string(),
            cardinality: ids.len() as u32,
            tier: FieldTier::Mid,
        }))
        .chain(
            row_index
                .high_fields()
                .iter()
                .map(|(name, ids)| FieldEntry {
                    name: name.to_string(),
                    cardinality: ids.len() as u32,
                    tier: FieldTier::High,
                }),
        )
        .collect();

    // Compute histogram once; reused by both the summary (for min/max
    // derivation) and the heavy metadata.
    let histogram = row_index.sparse_histogram(&time_order);

    // Both identity halves are producer-supplied and opaque here: `content_meta`
    // lands verbatim in the summary, and the `partition_key` is not stored at all —
    // the filename (`FileId`), propagated from the WAL file the SFST is written
    // from, is its single source of truth and is deliberately not cross-checked
    // against the rows. See `FORMAT.md` ("Partition-key authority").
    let summary = crate::Summary {
        min_timestamp_s: histogram.timestamps.first().copied().unwrap_or(0),
        max_timestamp_s: histogram.timestamps.last().copied().unwrap_or(0),
        record_count: total_rows,
        content_meta,
    };
    // Per-row columns: each is independently present iff the caller supplied it.
    // Presence (for the TOC) and the manifest (for META) both derive from these
    // same `Option`s through `ColumnsPresent`, in canonical column order — one
    // source, so they always agree with the chunks written below.
    let columns_present = ColumnsPresent {
        observed_ts: row_index.observed_timestamps.is_some(),
        trace_id: row_index.trace_ids.is_some(),
        span_id: row_index.span_ids.is_some(),
        flags: row_index.flags.is_some(),
        dropped_attributes_count: row_index.dropped_attribute_counts.is_some(),
        // Span-only columns; logs indexing leaves these `None`,
        // traces indexing fills them.
        parent_span_id: row_index.parent_span_ids.is_some(),
        duration: row_index.durations.is_some(),
        // Profile-only columns; only profiles indexing fills them.
        value: row_index.values.is_some(),
        stack_id: row_index.stack_ids.is_some(),
    };
    let col_entries: Vec<ColumnEntry> = columns_present
        .present()
        .map(|s| ColumnEntry {
            name: s.name.to_string(),
            ty: s.column_type,
        })
        .collect();
    // The on-disk field descriptor is the typed schema tree. A producer with
    // typed flattening (`ng-index`) supplies the structural tree; we fill its
    // leaf stats from `fields` (matched by path). A producer with no tree (raw
    // `(ts, key=value)` rows) gets a flat `Str`-typed tree derived from `fields`,
    // so every file carries a valid descriptor. Either way the derived field
    // table (`tree.derive_field_table()`) reproduces `fields` exactly.
    let tree = match &row_index.tree {
        Some(t) => {
            let mut t = t.clone();
            t.fill_field_stats(&fields);
            t
        }
        None => crate::SchemaTree::flat(&fields),
    };
    let metadata = Metadata {
        histogram,
        id_ranges,
        tree,
        columns: ColumnsTable(col_entries),
    };

    // The chunk counts are known before any payload exists — one chunk
    // per present per-row column and optional trace/profile structure, per
    // mid/high field, and per stream batch — which is what lets the
    // writer reserve the TOC up front.
    let counts = ChunkCounts {
        columns: columns_present,
        // Built from the chronological `trace_id` column when the producer asks
        // (traces indexing). Logs indexing leaves `write_trace_id_index` false.
        trace_id_index: row_index.write_trace_id_index,
        // Bloom presence needs an up-front answer (the TOC is reserved before
        // any chunk exists): declared when the producer asks AND the file has
        // at least one set trace id (an empty filter is never written).
        trace_id_bloom: row_index.write_trace_id_bloom
            && row_index.trace_ids.as_ref().is_some_and(|t| t.any_set()),
        // Span event/link structures (traces indexing only; logs indexing
        // leaves both `None`). Presence driven off the `RowIndex` `Option`s,
        // like the per-row columns.
        event_index: row_index.events.is_some(),
        link_index: row_index.links.is_some(),
        // The trace rollup (traces indexing only): declared when the
        // producer accumulated any rows — an empty rollup is never
        // written (the `is_meaningful` rule the span structures also
        // follow).
        trace_rollup: row_index
            .trace_rollup
            .as_ref()
            .is_some_and(|r| r.is_meaningful()),
        // Its per-row stats ride with it, always.
        trace_rollup_stats: row_index
            .trace_rollup
            .as_ref()
            .is_some_and(|r| r.is_meaningful()),
        // The stack dictionary (profiles indexing only): declared when the
        // producer supplied any stacks — an empty dictionary is never
        // written, like the rollup.
        stack_dictionary: row_index
            .stack_dictionary
            .as_ref()
            .is_some_and(|d| !d.is_empty()),
        // Its frames' source files: declared when a frame of a written
        // dictionary has one.
        frame_sources: row_index
            .stack_dictionary
            .as_ref()
            .is_some_and(|d| !d.is_empty() && !d.sources().is_empty()),
        mid_fields: u16::try_from(row_index.mid_fields().len())
            .expect("mid-card field count exceeds u16::MAX"),
        high_fields: u16::try_from(row_index.high_fields().len())
            .expect("high-card field count exceeds u16::MAX"),
        stream_batches: crate::num_stream_batches(total_rows),
    };
    let mut w = ChunkWriter::new(sink, counts)?;

    // Hot prefix first — the writer enforces the canonical order.
    w.summary(&summary)?;
    w.metadata(&metadata)?;

    // Per-log timestamps in chronological order, parallel-indexed to
    // the stream-log-entries chunks.
    let timestamps_chronological: Vec<i64> = time_order
        .iter_by_time()
        .map(|ins| row_index.timestamps[ins as usize])
        .collect();
    w.timestamps(&timestamps_chronological)?;
    drop(timestamps_chronological);

    // PRIM completes the hot prefix; the per-row columns and the field/batch
    // sections follow in the cold region.
    write_primary_chunk(row_index, &time_order, &mut w)?;

    // Optional per-row columns (cold region, after PRIM), each reordered to the
    // same chronological order as the timestamps and stream batches and written as
    // its own chunk. Each is independent: a present column is written, an absent
    // one skipped; a present column whose length != row count is a caller bug
    // (checked, not panicked). Which columns appear is whatever the producer
    // filled — logs indexing supplies the five log columns
    // (`ng-index/src/indexing.rs` `populate_row_index`), traces indexing the
    // span set (`indexing.rs` `populate_trace_row_index`), profiles indexing
    // the sample set (`indexing.rs` `populate_profile_row_index`).
    let n = total_rows as usize;
    let by_time = || time_order.iter_by_time().map(|ins| ins as usize);
    if let Some(c) = &row_index.observed_timestamps {
        check_column_len(ObservedTimestamps::NAME, c.len(), n)?;
        w.observed_timestamps(&c.reordered(by_time()))?;
    }
    // The chronological `trace_id` column, kept to (optionally) build the TIDX from
    // the exact positions the column is written under — they must align.
    let chronological_trace_ids = match &row_index.trace_ids {
        Some(c) => {
            check_column_len(TraceIds::NAME, c.len(), n)?;
            let chronological = c.reordered(by_time());
            w.trace_ids(&chronological)?;
            Some(chronological)
        }
        None => None,
    };
    if let Some(c) = &row_index.span_ids {
        check_column_len(SpanIds::NAME, c.len(), n)?;
        w.span_ids(&c.reordered(by_time()))?;
    }
    if let Some(c) = &row_index.flags {
        check_column_len(Flags::NAME, c.len(), n)?;
        w.flags(&c.reordered(by_time()))?;
    }
    if let Some(c) = &row_index.dropped_attribute_counts {
        check_column_len(DroppedAttributeCounts::NAME, c.len(), n)?;
        w.dropped_attribute_counts(&c.reordered(by_time()))?;
    }
    if let Some(c) = &row_index.parent_span_ids {
        check_column_len(ParentSpanIds::NAME, c.len(), n)?;
        w.parent_span_ids(&c.reordered(by_time()))?;
    }
    if let Some(c) = &row_index.durations {
        check_column_len(Durations::NAME, c.len(), n)?;
        w.durations(&c.reordered(by_time()))?;
    }
    if let Some(c) = &row_index.values {
        check_column_len(Values::NAME, c.len(), n)?;
        w.values(&c.reordered(by_time()))?;
    }
    if let Some(c) = &row_index.stack_ids {
        check_column_len(StackIds::NAME, c.len(), n)?;
        w.stack_ids(&c.reordered(by_time()))?;
    }

    // Optional `trace_id` index (TIDX), after the per-row columns (the writer's
    // TraceIndex stage). Built from the same chronological `trace_id` column just
    // written, so its `sort_perm` positions index the rows correctly. Only
    // traces indexing sets `write_trace_id_index`; logs indexing skips this
    // entirely.
    if row_index.write_trace_id_index {
        let trace_ids = chronological_trace_ids.as_ref().expect(
            "write_trace_id_index requires the trace_id column (ChunkWriter also enforces this)",
        );
        let index = TraceIdIndex::build(trace_ids);
        w.trace_id_index(&index)?;
        // The bloom derives from the index's sorted permutation (distinct ids
        // via adjacent dedup); `counts.trace_id_bloom` already folded in the
        // any-set check, so a declared bloom always builds non-empty.
        if counts.trace_id_bloom {
            let bloom = crate::TraceIdBloom::build(&index, trace_ids)
                .expect("declared only when a set trace id exists");
            w.trace_id_bloom(&bloom)?;
        }
    }

    // Optional span event/link structures (EVNB/LNKB), after TIDX: rows remapped
    // through the same time permutation as every column, interner slots
    // translated to file KvIds through the same table as the stream batches —
    // so the structure refs and the row entry lists point at identical ids.
    if let Some(events) = &row_index.events {
        check_column_len("events", events.num_rows(), n)?;
        w.event_index(&events.reordered(by_time(), &kv_to_file))?;
    }
    if let Some(links) = &row_index.links {
        check_column_len("links", links.num_rows(), n)?;
        w.link_index(&links.reordered(by_time(), &kv_to_file))?;
    }

    // Optional per-file trace rollup (TRSU), after the span structures:
    // trace-keyed (no chronological permutation — emission sorts by trace
    // id); slots translate through the SAME kv_to_file table, so the root
    // refs point at exactly the ids the rows carry.
    if counts.trace_rollup {
        let rollup = row_index
            .trace_rollup
            .as_ref()
            .expect("declared only when the accumulator exists");
        let (rollup, stats) = rollup.sealed_with_stats(&kv_to_file);
        w.trace_rollup(&rollup)?;
        w.trace_rollup_stats(&stats)?;
    }

    // Optional per-file stack dictionary (PDIC), after the trace chunks:
    // keyed by stack id (no chronological permutation) and self-contained
    // (its own string table, no KvId translation).
    if counts.stack_dictionary {
        let dictionary = row_index
            .stack_dictionary
            .as_ref()
            .expect("declared only when the dictionary exists");
        w.stack_dictionary(dictionary)?;
        if counts.frame_sources {
            w.frame_sources(dictionary)?;
        }
    }

    // Mid-cardinality FSTs, high-cardinality chunks, then the stream
    // batches — each packed, streamed, and dropped in turn.
    write_mid_card_chunks(row_index, &time_order, &mut w)?;
    write_high_card_chunks(row_index, &time_order, batch_size, &mut w)?;

    let t = Instant::now();
    write_stream_batches(
        &row_index.row_entries,
        &time_order,
        &kv_to_file,
        total_rows,
        &mut w,
    )?;
    tracing::debug!("stream batches written: {}ms", t.elapsed().as_millis());

    let sink = w.finish()?;
    Ok((sink, summary, metadata))
}

/// A present per-row column must hold exactly one value per row. Returns
/// [`Error::ColumnLengthMismatch`] otherwise — a caller bug, not a panic.
fn check_column_len(column: &'static str, got: usize, expected: usize) -> Result<(), Error> {
    if got != expected {
        return Err(Error::ColumnLengthMismatch {
            column,
            got,
            expected,
        });
    }
    Ok(())
}

/// Remap a single roaring bitmap from insertion order to time-sorted order,
/// then encode as a treight bitmap.
///
/// Two independent decisions:
///
/// - Encoding path, by cardinality: at `max(universe/64, 256)` positions a
///   `Bitset` wins (O(n) set + ascending scan) over the O(n log n) sort
///   of a sparse vec.
/// - Complement, by density: when cardinality is over half the universe,
///   `Bitmap::from_sorted_iter_complemented` encodes the zeros instead —
///   fewer positions to serialize. Applies in both encoding paths.
///
/// The remapped positions come out ascending either way (bitset scan or
/// explicit sort), which treight's ascending-input contract requires, and
/// are distinct row positions below `universe_size` by construction. An
/// empty bitmap short-circuits to `Bitmap::empty` with empty data.
fn remap_one_bitmap(rb: &RoaringBitmap, time_order: &TimeOrder) -> (Bitmap, Vec<u8>) {
    let universe_size = time_order.len();
    let half = universe_size as u64 / 2;
    let card = rb.len();
    let mut data = Vec::new();

    if rb.is_empty() {
        let desc = Bitmap::empty(universe_size);
        return (desc, data);
    }

    // Cardinality threshold; the 256 floor keeps small bitmap work on the vec path.
    let bitset_threshold = (universe_size as usize / 64).max(256);

    if rb.len() as usize >= bitset_threshold {
        let mut bitset = Bitset::new(universe_size);
        for v in rb.iter() {
            bitset.set(time_order.to_sorted(v));
        }
        let desc = if card > half {
            Bitmap::from_sorted_iter_complemented(
                bitset.iter_zeros(universe_size),
                universe_size,
                &mut data,
            )
        } else {
            Bitmap::from_sorted_iter(bitset.iter_ones(), universe_size, &mut data)
        };
        (desc, data)
    } else {
        let mut remapped: Vec<u32> = rb.iter().map(|v| time_order.to_sorted(v)).collect();
        remapped.sort_unstable();
        let desc = if card > half {
            // The sparse path has no bitset to scan zeros from, so
            // materialize one from the sorted values first.
            let mut bitset = Bitset::new(universe_size);
            for &v in &remapped {
                bitset.set(v);
            }
            Bitmap::from_sorted_iter_complemented(
                bitset.iter_zeros(universe_size),
                universe_size,
                &mut data,
            )
        } else {
            Bitmap::from_sorted_iter(remapped.iter().copied(), universe_size, &mut data)
        };
        (desc, data)
    }
}
