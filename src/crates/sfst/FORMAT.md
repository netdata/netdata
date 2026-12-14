# SFST File Format

SFST is the on-disk format for one index file. Each file holds the
indexed contents of one content stream (the producer's partition,
opaque to this crate) and is written from one WAL file by this
crate's `IndexWriter`. The container is chunk-based with
a `chunk-file` table of contents; every chunk has a 4-byte id naming
its role.

This document defines the on-disk shape — the bytes, the chunk ids,
and the schema of each chunk's payload. Producers (the indexer) and
consumers (the query reader) sit on top of this format and are out of
scope here.

Normative sources (the code this document restates): the container
`src/crates/chunk-file/src/{lib.rs,container.rs}`; the crate constants
and chunk ids `src/crates/sfst/src/lib.rs`; the writer
`src/crates/sfst/src/{writer.rs,index_writer.rs}`; the readers
`src/crates/sfst/src/{reader.rs,index_reader.rs,index_reader/session.rs}`;
payload types `src/crates/sfst/src/schema.rs`; the trace chunks
`src/crates/sfst/src/{trace_index.rs,trace_bloom.rs,span_extras.rs,trace_rollup.rs}`;
the profile stack dictionary `src/crates/sfst/src/stack_dictionary.rs`;
the in-tree producer `src/crates/ng-index/src/indexing.rs`.

---

## File Layout

    ┌───────────────────────────────────────────────┐
    │  Header                       (12 bytes)      │
    ├───────────────────────────────────────────────┤
    │  TOC                          (chunk-file)    │
    │    12 × (num_chunks + 1) bytes                │
    ├───────────────────────────────────────────────┤
    │  Chunk bodies                                 │
    │    Concatenated in TOC order. Each body is    │
    │    <payload bytes> <crc32 u32 LE>.            │
    └───────────────────────────────────────────────┘

The TOC immediately follows the header. Chunk bodies follow the TOC in
the same order their entries appear in it. Readers look chunks up by
id through the TOC and must not assume a positional layout.

Every chunk body carries a trailing crc32 (`crc32fast`,
i.e. IEEE) computed over the payload bytes — the stored (compressed)
form, excluding the 4-byte CRC itself. The TOC's per-chunk span covers
`payload_len + 4`. Readers verify the CRC on every chunk access and
reject a mismatching chunk with `Error::CorruptIndex`. This framing
(header + TOC + per-chunk CRC) is the shared
`chunk_file::container` format, also used by the otel catalog
(magic `NCAT`).

---

## Header

    Offset  Size  Field        Encoding
    ──────  ────  ───────────  ────────────────────────
    0       4     magic        ASCII "SFST"
    4       4     version      u32 little-endian
    8       4     num_chunks   u32 little-endian

A reader rejects:

- any other magic with `Error::InvalidMagic`,
- any other version with `Error::UnsupportedVersion`,
- a file shorter than 12 bytes with `Error::FileTooShort`,
- a `num_chunks` of 0 with `Error::Toc` — both container writers
  refuse to produce a chunkless file, so zero here is corruption,
- a `num_chunks` value that exceeds the file body's plausible
  maximum (each TOC entry is at least 12 bytes) with `Error::Toc` —
  defense-in-depth against a corrupted header.

`num_chunks` is the number of chunk bodies between the TOC and EOF.
The TOC carries one entry per chunk plus a trailing sentinel.

---

## Table of Contents

A `chunk_file::Toc`. Each entry is 12 bytes:

    Bytes  Field
    ─────  ─────────────────────────────
    0..4   chunk id ([u8; 4])
    4..12  body offset within file (u64 LE)

Offsets are absolute within the file. The TOC has `num_chunks + 1`
entries. The final entry is a sentinel (`id = [0; 4]`) whose offset is
EOF; chunk sizes are computed as the delta between an entry's offset
and the next entry's offset.

TOC parse is validating, not blind: every offset must be in bounds and
strictly increasing, the first chunk must start past the TOC itself,
no chunk id may repeat, and the zero id is reserved for the sentinel.
A TOC that survives parse is layout-sound; the CRC then guards each
body.

Chunk ids are 4 bytes. A producer must not emit the same id twice.

---

## Chunk Ids

Every chunk in the file uses one of the ids below. Singleton ids
identify a single chunk; indexed ids encode the chunk's position
within its tier in the trailing bytes.

    Id          Payload                                       Required?
    ──────────  ────────────────────────────────────────────  ──────────
    "SUMR"      Summary                                       No (always emitted)
    "META"      Metadata                                      No (always emitted)
    "TIMS"      Vec<i64>  (per-log nanosecond timestamps)     Yes
    "PRIM"      PrefixMap<BitmapValue>                        Yes
    "OBTS"      Vec<i64>  (per-row observed timestamps)       No (per-row column)
    "TRCE"      16-byte arena (per-row trace ids)             No (per-row column)
    "SPAN"      8-byte arena (per-row span ids)               No (per-row column)
    "FLAG"      Vec<u32>  (per-row LogRecord.flags)           No (per-row column)
    "DRAC"      Vec<u32>  (per-row dropped_attributes_count)  No (per-row column)
    "PSPN"      8-byte arena (per-row parent_span_id)         No (per-row column)
    "DURN"      Vec<i64>  (per-row span duration, ns)         No (per-row column)
    "PVAL"      Vec<i64>  (per-row profile sample value)      No (per-row column)
    "PSTK"      8-byte arena (per-row profile stack ids)      No (per-row column)
    "TIDX"      TraceIdIndex  (trace_id fanout + sort permutation)  No (optional)
    "TBLM"      TraceIdBloom  (per-file trace-id bloom filter)  No (optional)
    "EVNB"      EventIndex  (per-row span event structure)    No (optional)
    "LNKB"      LinkIndex  (per-row span link structure)      No (optional)
    "TRSU"      TraceRollup  (per-file trace rollup rows)      No (optional)
    "TRSS"      TraceRollupStats  (per-row rollup stats)      No (optional)
    "PDIC"      StackDictionary  (per-file profile call stacks)  No (optional)
    "PSRC"      FrameSources  (source file per PDIC frame)     No (optional)
    "MF{hi}{lo}" PrefixMap<BitmapValue>  (mid-card field)     No (one per mid field)
    "HF{hi}{lo}" HighField  (high-card field, columnar SoA)   No (one per high field)
    "SB0{N}"    StreamBatch  (stream-batch N, fixed-width arena)  Yes (at least 1)

The per-row column chunks
(`OBTS`/`TRCE`/`SPAN`/`FLAG`/`DRAC`/`PSPN`/`DURN`/`PVAL`/`PSTK`) are
**independently optional** — a file carries any subset, or none — and live in
the **cold region after `PRIM`**, so a query decodes a column only on demand.
`PSPN` (parent span id, 8-byte arena like `SPAN`; all-zero = root) and `DURN`
(span duration in ns) are the **traces** signal's columns, and `OBTS` is
logs-only (spans have no observed time); `trace_id`/`span_id`/`flags`/`DRAC`
are written by both signals. `PVAL` (the sample's value, in the unit its
`profile.unit` facet names) and `PSTK` (the id of the sample's call stack, an
8-byte arena holding the `u64` stack id little-endian; resolved through `PDIC`)
are the **profiles** signal's columns. In-tree, logs indexing supplies exactly
the five log columns, traces indexing the six span columns, and profiles
indexing `PVAL` and `PSTK`, plus `TRCE`/`SPAN` (from the sample's link) when
any sample of the file has one.
A column is present iff the `META` `ColumnsTable` lists it; readers consult the
manifest (not the chunk table) for presence + type. Each holds exactly one
value per row, in the same chronological order as `TIMS` and the stream
batches; a decoded column whose length disagrees with `SUMR.record_count`, or
whose manifest entry is missing or mistyped, is rejected with
`Error::ColumnMismatch`.

The optional `TIDX` chunk is the **`trace_id` index**: a 256-entry first-byte
fanout (`fanout[256]`, cumulative count of indexed positions whose `trace_id`
first byte is `≤ b`) plus a `sort_perm` of row positions sorted by their
16-byte `trace_id` — sorted by `(trace_id, position)`, so the position
tiebreaker makes a trace's spans chronological *structurally*, not by sort
stability. The all-zero "unset" id is skipped. It enables O(log)
trace-by-id lookup over the chronological `TRCE` column without scanning —
all spans of one trace are a contiguous run in `sort_perm`. It lives in the
cold region after the per-row columns, requires the `TRCE` column it indexes,
and is detected via the TOC (`IndexReader::has_trace_id_index`), not the
`ColumnsTable`. Presence is independent of any per-row column except its
required `TRCE`. Read-side validation is panic-safety only — fanout total vs
`sort_perm` length and positions within `record_count`; sortedness itself is a
trusted-producer invariant, so a crafted file could yield wrong lookups but
never a panic.

The optional `TBLM` chunk is the **per-file trace-id bloom**: a serialized
[`fastbloom`] filter over the file's DISTINCT set trace ids, plus that
distinct count for validation. It answers "is trace X definitely NOT in this
file?" so a cross-file trace-by-id skips a file with one small chunk read,
never touching `TIDX`/`TRCE` (the single-file `trace_by_id` uses it as the
same pre-check). False negatives are impossible; false positives (0.001%
write-time target, ≈24 bits per distinct id; files sealed earlier carry a 5%
target, ≈6.25 bits) merely fall through to the exact `TIDX` lookup. The
payload is self-describing — the filter's bit length, hash count, and seeded
hasher state all serialize with it — so readers never depend on the write-time
constants (a reader that looks up many ids in a file with a loose filter
builds a tighter one at query time); the writer uses a fixed seed, so
identical inputs write identical bytes. It lives in the cold region after
`TIDX` and before `EVNB`, so a reader that ignores it skips it like any other
optional chunk. Written only when the file has at least one set (non-zero)
trace id, and only together with `TIDX` (the bloom is derived from the index's
sorted permutation; the writer rejects TBLM-without-TIDX at declaration, and
the reader symmetrically rejects a bloom in a file without the index).
Detected via the TOC (`IndexReader::has_trace_id_bloom`). The bloom is a skip
hint, not authoritative: a corrupt one degrades to exact `TIDX` lookups (one
warning per trace session), so it can never make a findable trace unfindable.

[`fastbloom`]: https://crates.io/crates/fastbloom

The optional `EVNB` / `LNKB` chunks are the **span event / link structures**
(traces signal). Rows carry event/link *values* as ordinary interned tokens
(searchable through the field tiers, listed in the row's stream-batch entry
list, under the reserved `events.` / `links.` path namespaces); these chunks
store the *structure* the flat token list cannot express — which tokens form
which event/link, in what order, with what per-item scalars. Layout: per-row
prefix-sum `row_offsets` (`record_count + 1`) plus a per-row `row_dropped`
array (the span-level OTLP `dropped_events_count` / `dropped_links_count`),
then parallel per-item arrays — events: raw `time_unix_nano`,
`dropped_attributes_count`, a name token ref (`events.name=<name>`; always
present per event); links: linked `trace_id` (16-byte arena), `span_id`
(8-byte arena), `flags`, `dropped_attributes_count`, and a verbatim
`trace_state` byte arena with its own prefix-sum offsets — and finally
per-item attribute token refs behind a second prefix-sum (`attr_offsets`).
Token refs are **bare `KvId`s** into the same id space as the stream batches
(written through the same slot→id translation): values are stored once, and
value typing is field-level via the schema tree — there is no per-occurrence
type ref (the platform fidelity bar). Consequence, stated explicitly: the
`key=value` rendering is not type-unique, so same-rendering values of
different kinds under one path intern to ONE token — `Int 3` ↔ `Str "3"`,
`Bool true` ↔ `Str "true"`, `Null` ↔ `Str ""`, `Bytes []` ↔ `Str ""`,
hex-looking strings ↔ `Bytes`. A mono-kind field recovers its type exactly
from its schema-tree kind; a poly-kind field coalesces (`Int ⊔ Double =
Double`; any other mix → `Str`) and its occurrences reconstruct at the
coalesced kind. This is sufficient for display/search consumers;
type-faithful OTLP re-export of poly-kind fields is out of scope by design.
Both chunks live after `TIDX`
(`EVNB` before `LNKB`), are written only when meaningful (≥1 item, or a
nonzero dropped count that must survive), and are detected via the TOC
(`IndexReader::has_event_index` / `has_link_index`). Rows are chronological
like every per-row column; items within a row keep their original OTLP order.
An absent chunk means the file's spans carry no events/links — a correct
empty (a span's `dropped_events_count` reads 0), not a failure; a present
chunk is validated at decode (prefix-sum monotonicity, parallel arrays,
token refs within the id space).

The optional `TRSU` chunk is the **per-file trace rollup** (traces signal):
one row per DISTINCT set trace id in the file — the trace-level aggregate
that lets a consumer fold trace counts/envelopes/roots across files WITHOUT
assembling traces. A struct-of-arrays, index-parallel across every field,
sorted ascending by trace id: `trace_ids` (16-byte arena), `root_span_ids`
(8-byte arena; UNSET when the file holds no true root for the trace),
`min_start_ns` / `max_end_ns` (`Vec<i64>`, the stored envelope — start is the
min stored span start, end the max `start ⊕ duration`, saturating, with
negative durations clamped to 0), `span_counts` / `error_counts`
(`Vec<u32>`), `root_kinds` (`Vec<i32>`, raw OTLP kind; 0 when no true root),
`root_is_true_root` (`Vec<u8>`, the tri-state claim flag: `0` = no
unset-parent span of the trace is stored in this file — PROOF of local
root absence; `1` = the root columns carry the file's claim; `2` = the
claim was WITHHELD on an ambiguous tie — unset-parent spans exist but
their pick is undecidable from recorded facets, so the root is unknown,
neither absent nor any particular value), and `root_service_refs` /
`root_name_refs` (`Vec<u32>`, file `KvId`s of the root's resource
`service.name` / span `name` tokens, or the `u32::MAX` sentinel for absent).

Semantics are deliberate and part of the contract:

- Counts are **stored-row statistics**: a resent span counts every time it
  is stored. The canonical `(span_id, kind)` resend dedup belongs to
  assembly (`trace_combine`) and is NOT replicated here; consumers must
  label rollup-derived numbers accordingly.
- The root columns are **honest-or-absent**: populated only from a span
  with a genuinely unset parent stored in THIS file (the earliest such span
  wins; equal starts tie-break by ascending span id — the `summary_root`
  convention). A full `(start_ns, span_id)` tie between candidates with
  DIFFERENT recorded facets (kind, service, name) records `2` (WITHHELD)
  instead of guessing a storage-order-dependent pick. For flags `0` and
  `2` the other root columns are sentinels; a reader never synthesizes a
  root, and only flag `0` may be read as proof that no root exists here.
- The all-zero "unset" trace id is excluded (the `TIDX` rule).

It lives after the span structures (`LNKB`), requires the `TRCE` column its
data derives from, is written only when the file holds at least one set
trace id, and is detected via the TOC (`IndexReader::has_trace_rollup`).
Readers validate at decode (`IndexReader::trace_rollup`): index-parallelism
across all ten arrays, whole id arenas, root refs within the id space,
tri-state flags, strictly increasing trace ids, sentinel-only non-claiming
rows, a non-inverted envelope, and `span_count ≥ errors`. Same additive
TOC-indexed contract as `TIDX`: presence needs no format version bump, and
pre-rollup readers ignore it.

The optional `TRSS` chunk carries **per-row rollup stats**, index-parallel to
the `TRSU` rows (same order; trace ids are not repeated), so a consumer can
build a trace's list row from rollups alone. Struct-of-arrays:
`max_start_offsets_ns` and `root_start_offsets_ns` (`Vec<u64>`, the latest
stored span start and the root candidate's start, both minus the row's
`min_start_ns`; the root start is `0` on rows with claim flag `0` and kept on
WITHHELD rows), `service_offsets` (`Vec<u32>`, one more than the rows: row
`i`'s entries are `service_offsets[i]..service_offsets[i + 1]`), and per entry
`service_refs` (`Vec<u32>`, the file `KvId` of the resource `service.name`
token, or the `u32::MAX` sentinel for spans without one; strictly increasing
within a row, so the sentinel sorts last), `service_spans` and
`service_errors` (`Vec<u32>`, stored spans and ERROR spans of that service).
Counts are stored-row statistics, like the rollup's.

It follows `TRSU` directly, requires it, and is written with it by
traces indexing. A reader reaches it only through the decoded rollup, so a
`TRSS` without a `TRSU` is never read (and not rejected). Readers
validate it against the decoded rollup
(`IndexReader::trace_rollup_stats`): one row per rollup row, offsets from 0
to the entry count with at least one entry per row, parallel entries, refs
within the id space or the sentinel and strictly increasing per row,
`spans ≥ 1` and `errors ≤ spans` per entry, per-row sums equal to the
rollup's counts, `root start ≤ max start ≤ max_end − min_start`, and a zero
root start on rows without a root candidate. Files sealed before it carry
`TRSU` alone; consumers fall back for those.

The optional `PDIC` chunk is the **per-file stack dictionary** (profiles
signal): the call stacks the `PSTK` column references, resolved to frame
names, each stored once however many rows share it. A stack id is a content
hash of the stack's frames, assigned by the producer, so the same stack has
the same id in every file and dictionaries of different files merge by id.
Columnar and self-contained — it has its own string table and does **not**
use `KvId`s: `strings` (`Vec<String>`, every distinct frame name and frame
kind), `frame_names` / `frame_kinds` (`Vec<u32>`, one entry per distinct
`(name, kind)` frame, indexes into `strings`; the kind is the frame's runtime,
e.g. `native`/`kernel`/`jvm`, or empty), `stack_ids` (`Vec<u64>`, strictly
ascending, so a lookup is a binary search), `stack_offsets` (`Vec<u32>`, one
more than the stacks: stack `i`'s frames are
`stack_frames[stack_offsets[i]..stack_offsets[i + 1]]`) and `stack_frames`
(`Vec<u32>`, indexes into the frame arrays, **leaf first**).

It lives after the trace chunks (`TRSS`), requires the `PSTK` column whose
ids it resolves (the writer rejects PDIC-without-PSTK at declaration, and the
reader symmetrically rejects a dictionary in a file without the column), is
written only when it holds at least one stack, and is detected via the TOC
(`IndexReader::has_stack_dictionary`). Readers validate at decode
(`IndexReader::stack_dictionary`): parallel frame arrays with string indexes
in range, offsets from 0 to the frame-index count without decreasing, frame
indexes in range, and strictly ascending ids; a violation rejects the chunk
with `Error::CorruptIndex`. That every `PSTK` id has a dictionary entry is a
trusted-producer invariant, not validated: a row whose id is missing resolves
to no frames, never a panic. Same additive TOC-indexed contract as `TIDX`:
presence needs no format version bump, and pre-profiles readers ignore it.

The optional `PSRC` chunk holds the **source file of each `PDIC` frame**
(the file that defines the frame's function, as the sender named it):
`files` (`Vec<String>`, every distinct source file name) and `frame_files`
(`Vec<u32>`, one entry per frame of `PDIC`, parallel to `frame_names` /
`frame_kinds`: `0` when the frame's source file is unknown, otherwise one
more than its index into `files`). The source file is part of a frame's
identity: two functions of one name and kind in two files are two entries
of the `PDIC` frame arrays (which may therefore repeat a `(name, kind)`
pair), and the producer's stack id hashes the file of a frame that has one.
A frame without a file is stored, and hashed, as before `PSRC` existed.

`PSRC` lives right after `PDIC`, requires it (the writer rejects
PSRC-without-PDIC at declaration), is written only when at least one frame
has a source file, and is detected via the TOC
(`IndexReader::has_frame_sources`). `IndexReader::stack_dictionary` decodes
it with the dictionary and rejects (`Error::CorruptIndex`) a `frame_files`
that is not one entry per frame or that points past `files`. Additive in
both directions: `PDIC` is byte-for-byte what it is without `PSRC`, so a
file sealed before `PSRC` reads as frames without a source file, and a
reader that does not know `PSRC` ignores it and still resolves every stack
by name and kind.

The signal split is producer policy, not format law: the format only fixes
what each id carries and that everything but `TIMS`/`PRIM`/one `SB{i}` is
optional. In-tree, `TIDX`/`TBLM`/`EVNB`/`LNKB`/`TRSU`/`TRSS` are written only by
traces indexing (log trace ids are correlation ids, not a grouping key) and
`PDIC`/`PSRC` only by profiles indexing; logs indexing emits none of them.

The rows are listed in the order the canonical producer emits chunk
bodies. This order is **not** part of the format contract — readers
resolve chunks through the TOC and must not assume positions (see
above) — but the producer puts `SUMR`, `META`, `TIMS`, `PRIM` (the
chunks a query open always needs: `SUMR` first so a recovery-only
reader can stop after the summary; `IndexReader::open` decodes
`SUMR`+`META`+`PRIM` eagerly) into a hot prefix, ahead of the cold
region — the per-row columns, trace chunks and stack dictionary, then the mid/high field
chunks (read only when a field is filtered or faceted) and the stream
batches (read only when materializing rows). `PRIM` closes the prefix;
everything after it, fields and batches included, is one contiguous
cold suffix (`ChunkReader::cold_region` = end of `PRIM`'s span to EOF)
that can be advised away as a single span, keeping the hot prefix
resident in the page cache.

Indexed ids:

- `"MF{hi}{lo}"` is the 4 bytes `[b'M', b'F', hi, lo]` where
  `index = (hi << 8) | lo`. The chunk holds the FST for the
  mid-cardinality field at that position in the file's tier-sorted
  field list.
- `"HF{hi}{lo}"` is the analogous 4 bytes `[b'H', b'F', hi, lo]` for
  the high-cardinality field at that position. Payload is a
  struct-of-arrays — *not* an FST, because FSTs compress poorly at
  high cardinality. See [§ `HF{i}`](#hfi--high-card-field-columnar)
  for the schema.
- `"SB0{N}"` is the 4 bytes `[b'S', b'B', b'0', b'0' + N]` for
  `N` in `0..MAX_STREAM_BATCHES` (currently 8). The trailing byte is
  an ASCII digit so the ids are human-readable when dumping the TOC.

Indices start at 0 and are contiguous within each tier. A producer
emitting `M` mid-card chunks uses ids `MF{0}` through `MF{M-1}`;
similarly for `HF{i}` and `SB{i}`.

`PRIM`, `TIMS`, and at least one `SB{i}` are required. The chunk
writer (`ChunkWriter`, driven via `IndexWriter`) enforces the full canonical shape — all
four named chunks plus the declared secondary counts, in order — and
fails with `Error::WriterMisuse` / `Error::InvalidStreamBatchCount`
on any deviation. SUMR/META are technically optional at the container
level (a raw `chunk_file` container without them still parses), but
every produced file carries all of them. The format's read-side floor
is the **summary-only file** (a lone `SUMR` chunk): `read_summary`
serves it — registry recovery needs identity + time range + count and
nothing else — while `IndexReader::open` rejects it as having no
queryable chunks.

---

## Stream-batch partitioning

The number of `SB{i}` chunks in a file is derived from the file's
total log count via a fixed rule — it is **not** stored anywhere in
the file. Both writer and reader compute it identically:

    pub const MIN_LOGS_PER_BATCH: u32 = 1024;
    pub const MAX_STREAM_BATCHES: u8 = 8;

    pub fn num_stream_batches(record_count: u32) -> u8 {
        (record_count / MIN_LOGS_PER_BATCH).clamp(1, MAX_STREAM_BATCHES as u32) as u8
    }

    pub fn stream_batch_size(record_count: u32) -> u32 {
        if record_count == 0 { 1 } else { record_count.div_ceil(num_stream_batches(record_count) as u32) }
    }

Properties:

- A file with `record_count == 0` carries exactly one (empty) `SB00`
  chunk so the TOC always has at least one stream-batch entry.
- Files with `record_count ≤ MIN_LOGS_PER_BATCH` (1024) use one batch.
- Files above that scale linearly until they hit `MAX_STREAM_BATCHES`
  (8), where the rule clamps. The 8-batch ceiling exists so the
  per-value batch-membership mask in each `HF{i}` chunk fits in a
  single `u8` (one bit per batch — see
  [§ `HF{i}`](#hfi--high-card-field-columnar)).

The writer partitions chronologically-sorted log positions into
`stream_batch_size(record_count)`-sized contiguous slices and emits one
`SB{i}` chunk per slice. The reader, given a chronological position
`p`, finds its batch as `p / stream_batch_size(record_count)` (and its
row within the batch as `p % stream_batch_size(record_count)`).

---

## Chunk Payloads

All payloads are `bincode + zstd` (see [§ Encoding](#encoding)). The
decoded type of each chunk is given below.

### `SUMR` — Summary

The cheap recovery summary. Decodes to `file_registry::FileSummary`
(re-exported as `sfst::Summary`):

    pub struct FileSummary {
        pub min_timestamp_s: u32,
        pub max_timestamp_s: u32,
        pub record_count:    u32,
        pub content_meta:    Vec<u8>,
    }

`min_timestamp_s` and `max_timestamp_s` are the earliest and latest
record seconds (Unix epoch) in the file (both `0` for an empty file).
`record_count` drives the
stream-batch partitioning (see above). `content_meta` is an opaque
content-plane identity blob, stored verbatim — the content plane (e.g.
`otel-logs-identity`) is the sole encoder/decoder. The substrate is
content-agnostic: it holds these neutral fields and never decodes the
identity. The file's opaque **partition key is NOT stored in the
summary** — it is the single source of truth in the filename (`FileId`);
candidate filtering reads it from there.

#### Partition-key authority

The partition key in the filename is **authoritative**: every reader
(WAL, SFST, catalog, query planner) routes a file by `id.partition_key`
parsed from its name, and the key is never re-derived from the file's
contents or cross-checked against them at read time. The producer chain
guarantees the filename matches the contents — the WAL writer stamps the
`FileId` from the same partition key it routes a frame to, and the SFST
indexer inherits that `FileId` verbatim — so for self-produced files the
label and the content always agree by construction. The trade-off is
explicit: a file whose name is altered out-of-band (manual rename, disk
corruption) would be routed by its (now wrong) label, not its contents.
This is accepted because filenames are internal and never rewritten
externally; there is intentionally no runtime content-vs-label guard.

### `META` — Metadata

Heavy query-time metadata:

    pub struct Metadata {
        pub histogram: Histogram,
        pub id_ranges: IdRanges,
        pub tree:      SchemaTree,         // typed field descriptor
        pub columns:   Vec<ColumnEntry>,   // per-row columns manifest
    }

    // The per-row columns manifest: one entry per present column (membership =
    // presence), the authoritative source of column presence + type. Empty when
    // the file carries no per-row columns.
    pub struct ColumnEntry {
        pub name: String,        // "observed_ts" | "trace_id" | "span_id" | "flags"
                                 //   | "dropped_attributes_count" | "parent_span_id"
                                 //   | "duration" | "value" | "stack_id"
        pub ty:   ColumnType,    // I64 | U32 | FixedBytes(n)
    }

    pub struct Histogram {
        pub timestamps: Vec<u32>,   // second-boundary timestamps
        pub counts:     Vec<u32>,   // cumulative log count at each boundary
    }

    pub struct IdRanges {
        pub low_end:  KvId,
        pub mid_end:  KvId,
        pub high_end: KvId,
    }

    // The typed, array-collapsed schema tree — the on-disk field descriptor.
    // An arena of nodes; node 0 is the root. A non-root node always has a
    // smaller id than its children.
    pub struct SchemaTree { nodes: Vec<SchemaNode> }

    pub struct SchemaNode {
        pub kind: ValueKind,            // Null|Bool|Int|Double|Str|Bytes|EmptyKvlist
                                        //   |EmptyArray|Kvlist|Array
        pub edge: Option<SchemaEdge>,   // None only at the root
        pub leaf: Option<LeafStats>,    // Some on leaf nodes only (the path's stats)
    }
    pub struct SchemaEdge { pub parent: NodeId, pub step: Step }  // Step = Field(String)|ArrayElem
    pub struct LeafStats  { pub cardinality: u32, pub tier: FieldTier }  // Low|Mid|High

    pub struct FieldEntry {              // retained type; the *derived* flat view
        pub name:        String,
        pub cardinality: u32,
        pub tier:        FieldTier,      // Low | Mid | High
    }

`histogram` is a coarse per-second summary: one entry per second that
has at least one record, with the cumulative count up to and including
that second — an at-a-glance time-range profile of the file (the query
plane itself narrows windows by binary-searching the chronological
`TIMS` chunk, not the histogram; see
[§ `TIMS`](#tims--per-log-timestamps)). `id_ranges` tells a reader
which cardinality tier a `KvId` belongs to (see
[§ Tier-Aligned IDs](#tier-aligned-ids)).

`tree` is the typed field descriptor: each leaf node is a typed `(path, kind)`
column (a path collapses array indices to `[]`); interior `Kvlist`/`Array` nodes
give structure; leaf nodes carry the path's `cardinality` + `tier`. The flat
**`FieldTable`** the tier machinery and legacy consumers use is **derived** from
the tree at read time (`SchemaTree::derive_field_table`): one `FieldEntry` per
distinct leaf path, ordered low → mid → high then by name, which yields the count of mid-card and
high-card fields and thus how many `MF{i}`/`HF{i}` chunks are present. A
polymorphic path (multiple leaf kinds) collapses to one `FieldEntry`;
`SchemaTree::derive_leaf_kinds` gives every leaf path's *set* of leaf kinds
(`ValueKinds`), uncoalesced. Stored values are text and the numeric comparators
parse them, so a path holding any `Int` or `Double` leaf compares as numbers
whatever else it holds. A producer with
no typed tree (raw `(ts, key=value)` rows) emits a flat `Str`-typed tree
(`SchemaTree::flat`) so every file has a valid descriptor. Per-occurrence type
is not stored anywhere — the tree records the *set* of kinds per path, not which
kind each stored value was.

On decode the reader validates the tree's structural invariants (non-empty arena;
node 0 is the root with no edge; every non-root `parent` is a strictly smaller id,
which also forbids cycles) via `SchemaTree::validate`. A file violating them is
rejected as `CorruptIndex` (the query layer's skip-the-file path) rather than
panicking the unchecked path walk or hanging on a cyclic edge.

### `PRIM` — Primary FST

`sfst::PrefixMap<BitmapValue>` containing every low-cardinality
`key=value` entry across all low-card fields.

    pub struct BitmapValue {
        pub desc: treight::Bitmap,
        pub data: Vec<u8>,
    }

The bitmap records the time-sorted log positions where the
`key=value` pair appears. Always present.

The serialized `PrefixMap` holds two fields in this order: `fst_bytes`
(the FST, a bincode length then the raw bytes) and `values` (one
`BitmapValue` per key, in sorted key order). Each FST output is the
key's position in sorted key order, which indexes into `values` and
lets a reader find the key at a position without walking the FST
(KvId resolution, under Tier-Aligned IDs below). Readers that need only
the keys (listing them, or resolving `MF{i}` entries) stream the
decompression and stop after `fst_bytes`, so the order is part of the
format. `MF{i}` uses the same layout.

### `MF{i}` — Mid-card field FSTs

One chunk per mid-cardinality field, in the order those fields appear
in the derived field table (`SchemaTree::derive_field_table`). Same payload
schema as `PRIM` — a `PrefixMap<BitmapValue>` whose keys are full `key=value`
strings.

### `HF{i}` — High-card field columnar (string arena)

One chunk per high-cardinality field. Payload is a string arena with
parallel columns:

    pub struct HighField {
        keys_blob: Vec<u8>,   // all "key=value" keys concatenated, sorted
        key_lens:  Vec<u32>,  // per-key byte length, parallel to the keys
        masks:     Vec<u8>,   // batch-membership bitmask, parallel to the keys
        // offsets: in-memory only (#[serde(skip)]) — see below
    }

The keys are the field's `key=value` strings, sorted lexicographically
and stored as one contiguous `keys_blob`; key `i` is
`keys_blob[offset(i)..offset(i+1)]`, where offsets are the prefix-sum of
`key_lens`. `masks[i]` is a bitmask over the file's stream batches: bit
`b` is set iff key `i` appears in stream batch `b`. The reader uses the
mask to skip stream batches the value isn't in when materialising
matching positions — without this index, every high-card filter would
have to scan every `SB{i}` chunk.

Why an arena rather than `Vec<String>`: deserializing one `keys_blob`
byte buffer is a single allocation, versus one heap `String` per key —
which, on a full high-card scan, dominated allocation. On disk it stores
**lengths, not offsets**: lengths are small varints (≈1 B/key), whereas
raw `u32` offsets would varint-inflate to ≈5 B/key (≈+18% on the
high-card chunks, which are ~76% of the file). The columnar layout (the
length and mask columns each contiguous) also compresses marginally
tighter under zstd than an interleaved form.

The `offsets` array (`key_lens.len() + 1` prefix sums) is **not
serialized** (`#[serde(skip)]`); the reader rebuilds it from `key_lens`
on load (`HighField::rebuild_offsets`) for O(1) key access — a summed
length that overflows or disagrees with `keys_blob` rejects the chunk
as `CorruptIndex`. The write
side (`HighField::for_write`) leaves it unbuilt — that value exists only
to be packed, not read.

### `TIMS` — Per-log timestamps

`Vec<i64>` of nanosecond timestamps in chronological order,
parallel-indexed to the concatenation of every
[`SB{i}`](#sbi--stream-batch-n) chunk:
`timestamps[i]` is the nanosecond timestamp of the log whose attribute
list lives at global position `i` in the concatenated stream.

Per-log timestamps are resolved by the producer's ingest-time
normalization, before the indexer sees the rows. Logs follow the OTel
single-timestamp rule: `time_unix_nano` → `observed_time_unix_nano` →
a synthesized `ingestion_ns + k` fallback for the k-th record with
neither field set, so every log has a well-defined timestamp. Traces
key each row on the span's `start_time_unix_nano`, zero starts
synthesized the same way; there is no observed-time fallback for spans.
Profiles key each row on the sample's earliest timestamp, or the
profile's start time when the sample carries none.
Every log has a well-defined timestamp either way.

Required: the writer's ordered API makes it impossible to omit this
chunk. Downstream tooling (display, sub-second filtering,
time-of-event citation) relies on it.

### `SB{i}` — Stream-batch N

The per-log attribute lists for one chronological partition, as a
fixed-width arena (`StreamBatch`):

    StreamBatch {
        kv_bytes: Vec<u8>,    // each KvId as 4 little-endian bytes, rows concatenated
        row_lens: Vec<u32>,   // KvId count per row
        // row_offsets: in-memory only (#[serde(skip)]) — prefix-sum of row_lens
    }

Row `local_pos`'s `KvId`s are `kv_bytes[4*off(p) .. 4*off(p+1)]`, where
`off` is the prefix-sum of `row_lens` (in `KvId` units) and
`local_pos = global_pos - i * stream_batch_size(record_count)`.
Concatenating every `SB{i}` chunk in id order recovers the full
chronological log stream.

`KvId`s are stored **fixed-width little-endian, not varint**: the scan
reads them straight from `kv_bytes` (`chunks_exact(4)` → `from_le_bytes`)
with no per-id deserialization — the dominant decode cost — and it's
*smaller* on disk than varint (high-card `KvId`s already cost ~4 bytes as
varints, and the regular 4-byte stride compresses tighter under zstd). The
column layout mirrors `HF{i}`: lengths and values each contiguous,
`row_offsets` rebuilt on load (a summed length that overflows or
disagrees with `kv_bytes` rejects the batch as `CorruptIndex`).

Each `KvId` references a `key=value` pair via the tier-aligned id space
below. The reader walks an `SB{i}` chunk to materialize a log's attributes
after time-range filtering has selected positions.

---

## Tier-Aligned IDs

A `KvId` is a `u32` identifying a `key=value` pair within the file:

    pub struct KvId(pub u32);

IDs are assigned during writing by walking the tiers in order:

    KvId 0          .. low_end       Low-card pairs   (fields by name, values sorted)
    KvId low_end    .. mid_end       Mid-card pairs   (per-field FST iteration order)
    KvId mid_end    .. high_end      High-card pairs  (per-field chunk order)

Within every tier, fields are sorted by name and each field's values
follow the same order that field's dictionary is serialized in (sorted
by the resolved string). Note the low tier is **not** the primary FST's
global lexicographic iteration order: ids are assigned per field, and a
global FST walk would mislabel families where one field name
dot-extends another (`a.b=` sorts before `a=`, since '.' < '=').

`low_end`, `mid_end`, `high_end` are carried in `Metadata::id_ranges`.

The `SB{i}` chunks store `KvId`s, not strings. To resolve a `KvId` back
to its `key=value`, the reader locates its field and its offset within
the field by a running sum of the field table's cardinalities, then
reads the entry at that position:

- low tier: in `PRIM`, at the field's base position plus the offset. The
  base is the position of the field's first `field=` key (a range
  probe); a field's keys are contiguous in `PRIM` because they share
  that prefix. A key that does not carry the field's prefix means the
  file is corrupt, and the id stays unresolved;
- mid tier: in the field's `MF{i}` FST, at the offset;
- high tier: in the field's `HF{i}` chunk, at the offset.

The FST lookups are reverse lookups (`fst::raw::Fst::get_key`), which
are only defined because each FST output is the key's sorted position
(see `PRIM` above).

Tier assignment is stable for a given input: fields are sorted by
name within each tier, and entries within each per-field structure
follow the underlying serialized order. Two indexers given the same
WAL produce identical id assignments.

---

## Encoding

All chunk payloads go through:

    serialized = bincode::serde::encode_to_vec(value, bincode::config::standard())
    payload    = zstd::encode_all(serialized, level)

The packing is internal to the crate: the writer hands typed payloads
to `ChunkWriter`, which packs FST chunks (PRIM, `MF{i}`) at an
elevated zstd level (3) and everything else at the default level (1).
The format itself does not fix the level — zstd frames are
self-describing, so readers decode any level.

Container-level integrity is the per-chunk crc32 trailer (see
[§ File Layout](#file-layout)): every chunk access verifies the
stored bytes before they reach the zstd decoder. TOC corruption is
caught at parse (see [§ Table of Contents](#table-of-contents)); a
flip that still parses resolves the wrong span, whose CRC then fails
to match.

---

## Format Version

The current version is **1**.

Readers accept exactly the current version: any other value in the
header's version field is rejected on open with
`Error::UnsupportedVersion`. There is no migration tooling and no
multi-version read path — the first post-release format change must
introduce one.

### Additive changes need no bump

A new **optional, TOC-indexed** chunk id is additive: it changes no
existing chunk's bincode layout, a file without it simply omits it,
and a reader that does not know it reads the rest unchanged. Adding
one therefore needs **no version bump**. The optional per-row columns,
the `TIDX` trace_id index, the `TBLM` trace-id bloom, the
`EVNB`/`LNKB` span event/link structures, the `TRSU`/`TRSS` trace
rollup and its stats, and the `PDIC` stack dictionary (see
[§ Chunk Ids](#chunk-ids)) follow exactly this rule.

### When to bump the version

A bump is required for any change that breaks the on-disk contract:

- adding a required chunk id,
- removing an existing chunk id,
- changing any chunk's payload schema (bincode is **positional**:
  appending a field to a persisted struct — even one with a serde
  default — changes where the decoder expects bytes, so it is a
  breaking change; only `#[serde(skip)]` in-memory-only fields are
  layout-neutral),
- changing the stream-batch partitioning rule (which would change
  every reader's view of which `SB{i}` chunk a position lives in),
- changing how the TOC is laid out.
