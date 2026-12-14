//! Index ng-flatten WAL frames into SFST data — the producer side of
//! indexing. `sfst::RowIndex` is Phase 1 (filling; see `sfst::row_index`),
//! `sfst::IndexWriter` is Phase 2 (writing: tiering, time-sort, FST build,
//! chunk packing), so this file owns only the extract-and-fill step.
//!
//! One pass over the WAL per signal: decode each frame, render every typed
//! entry to its `key=value` string (collapsed-array paths like `tags[]`, values
//! rendered to strings), intern through the precomputed-hash fast path, feed
//! one row per record, and attach the per-row columns + typed schema tree. The
//! signals share the skeleton but differ in what a record is:
//!
//! - **logs** (`populate_row_index`): one row per log record; per-row columns
//!   `observed_ts`/`trace_id`/`span_id`/`flags`/`dropped_attributes_count`
//!   (`OBTS`/`TRCE`/`SPAN`/`FLAG`/`DRAC`); no trace-id index (log trace ids
//!   are correlation ids, not a grouping key).
//! - **traces** (`populate_trace_row_index`): one row per span; adds
//!   `parent_span_id`/`duration` (`PSPN`/`DURN`), the event/link structures
//!   (`EVNB`/`LNKB`), the per-file trace rollup (`TRSU`), and the `TIDX`
//!   index + `TBLM` bloom over the chronological trace ids.
//! - **profiles** (`populate_profile_row_index`): one row per sample; per-row
//!   columns `value`/`stack_id` (`PVAL`/`PSTK`), plus `trace_id`/`span_id`
//!   when any sample is linked to a span, and the per-file stack dictionary
//!   (`PDIC`) merged from every frame's. No trace-id index (the ids are
//!   correlation ids, as in logs), no rollup, events or links.
//!
//! Entry points: file indexing — [`index_logs_dir`] (logs, from a WAL directory)
//! and [`index_logs_file`] / [`index_traces_file`] / [`index_profiles_file`]
//! (from one WAL path; the `otel-ledger` indexing operation) — and chunk
//! indexing [`index_logs_range`] / [`index_traces_range`] /
//! [`index_profiles_range`] (the on-query chunk over an active WAL's durable
//! prefix). Both paths of a signal share one populate
//! fn, so chunk bytes match an indexed file over the same frames. Also
//! [`to_sfst_tree`], the canonical ng-flatten→sfst schema-tree conversion (the
//! `sfsq` tail scan reuses it). Consumers: `otel-ledger`, `sfsq`, this crate's
//! binaries.

use std::path::Path;

use bumpalo::Bump;
use sfst::{
    DroppedAttributeCounts, Durations, Flags, ObservedTimestamps, ParentSpanIds, SpanId, SpanIds,
    StackId, StackIds, TraceId, TraceIds, Values,
};
use sfst::{IndexWriter, KvSlot, RowIndex};

use crate::{
    Entry, Error, FlattenedLogRequest, Metrics, NodeId, build_kv, decode_log_frame, sole_wal_file,
};

/// Map a flatten `ng_flatten::Kind` to the format crate's `sfst::ValueKind`.
/// Identical variant sets; the conversion keeps `sfst` independent of
/// `ng-flatten` (the format crate owns its own kind enum).
fn to_value_kind(kind: ng_flatten::Kind) -> sfst::ValueKind {
    use ng_flatten::Kind;
    match kind {
        Kind::Null => sfst::ValueKind::Null,
        Kind::Bool => sfst::ValueKind::Bool,
        Kind::Int => sfst::ValueKind::Int,
        Kind::Double => sfst::ValueKind::Double,
        Kind::Str => sfst::ValueKind::Str,
        Kind::Bytes => sfst::ValueKind::Bytes,
        Kind::EmptyKvlist => sfst::ValueKind::EmptyKvlist,
        Kind::EmptyArray => sfst::ValueKind::EmptyArray,
        Kind::Kvlist => sfst::ValueKind::Kvlist,
        Kind::Array => sfst::ValueKind::Array,
    }
}

/// Convert a flatten `ng_flatten::SchemaTree` into the format crate's
/// `sfst::SchemaTree` node-by-node (ids preserved, parents precede children).
/// Leaf stats are left unset here — the SFST writer fills them from the
/// per-field cardinality/tier. Public as the CANONICAL boundary conversion:
/// the `sfsq` traces tail scan derives its field→kind map through this exact
/// converter (`sfsq::traces::wal_scan`), so tail and sealed kinds agree by
/// construction.
pub fn to_sfst_tree(tree: &ng_flatten::SchemaTree) -> sfst::SchemaTree {
    let nodes = (0..tree.len() as NodeId)
        .map(|id| sfst::SchemaNode {
            kind: to_value_kind(tree.node(id).kind),
            edge: tree.edge(id).map(|(parent, step)| sfst::SchemaEdge {
                parent,
                step: match step {
                    ng_flatten::Step::Field(name) => sfst::Step::Field(name.clone()),
                    ng_flatten::Step::ArrayElem => sfst::Step::ArrayElem,
                },
            }),
            leaf: None,
        })
        .collect();
    sfst::SchemaTree::from_nodes(nodes)
}

/// SFST cardinality-tier threshold (mirrors `sfst`'s default of 100).
const CARDINALITY_THRESHOLD: u32 = 100;

/// Stats from indexing the flattened WAL into an SFST.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Default)]
pub struct SfstStats {
    pub frames: u64,
    pub records: u64,
    /// Entries whose precomputed hash hit AND whose interned string matched — the
    /// fast path (no intern-map insert).
    pub hits: u64,
    /// Entries that missed the hash, or hit but whose string differed (a collision):
    /// interned via the string path.
    pub misses: u64,
}

/// Intern one entry, returning its slot. The `key=value` is always rendered so
/// a `lookup_hash` hit can be verified against the interned string (see the
/// body for why); a verified hit skips the intern-map insert.
fn intern_one(
    row_index: &mut RowIndex<'_>,
    e: &Entry,
    paths: &[String],
    kv: &mut String,
    stats: &mut SfstStats,
) -> KvSlot {
    // `lookup_hash` answers from the hash alone. When a second, distinct
    // string with the same hash arrives, the interner has not recorded the
    // collision yet (its overflow map fills only inside `intern`), so the hit
    // still names the first string's slot; the string re-check detects that,
    // and the fallback `intern` stores the string AND records the collision,
    // poisoning the hash so later lookups of it take the string-comparing path.
    build_kv(&paths[e.node as usize], &e.value, kv);
    let hit = row_index.lookup_hash(e.hash);
    match hit {
        Some(token) if row_index.resolve(token) == kv.as_str() => {
            stats.hits += 1;
            token
        }
        // Unknown hash, or a hit whose string differs (a real collision):
        // `intern` compares strings and records the collision correctly.
        _ => {
            stats.misses += 1;
            row_index.intern(Some(e.hash), kv)
        }
    }
}

/// Intern `entries` APPENDING their slots to `out` — the allocation-free form
/// for hot loops that reuse a scratch buffer (per-event/per-link attrs) or
/// intern straight into the row's token list.
fn intern_entries_into(
    row_index: &mut RowIndex<'_>,
    entries: &[Entry],
    paths: &[String],
    kv: &mut String,
    stats: &mut SfstStats,
    out: &mut Vec<KvSlot>,
) {
    out.reserve(entries.len());
    for e in entries {
        let slot = intern_one(row_index, e, paths, kv, stats);
        out.push(slot);
    }
}

/// The allocating form of `intern_entries_into`: interns `entries` into a
/// fresh `Vec`. Used for the resource/scope/record entry groups; the resource
/// and scope results are reused across their records.
fn intern_entries(
    row_index: &mut RowIndex<'_>,
    entries: &[Entry],
    paths: &[String],
    kv: &mut String,
    stats: &mut SfstStats,
) -> Vec<KvSlot> {
    let mut out = Vec::with_capacity(entries.len());
    intern_entries_into(row_index, entries, paths, kv, stats, &mut out);
    out
}

/// Populate `row_index` from every frame `reader` yields: intern each entry
/// (resource ++ scope ++ record), feed the per-row columns and the row `ts`, and
/// accumulate then attach the global typed schema tree. Shared by file indexing
/// ([`index_logs_dir`]) and chunk indexing ([`index_logs_range`]) so both
/// produce byte-identical chunks from the same frames — only the output sink differs.
fn populate_row_index(
    reader: &mut wal::Reader,
    row_index: &mut RowIndex<'_>,
    metrics: &Metrics,
) -> Result<SfstStats, Error> {
    check_payload_format(reader, ng_flatten::LOG_FRAME_PAYLOAD_FORMAT)?;
    let mut stats = SfstStats::default();
    let mut kv = String::new();
    // Accumulates the global typed schema tree across frames; attached as the
    // on-disk field descriptor (`Metadata.tree`) at the end. Interning still
    // renders `key=value` from the per-frame paths (identical strings), so
    // merge_tree's local→global map is unused here.
    let mut flattener = ng_flatten::Flattener::new();

    // Per-row columns accumulated in insertion order, parallel to the rows fed
    // to `row_index.row(...)`. Stored as the optional SFST column chunks
    // (`OBTS`/`TRCE`/`SPAN`/`FLAG`/`DRAC`), not FST facets. trace_id/span_id
    // are never interned — columns only (see `ng_flatten::flatten_record`).
    // Ingest normalization validated id lengths (16/8 or empty) and the
    // flattener mapped absent/malformed ids to the all-zero `UNSET` typed id;
    // the pushes below are byte copies of those already-typed ids.
    let mut observed_ts: Vec<i64> = Vec::new();
    let mut trace_ids = TraceIds::default();
    let mut span_ids = SpanIds::default();
    let mut flags: Vec<u32> = Vec::new();
    let mut dropped_attrs: Vec<u32> = Vec::new();

    loop {
        let frame = {
            let _t = metrics.scope("read");
            match reader.next_frame()? {
                Some(frame) => frame,
                None => break,
            }
        };
        stats.frames += 1;
        metrics.add_frames(1);
        metrics.add_bytes(frame.data.len() as u64);

        let flattened: FlattenedLogRequest = {
            let _t = metrics.scope("deserialize");
            decode_log_frame(frame.data).map_err(|err| Error::BincodeDecode {
                frame: stats.frames,
                err,
            })?
        };

        let _t = metrics.scope("fill");
        let tree = &flattened.tree;
        // Intern this frame's tree into the global tree (indexing-only; the map
        // is unused — paths below render identically from the per-frame tree).
        let _ = flattener.merge_tree(tree);
        // Resolve each node's path once per frame (records reuse the same nodes).
        let paths: Vec<String> = (0..tree.len() as NodeId).map(|id| tree.path(id)).collect();

        // Collect resource, scope and record tokens
        let mut tokens: Vec<KvSlot> = Vec::new();

        let mut records = 0u64;
        for rg in &flattened.resources {
            // Intern resource attrs once per group and reuse across its records,
            // instead of re-probing them for every record.
            let resource_tokens =
                intern_entries(row_index, &rg.resource, &paths, &mut kv, &mut stats);

            tokens.clear();
            tokens.extend_from_slice(&resource_tokens);

            for sg in &rg.scopes {
                let scope_tokens =
                    intern_entries(row_index, &sg.scope, &paths, &mut kv, &mut stats);
                tokens.extend_from_slice(&scope_tokens);

                for record in &sg.records {
                    records += 1;

                    let record_tokens =
                        intern_entries(row_index, &record.entries, &paths, &mut kv, &mut stats);
                    tokens.truncate(resource_tokens.len() + scope_tokens.len());
                    tokens.extend_from_slice(&record_tokens);

                    // ts resolved at ingest (time/observed/clock); always concrete.
                    row_index.row(record.ts, &tokens);

                    // Per-row columns, one value pushed per row (parallel to the
                    // row just fed) so they stay aligned for the write-time remap.
                    observed_ts.push(record.observed_ts);
                    // Convert the flattened id (already a typed, fixed-width
                    // ng_flatten id) to the sfst column id — a byte copy across
                    // the crate boundary (ng-flatten has no sfst dep).
                    trace_ids.push(TraceId::from(*record.trace_id.as_bytes()));
                    span_ids.push(SpanId::from(*record.span_id.as_bytes()));
                    flags.push(record.flags);
                    dropped_attrs.push(record.dropped_attributes_count);
                }

                tokens.truncate(resource_tokens.len());
            }
        }
        stats.records += records;
        metrics.add_records(records);
    }

    // Persist the global typed schema tree as the on-disk field descriptor. The
    // writer fills each leaf's cardinality/tier from the per-field stats.
    row_index.tree = Some(to_sfst_tree(&flattener.into_tree()));

    // Hand the accumulated per-row columns to the writer: Phase 2 reorders
    // each present column to chronological order and writes its chunk. This
    // pipeline supplies all five, one value per row (so lengths equal the row
    // count and align with the rows fed to `row_index.row(...)`); the columns
    // are independently optional at the format level — this caller fills them all.
    row_index.observed_timestamps = Some(ObservedTimestamps(observed_ts));
    row_index.trace_ids = Some(trace_ids);
    row_index.span_ids = Some(span_ids);
    row_index.flags = Some(Flags(flags));
    row_index.dropped_attribute_counts = Some(DroppedAttributeCounts(dropped_attrs));

    metrics.set_incomplete_tail(reader.incomplete_tail());
    Ok(stats)
}

/// Refuse to decode a WAL whose header names a different frame codec, before
/// the first frame decode — a mismatched file fails with the format ids
/// instead of a bincode error or a silent mis-decode.
fn check_payload_format(reader: &wal::Reader, expected: u16) -> Result<(), Error> {
    let found = reader.header().payload_format;
    if found != expected {
        return Err(Error::PayloadFormat { found, expected });
    }
    Ok(())
}

/// Index the flattened **logs** WAL in `flat_dir` into an SFST file at
/// `out_path` (the `ng-index` binary's entry point). Single pass; phases
/// timed: `read` / `deserialize` / `fill` / `write`.
pub fn index_logs_dir(
    flat_dir: &Path,
    out_path: &Path,
    metrics: &Metrics,
) -> Result<SfstStats, Error> {
    let path = sole_wal_file(flat_dir)?;
    let mut reader = wal::Reader::open(&path)?;
    // The WAL header carries the authoritative identity blob the ingestor wrote;
    // it becomes the SFST summary's content_meta verbatim.
    let content_meta = reader.header().content_meta.clone();
    let arena = Bump::new();
    let mut row_index = RowIndex::new(&arena, CARDINALITY_THRESHOLD);
    let stats = populate_row_index(&mut reader, &mut row_index, metrics)?;
    let _t = metrics.scope("write");
    IndexWriter::write_file(&row_index, out_path, content_meta)?;
    Ok(stats)
}

/// Index a single flattened WAL **file** (not a directory) into an SFST file,
/// returning the registry-facing `sfst::Summary` + the written file size. The
/// production entry point of indexing a closed WAL file, which `otel-ledger` calls
/// with a concrete WAL path.
/// Same typed tree + per-row columns as [`index_logs_dir`]; it just skips the
/// `sole_wal_file` directory probe.
pub fn index_logs_file(
    wal_path: &Path,
    out_path: &Path,
    metrics: &Metrics,
) -> Result<(sfst::Summary, u64), Error> {
    let mut reader = wal::Reader::open(wal_path)?;
    let content_meta = reader.header().content_meta.clone();
    let arena = Bump::new();
    let mut row_index = RowIndex::new(&arena, CARDINALITY_THRESHOLD);
    populate_row_index(&mut reader, &mut row_index, metrics)?;
    let _t = metrics.scope("write");
    let (summary, _metadata) = IndexWriter::write_file(&row_index, out_path, content_meta)?;
    let size = std::fs::metadata(out_path)?.len();
    Ok((summary, size))
}

/// Index a chunk: an **in-memory** SFST over a frame-aligned `range` of an active
/// flattened WAL, returning its `sfst::Summary` plus the serialized bytes (openable
/// with `sfst::IndexReader::open`). The in-memory counterpart of [`index_logs_dir`] —
/// on-query chunk indexing over an active WAL's durable-unindexed prefix. Reads only
/// the frames in `range` via `wal::Reader::open_range` (see `wal::FrameRange` for the
/// frame-boundary / durable-prefix soundness checks); the typed tree + per-row
/// columns are identical to file indexing, so the chunks are byte-identical to an
/// indexed file over the same frames. The caller cross-checks `summary.record_count`
/// against the expected count to detect a truncated prefix (the check `open_range`
/// defers).
pub fn index_logs_range(
    wal_path: &Path,
    range: wal::FrameRange,
) -> Result<(sfst::Summary, Vec<u8>), Error> {
    let mut reader = wal::Reader::open_range(wal_path, range)?;
    let content_meta = reader.header().content_meta.clone();
    let arena = Bump::new();
    let mut row_index = RowIndex::new(&arena, CARDINALITY_THRESHOLD);
    populate_row_index(&mut reader, &mut row_index, &Metrics::new())?;
    let cursor = std::io::Cursor::new(Vec::new());
    let (cursor, summary, _metadata) = IndexWriter::write_into(&row_index, cursor, content_meta)?;
    Ok((summary, cursor.into_inner()))
}

/// The **traces** counterpart of [`index_logs_range`]: an in-memory SFST over a
/// frame-aligned `range` of an active flattened-traces WAL — on-query chunk
/// indexing over the durable-unindexed prefix. Same typed tree + span per-row
/// columns (+ TIDX/TBLM) as [`index_traces_file`], so the chunks are
/// byte-identical to an indexed file over the same frames. The caller
/// cross-checks `summary.record_count` against the expected count to detect a
/// truncated prefix (the check `open_range` defers).
pub fn index_traces_range(
    wal_path: &Path,
    range: wal::FrameRange,
) -> Result<(sfst::Summary, Vec<u8>), Error> {
    let mut reader = wal::Reader::open_range(wal_path, range)?;
    let content_meta = reader.header().content_meta.clone();
    let arena = Bump::new();
    let mut row_index = RowIndex::new(&arena, CARDINALITY_THRESHOLD);
    populate_trace_row_index(&mut reader, &mut row_index, &Metrics::new())?;
    let cursor = std::io::Cursor::new(Vec::new());
    let (cursor, summary, _metadata) = IndexWriter::write_into(&row_index, cursor, content_meta)?;
    Ok((summary, cursor.into_inner()))
}

/// The traces analog of `populate_row_index`: decode `FlattenedTraceRequest` frames,
/// intern each span's entries (resource ++ scope ++ span), feed one row per span keyed
/// on the span's start `ts`, and accumulate the span per-row columns — `trace_id`,
/// `span_id`, `parent_span_id`, `duration`, `flags`, `dropped_attributes_count`. There
/// is no `observed_ts` (spans have none). Sets `write_trace_id_index` so the writer
/// writes the `TIDX` index from the chronological `trace_id` column. Span entries
/// carry ingest-filled hashes (see `ng-ingest::write_trace_request`), so the interner
/// fast path is safe here.
fn populate_trace_row_index(
    reader: &mut wal::Reader,
    row_index: &mut RowIndex<'_>,
    metrics: &Metrics,
) -> Result<SfstStats, Error> {
    check_payload_format(reader, ng_flatten::TRACE_FRAME_PAYLOAD_FORMAT)?;
    let mut stats = SfstStats::default();
    let mut kv = String::new();
    let mut flattener = ng_flatten::Flattener::new();

    // The producer-side storage keys the rollup captures by: this crate family
    // defines them via the flattener, and sfsq's query vocabulary mirrors them
    // (the tail/file parity test `sfsq/tests/traces_rollup_tail.rs` keeps both
    // honest).
    const ROLLUP_SERVICE_KEY: &str = "resource.attributes.service.name";
    const ROLLUP_NAME_KEY: &str = "name";
    const ROLLUP_KIND_RAW_KEY: &str = "_kind";
    const ROLLUP_STATUS_KEY: &str = "status.code";

    let mut rollup = sfst::TraceRollupRows::new();
    let mut trace_ids = TraceIds::default();
    let mut span_ids = SpanIds::default();
    let mut parent_span_ids = ParentSpanIds::default();
    let mut durations: Vec<i64> = Vec::new();
    let mut flags: Vec<u32> = Vec::new();
    let mut dropped_attrs: Vec<u32> = Vec::new();
    let mut events = sfst::EventRows::new();
    let mut links = sfst::LinkRows::new();
    // Reused per-event/per-link attr slot buffer (see the span loop).
    let mut attr_scratch: Vec<KvSlot> = Vec::new();

    loop {
        let frame = {
            let _t = metrics.scope("read");
            match reader.next_frame()? {
                Some(frame) => frame,
                None => break,
            }
        };
        stats.frames += 1;
        metrics.add_frames(1);
        metrics.add_bytes(frame.data.len() as u64);

        let flattened: ng_flatten::FlattenedTraceRequest = {
            let _t = metrics.scope("deserialize");
            ng_flatten::decode_trace_frame(frame.data).map_err(|err| Error::BincodeDecode {
                frame: stats.frames,
                err,
            })?
        };

        let _t = metrics.scope("fill");
        let tree = &flattened.tree;
        let _ = flattener.merge_tree(tree);
        let paths: Vec<String> = (0..tree.len() as NodeId).map(|id| tree.path(id)).collect();

        // Resolve the rollup capture keys to this frame's NodeIds ONCE —
        // the per-span capture below compares node ids, not path strings.
        let node_of = |key: &str| -> Option<NodeId> {
            (0..tree.len() as NodeId).find(|&id| paths[id as usize] == key)
        };
        let service_node = node_of(ROLLUP_SERVICE_KEY);
        let name_node = node_of(ROLLUP_NAME_KEY);
        let kind_node = node_of(ROLLUP_KIND_RAW_KEY);
        let status_node = node_of(ROLLUP_STATUS_KEY);

        let mut tokens: Vec<KvSlot> = Vec::new();
        let mut records = 0u64;
        for rg in &flattened.resources {
            let resource_tokens =
                intern_entries(row_index, &rg.resource, &paths, &mut kv, &mut stats);
            // The rollup's root service ref: the resource group's
            // `service.name` slot, constant across its spans.
            let service_slot = service_node.and_then(|n| {
                rg.resource
                    .iter()
                    .position(|e| e.node == n)
                    .map(|i| resource_tokens[i])
            });
            tokens.clear();
            tokens.extend_from_slice(&resource_tokens);

            for sg in &rg.scopes {
                let scope_tokens =
                    intern_entries(row_index, &sg.scope, &paths, &mut kv, &mut stats);
                tokens.extend_from_slice(&scope_tokens);

                for span in &sg.spans {
                    records += 1;

                    // Span entries intern straight into the row token list (no
                    // per-span Vec); the truncate re-establishes the shared
                    // resource+scope prefix.
                    tokens.truncate(resource_tokens.len() + scope_tokens.len());
                    intern_entries_into(
                        row_index,
                        &span.entries,
                        &paths,
                        &mut kv,
                        &mut stats,
                        &mut tokens,
                    );

                    // Events/links: their name/attr entries intern like any row
                    // token (searchable via the tiers) AND register in the
                    // structure accumulators, which reference the same slots —
                    // grouping/order/per-item scalars for the EVNB/LNKB chunks.
                    // `attr_scratch` is reused per item (no per-event/link Vec).
                    for ev in &span.events {
                        let name_slot =
                            intern_one(row_index, &ev.name, &paths, &mut kv, &mut stats);
                        attr_scratch.clear();
                        intern_entries_into(
                            row_index,
                            &ev.attributes,
                            &paths,
                            &mut kv,
                            &mut stats,
                            &mut attr_scratch,
                        );
                        tokens.push(name_slot);
                        tokens.extend_from_slice(&attr_scratch);
                        events.push_event(
                            ev.time_unix_nano,
                            ev.dropped_attributes_count,
                            name_slot,
                            &attr_scratch,
                        );
                    }
                    for link in &span.links {
                        attr_scratch.clear();
                        intern_entries_into(
                            row_index,
                            &link.attributes,
                            &paths,
                            &mut kv,
                            &mut stats,
                            &mut attr_scratch,
                        );
                        tokens.extend_from_slice(&attr_scratch);
                        links.push_link(
                            sfst::TraceId::from(*link.trace_id.as_bytes()),
                            sfst::SpanId::from(*link.span_id.as_bytes()),
                            link.flags,
                            link.dropped_attributes_count,
                            &link.trace_state,
                            &attr_scratch,
                        );
                    }

                    // ts = start_time, normalized at ingest (always concrete).
                    row_index.row(span.ts, &tokens);

                    // Per-row advances share one iteration — row() above,
                    // then events/links end_row here, the rollup fold and
                    // column pushes below — so every parallel structure
                    // advances exactly once per span and stays aligned.
                    events.end_row(span.dropped_events_count);
                    links.end_row(span.dropped_links_count);

                    // The trace rollup folds this span: name/raw-kind/status
                    // captured by storage key from the just-interned span
                    // entries (tokens[base + j] is span.entries[j]'s slot).
                    // FIRST matching entry wins per facet — every evaluation
                    // path (span_field / the tail fold / canonical
                    // materialization) takes the first, so a crafted
                    // multi-valued frame cannot make the recorded facets
                    // diverge from the evaluated ones. `name` locks on the
                    // first entry, `kind` on the first Int-valued one,
                    // `status` on the first of any type; the finer nuances
                    // are unreachable from ingest because the flattener emits
                    // `_kind` only as Int and `status.code` only as Str
                    // (ng-flatten common.rs). Honest OTLP spans carry each of
                    // these exactly once.
                    {
                        let base = resource_tokens.len() + scope_tokens.len();
                        let mut name_slot = None;
                        let mut kind = None;
                        let mut is_error = None;
                        for (j, e) in span.entries.iter().enumerate() {
                            if Some(e.node) == name_node {
                                if name_slot.is_none() {
                                    name_slot = Some(tokens[base + j]);
                                }
                            } else if Some(e.node) == kind_node {
                                if kind.is_none() {
                                    if let ng_flatten::Value::Int(k) = &e.value {
                                        kind = Some(*k as i32);
                                    }
                                }
                            } else if Some(e.node) == status_node && is_error.is_none() {
                                is_error = Some(matches!(&e.value,
                                    ng_flatten::Value::Str(s) if s == "ERROR"));
                            }
                        }
                        let kind = kind.unwrap_or(0);
                        let is_error = is_error.unwrap_or(false);
                        // An empty/malformed parent id normalized to the
                        // all-zero UNSET at ingest — the typed check IS the
                        // OTLP root convention.
                        let parent = SpanId::from(*span.parent_span_id.as_bytes());
                        rollup.record_span(
                            TraceId::from(*span.trace_id.as_bytes()),
                            SpanId::from(*span.span_id.as_bytes()),
                            parent.is_unset(),
                            span.ts,
                            span.duration,
                            kind,
                            is_error,
                            service_slot,
                            name_slot,
                        );
                    }

                    // Per-row span columns, one value per row (parallel to the row
                    // just fed) so they stay aligned for the write-time remap. Ids
                    // are byte-copied from the typed ng_flatten ids to the sfst ones.
                    trace_ids.push(TraceId::from(*span.trace_id.as_bytes()));
                    span_ids.push(SpanId::from(*span.span_id.as_bytes()));
                    parent_span_ids.push(SpanId::from(*span.parent_span_id.as_bytes()));
                    durations.push(span.duration);
                    flags.push(span.flags);
                    dropped_attrs.push(span.dropped_attributes_count);
                }

                tokens.truncate(resource_tokens.len());
            }
        }
        stats.records += records;
        metrics.add_records(records);
    }

    row_index.tree = Some(to_sfst_tree(&flattener.into_tree()));
    row_index.trace_ids = Some(trace_ids);
    row_index.span_ids = Some(span_ids);
    row_index.parent_span_ids = Some(parent_span_ids);
    row_index.durations = Some(Durations(durations));
    row_index.flags = Some(Flags(flags));
    row_index.dropped_attribute_counts = Some(DroppedAttributeCounts(dropped_attrs));
    // Spans turn the index on: the writer writes TIDX from the chronological TRCE.
    row_index.write_trace_id_index = true;
    // ...and the per-file trace-id bloom derived from it (skipped by the
    // writer when no set trace id exists).
    row_index.write_trace_id_bloom = true;
    // Event/link structures only when they carry information (≥1 item or a
    // nonzero span-level dropped count) — an all-empty accumulator writes no chunk.
    row_index.events = events.is_meaningful().then_some(events);
    row_index.links = links.is_meaningful().then_some(links);
    // The trace rollup, same is-meaningful rule (an empty rollup — an
    // all-UNSET-trace-id file — writes no chunk).
    row_index.trace_rollup = rollup.is_meaningful().then_some(rollup);

    metrics.set_incomplete_tail(reader.incomplete_tail());
    Ok(stats)
}

/// Index a single flattened **traces** WAL file into an SFST file — the traces
/// analog of [`index_logs_file`]. Populates the span per-row columns and writes the
/// `trace_id` index; returns the `sfst::Summary` + written file size.
pub fn index_traces_file(
    wal_path: &Path,
    out_path: &Path,
    metrics: &Metrics,
) -> Result<(sfst::Summary, u64), Error> {
    let mut reader = wal::Reader::open(wal_path)?;
    let content_meta = reader.header().content_meta.clone();
    let arena = Bump::new();
    let mut row_index = RowIndex::new(&arena, CARDINALITY_THRESHOLD);
    populate_trace_row_index(&mut reader, &mut row_index, metrics)?;
    let _t = metrics.scope("write");
    let (summary, _metadata) = IndexWriter::write_file(&row_index, out_path, content_meta)?;
    let size = std::fs::metadata(out_path)?.len();
    Ok((summary, size))
}

/// The profiles analog of `populate_trace_row_index`: decode
/// `FlattenedProfileRequest` frames, intern each sample's entries (resource ++
/// scope ++ sample), feed one row per sample keyed on the sample's `ts`, and
/// accumulate the sample per-row columns — `value`, `stack_id`, and the linked
/// `trace_id`/`span_id`. Every frame's stack dictionary merges into one
/// per-file dictionary: a stack id is a content hash, so the same stack in two
/// frames is the same entry.
fn populate_profile_row_index(
    reader: &mut wal::Reader,
    row_index: &mut RowIndex<'_>,
    metrics: &Metrics,
) -> Result<SfstStats, Error> {
    // The current codec, or the previous one (frames without a source
    // file): WAL files written before the upgrade are still indexed.
    let payload_format = reader.header().payload_format;
    if !ng_flatten::profile_frame_format_supported(payload_format) {
        return Err(Error::PayloadFormat {
            found: payload_format,
            expected: ng_flatten::PROFILE_FRAME_PAYLOAD_FORMAT,
        });
    }
    let mut stats = SfstStats::default();
    let mut kv = String::new();
    let mut flattener = ng_flatten::Flattener::new();

    let mut values: Vec<i64> = Vec::new();
    let mut stack_ids = StackIds::default();
    let mut trace_ids = TraceIds::default();
    let mut span_ids = SpanIds::default();
    let mut stacks = sfst::StackDictionaryBuilder::default();

    loop {
        let frame = {
            let _t = metrics.scope("read");
            match reader.next_frame()? {
                Some(frame) => frame,
                None => break,
            }
        };
        stats.frames += 1;
        metrics.add_frames(1);
        metrics.add_bytes(frame.data.len() as u64);

        let flattened: ng_flatten::FlattenedProfileRequest = {
            let _t = metrics.scope("deserialize");
            ng_flatten::decode_profile_frame(frame.data, payload_format).map_err(|err| {
                Error::BincodeDecode {
                    frame: stats.frames,
                    err,
                }
            })?
        };

        let _t = metrics.scope("fill");
        let tree = &flattened.tree;
        let _ = flattener.merge_tree(tree);
        let paths: Vec<String> = (0..tree.len() as NodeId).map(|id| tree.path(id)).collect();

        // Merge this frame's stacks into the file's dictionary, resolving
        // each frame index to its `(name, kind, source file)` strings — the
        // positions are frame-local, the strings and the id are not. A frame index the
        // frame's own dictionary lacks is skipped, as the flattener's id hash
        // skips it. A stack an earlier frame already added is ignored.
        for stack in &flattened.stacks.stacks {
            stacks.add_with_files(
                stack.id,
                stack
                    .frames
                    .iter()
                    .filter_map(|&f| flattened.stacks.frame(f)),
            );
        }

        let mut tokens: Vec<KvSlot> = Vec::new();
        let mut records = 0u64;
        for rg in &flattened.resources {
            let resource_tokens =
                intern_entries(row_index, &rg.resource, &paths, &mut kv, &mut stats);
            tokens.clear();
            tokens.extend_from_slice(&resource_tokens);

            for sg in &rg.scopes {
                let scope_tokens =
                    intern_entries(row_index, &sg.scope, &paths, &mut kv, &mut stats);
                tokens.extend_from_slice(&scope_tokens);

                for sample in &sg.samples {
                    records += 1;

                    // Sample entries intern straight into the row token list;
                    // the truncate re-establishes the shared resource+scope
                    // prefix.
                    tokens.truncate(resource_tokens.len() + scope_tokens.len());
                    intern_entries_into(
                        row_index,
                        &sample.entries,
                        &paths,
                        &mut kv,
                        &mut stats,
                        &mut tokens,
                    );

                    // ts resolved at ingest (sample/profile/clock); always concrete.
                    row_index.row(sample.ts, &tokens);

                    // Per-row sample columns, one value per row (parallel to
                    // the row just fed) so they stay aligned for the
                    // write-time remap.
                    values.push(sample.value);
                    stack_ids.push(StackId::from_u64(sample.stack_id));
                    trace_ids.push(TraceId::from(*sample.trace_id.as_bytes()));
                    span_ids.push(SpanId::from(*sample.span_id.as_bytes()));
                }

                tokens.truncate(resource_tokens.len());
            }
        }
        stats.records += records;
        metrics.add_records(records);
    }

    row_index.tree = Some(to_sfst_tree(&flattener.into_tree()));
    row_index.values = Some(Values(values));
    row_index.stack_ids = Some(stack_ids);
    // A sample's link to a span is optional and most profilers never set it:
    // the id columns are written (both, row-aligned) only when some sample of
    // the file is linked, so an unlinked file carries no all-zero columns.
    if trace_ids.any_set() || span_ids.any_set() {
        row_index.trace_ids = Some(trace_ids);
        row_index.span_ids = Some(span_ids);
    }
    // The writer skips the chunk when the dictionary is empty (no rows).
    row_index.stack_dictionary = Some(stacks.finish());

    metrics.set_incomplete_tail(reader.incomplete_tail());
    Ok(stats)
}

/// Index a single flattened **profiles** WAL file into an SFST file — the
/// profiles analog of [`index_traces_file`]. Populates the sample per-row
/// columns and the stack dictionary; returns the `sfst::Summary` + written
/// file size.
pub fn index_profiles_file(
    wal_path: &Path,
    out_path: &Path,
    metrics: &Metrics,
) -> Result<(sfst::Summary, u64), Error> {
    let mut reader = wal::Reader::open(wal_path)?;
    let content_meta = reader.header().content_meta.clone();
    let arena = Bump::new();
    let mut row_index = RowIndex::new(&arena, CARDINALITY_THRESHOLD);
    populate_profile_row_index(&mut reader, &mut row_index, metrics)?;
    let _t = metrics.scope("write");
    let (summary, _metadata) = IndexWriter::write_file(&row_index, out_path, content_meta)?;
    let size = std::fs::metadata(out_path)?.len();
    Ok((summary, size))
}

/// The **profiles** counterpart of [`index_traces_range`]: an in-memory SFST
/// over a frame-aligned `range` of an active flattened-profiles WAL — on-query
/// chunk indexing over the durable-unindexed prefix. Same typed tree, sample
/// per-row columns and stack dictionary as [`index_profiles_file`], so the
/// chunks are byte-identical to an indexed file over the same frames. The
/// caller cross-checks `summary.record_count` against the expected count to
/// detect a truncated prefix (the check `open_range` defers).
pub fn index_profiles_range(
    wal_path: &Path,
    range: wal::FrameRange,
) -> Result<(sfst::Summary, Vec<u8>), Error> {
    let mut reader = wal::Reader::open_range(wal_path, range)?;
    let content_meta = reader.header().content_meta.clone();
    let arena = Bump::new();
    let mut row_index = RowIndex::new(&arena, CARDINALITY_THRESHOLD);
    populate_profile_row_index(&mut reader, &mut row_index, &Metrics::new())?;
    let cursor = std::io::Cursor::new(Vec::new());
    let (cursor, summary, _metadata) = IndexWriter::write_into(&row_index, cursor, content_meta)?;
    Ok((summary, cursor.into_inner()))
}

#[cfg(test)]
mod tests {
    use super::*;
    use ng_flatten::flatten_log_request;
    use opentelemetry_proto::tonic::collector::logs::v1::ExportLogsServiceRequest;
    use opentelemetry_proto::tonic::common::v1::{
        AnyValue, ArrayValue, KeyValue, KeyValueList, any_value::Value as Av,
    };
    use opentelemetry_proto::tonic::logs::v1::{LogRecord, ResourceLogs, ScopeLogs};

    /// One record with a nested kvlist (`obj.inner`) and an array (`tags[]`) —
    /// exercises both `Field` and `ArrayElem` steps in the two `path()` renderers.
    fn nested_request() -> ExportLogsServiceRequest {
        let any = |v| Some(AnyValue { value: Some(v) });
        let rec = LogRecord {
            time_unix_nano: 1_700_000_000_000_000_000,
            attributes: vec![
                KeyValue {
                    key: "obj".into(),
                    value: any(Av::KvlistValue(KeyValueList {
                        values: vec![KeyValue {
                            key: "inner".into(),
                            value: any(Av::IntValue(1)),
                            key_strindex: 0,
                        }],
                    })),
                    key_strindex: 0,
                },
                KeyValue {
                    key: "tags".into(),
                    value: any(Av::ArrayValue(ArrayValue {
                        values: vec![AnyValue {
                            value: Some(Av::StringValue("a".into())),
                        }],
                    })),
                    key_strindex: 0,
                },
            ],
            ..Default::default()
        };
        ExportLogsServiceRequest {
            resource_logs: vec![ResourceLogs {
                scope_logs: vec![ScopeLogs {
                    log_records: vec![rec],
                    ..Default::default()
                }],
                ..Default::default()
            }],
        }
    }

    /// `to_sfst_tree` preserves node ids and structure, so the format crate's
    /// `path()` must render every node identically to `ng_flatten`'s. This pins
    /// the two duplicated renderers against a divergence that would silently
    /// drop a field from the reader's derived field table.
    #[test]
    fn sfst_and_ng_flatten_path_renderers_agree() {
        let (flattened, _) = flatten_log_request(nested_request());
        let ng_tree = &flattened.tree;
        let sfst_tree = to_sfst_tree(ng_tree);

        assert_eq!(
            sfst_tree.len(),
            ng_tree.len(),
            "node count must be preserved"
        );
        assert!(
            ng_tree.len() > 3,
            "fixture should produce a non-trivial tree"
        );
        let mut saw_array = false;
        for id in 0..ng_tree.len() as NodeId {
            let expected = ng_tree.path(id);
            saw_array |= expected.contains("[]");
            assert_eq!(sfst_tree.path(id), expected, "path mismatch at node {id}");
        }
        assert!(saw_array, "fixture must exercise an ArrayElem ([]) step");
    }

    /// A hash collision must NOT alias distinct strings. Two entries carry different
    /// values but the same (adversarially equal) precomputed hash; `intern_entries`
    /// must re-check the string on the `lookup_hash` hit and intern them separately.
    /// Without the re-check, the second would silently take the first's slot.
    #[test]
    fn intern_entries_rechecks_string_on_hash_collision() {
        use ng_flatten::Value;

        let arena = Bump::new();
        let mut ri = RowIndex::new(&arena, CARDINALITY_THRESHOLD);
        let paths = vec!["k".to_string()];
        let entries = vec![
            Entry {
                node: 0,
                value: Value::Int(1),
                hash: 42,
            },
            Entry {
                node: 0,
                value: Value::Int(2),
                hash: 42,
            }, // distinct value, same hash
        ];
        let mut kv = String::new();
        let mut stats = SfstStats::default();
        let tokens = intern_entries(&mut ri, &entries, &paths, &mut kv, &mut stats);

        assert_ne!(
            tokens[0], tokens[1],
            "colliding-hash distinct strings must not alias to one slot"
        );
        assert_eq!(ri.resolve(tokens[0]), "k=1");
        assert_eq!(ri.resolve(tokens[1]), "k=2");
        // First is a genuine miss; second hit the hash but failed the string re-check.
        assert_eq!((stats.hits, stats.misses), (0, 2));
    }
}
