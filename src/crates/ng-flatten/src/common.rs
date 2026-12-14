//! Signal-neutral flattening substrate shared by the `logs` and `traces` modules.
//!
//! A [`Flattener`] builds one [`SchemaTree`] (an arena of nodes interned by
//! `(parent, step, kind)`) while flattening a resource, a scope, and its records
//! or spans into it. Each leaf occurrence becomes an [`Entry`] `{ node, value, hash }` —
//! the path is *not* stored per entry; it is recovered on demand from the tree
//! ([`SchemaTree::path`]). A node id is therefore a stable typed-column identity
//! (collapsed path + kind), shared across every row that has that column.
//!
//! This module owns everything signal-agnostic: the value model
//! ([`Kind`]/[`Value`]), the schema tree + builder, the W3C id newtypes
//! ([`TraceId`]/[`SpanId`]), the canonical `key=value` rendering ([`build_kv`])
//! that the writer (`ng-ingest`) and reader (`ng-index`) must agree on, and the
//! one bincode frame codec the per-signal `encode_log_frame`/`encode_trace_frame`
//! wrappers delegate to. The signal-specific request/record types and entry
//! points live in [`crate::logs`] and [`crate::traces`].

use std::hash::Hasher;

use serde::de::DeserializeOwned;
use serde::{Deserialize, Serialize};

use opentelemetry_proto::tonic::common::v1::{
    AnyValue, InstrumentationScope, KeyValue, any_value::Value as Av,
};
use opentelemetry_proto::tonic::logs::v1::LogRecord;
use opentelemetry_proto::tonic::resource::v1::Resource;
use opentelemetry_proto::tonic::trace::v1::Span;
use opentelemetry_proto::tonic::trace::v1::span::{Event as SpanEvent, Link as SpanLink};

use crate::traces::FlattenedSpan;

/// A node's identity within a [`SchemaTree`] — its arena index.
pub type NodeId = u32;

const ROOT: NodeId = 0;

/// The kind (type tag) of a schema-tree node. Leaf kinds carry a value; the
/// interior kinds [`Kind::Kvlist`]/[`Kind::Array`] have children instead.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
pub enum Kind {
    Null,
    Bool,
    Int,
    Double,
    Str,
    Bytes,
    EmptyKvlist,
    EmptyArray,
    Kvlist,
    Array,
}

impl Kind {
    /// True for value-bearing leaf kinds (everything but `Kvlist`/`Array`).
    pub fn is_leaf(self) -> bool {
        !matches!(self, Kind::Kvlist | Kind::Array)
    }
}

/// A flattened leaf value carrying its concrete OTLP-typed payload.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub enum Value {
    Null,
    Bool(bool),
    Int(i64),
    Double(f64),
    Str(String),
    Bytes(Vec<u8>),
    EmptyArray,
    EmptyKvlist,
}

impl Value {
    /// The matching [`Kind`] tag (a leaf kind for every variant).
    pub fn kind(&self) -> Kind {
        match self {
            Value::Null => Kind::Null,
            Value::Bool(_) => Kind::Bool,
            Value::Int(_) => Kind::Int,
            Value::Double(_) => Kind::Double,
            Value::Str(_) => Kind::Str,
            Value::Bytes(_) => Kind::Bytes,
            Value::EmptyArray => Kind::EmptyArray,
            Value::EmptyKvlist => Kind::EmptyKvlist,
        }
    }
}

/// How a node descends from its parent: a named field, or the merged array
/// element (every element of an array shares the one node). Distinguishing
/// these keeps a key literally containing `[]` a separate column from a real
/// array element, even though both render the same `a[]` path text.
#[derive(Debug, Clone, PartialEq, Eq, Hash, Serialize, Deserialize)]
pub enum Step {
    Field(String),
    ArrayElem,
}

/// One upward edge: the parent node and the [`Step`] that reaches the child
/// from it — the chain of these is what [`SchemaTree::path`] renders.
#[derive(Debug, Clone, Serialize, Deserialize)]
struct Edge {
    parent: NodeId,
    step: Step,
}

/// A schema-tree node: its [`Kind`] plus the upward edge to its parent (`None`
/// only at the root).
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct Node {
    pub kind: Kind,
    edge: Option<Edge>,
}

/// One leaf occurrence: the schema node it belongs to and its value.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct Entry {
    pub node: NodeId,
    pub value: Value,
    /// Pre-computed `xxhash64` of this entry's `key=value` rendering, filled at
    /// emit time by the [`Flattener`] (an invariant, not a later fill pass).
    /// Lets the interner used in SFST indexing resolve a repeat pair via
    /// `lookup_hash` without re-hashing the string; indexing still re-renders
    /// the pair and string-verifies each hit, so a collision falls through to
    /// the string-path `intern` (feed at
    /// `src/crates/ng-index/src/indexing.rs`).
    pub hash: u64,
}

/// A leaf resolved to its (collapsed) path string and value — the display form
/// of an [`Entry`]. See [`SchemaTree::resolve`].
#[derive(Debug, Clone, PartialEq)]
pub struct Leaf {
    pub path: String,
    pub value: Value,
}

/// The merged structure of the records flattened into it: an arena of [`Node`]s,
/// sized by structural variety, not data volume. Node id 0 is the root.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct SchemaTree {
    nodes: Vec<Node>,
}

impl SchemaTree {
    pub fn node(&self, id: NodeId) -> &Node {
        &self.nodes[id as usize]
    }

    /// Total node count (interior + leaf).
    pub fn len(&self) -> usize {
        self.nodes.len()
    }

    pub fn is_empty(&self) -> bool {
        self.nodes.is_empty()
    }

    /// Number of leaf nodes — the count of distinct typed columns.
    pub fn columns(&self) -> usize {
        self.nodes.iter().filter(|n| n.kind.is_leaf()).count()
    }

    /// The node's upward edge as `(parent, step)`, or `None` at the root.
    /// Exposes parent + step so a consumer can copy the tree node-by-node into
    /// another representation (e.g. `sfst::SchemaTree`). Nodes are interned
    /// parent-before-child, so an ascending copy sees every parent already
    /// placed.
    pub fn edge(&self, id: NodeId) -> Option<(NodeId, &Step)> {
        self.nodes[id as usize]
            .edge
            .as_ref()
            .map(|e| (e.parent, &e.step))
    }

    /// The root-first chain of steps leading to `id`.
    pub fn steps(&self, id: NodeId) -> Vec<Step> {
        let mut steps = Vec::new();
        let mut cur = id;
        while let Some(edge) = &self.nodes[cur as usize].edge {
            steps.push(edge.step.clone());
            cur = edge.parent;
        }
        steps.reverse();
        steps
    }

    /// The collapsed path of `id`: field steps joined with `.`, array steps as
    /// `[]` (no leading dot).
    pub fn path(&self, id: NodeId) -> String {
        let mut path = String::new();
        for step in self.steps(id) {
            match step {
                Step::Field(name) => {
                    if !path.is_empty() {
                        path.push('.');
                    }
                    path.push_str(&name);
                }
                Step::ArrayElem => path.push_str("[]"),
            }
        }
        path
    }

    /// Resolve entries to their display [`Leaf`]s (path + value).
    pub fn resolve(&self, entries: &[Entry]) -> Vec<Leaf> {
        entries
            .iter()
            .map(|e| Leaf {
                path: self.path(e.node),
                value: e.value.clone(),
            })
            .collect()
    }
}

/// Borrowed form of [`Step`] used on the flatten hot path: probing the intern
/// map and rendering paths need no owned `String`, so the (overwhelmingly
/// common) already-interned case allocates nothing.
#[derive(Clone, Copy)]
enum StepRef<'a> {
    Field(&'a str),
    ArrayElem,
}

impl<'a> StepRef<'a> {
    fn of(step: &'a Step) -> Self {
        match step {
            Step::Field(name) => StepRef::Field(name),
            Step::ArrayElem => StepRef::ArrayElem,
        }
    }

    fn name(self) -> Option<&'a str> {
        match self {
            StepRef::Field(name) => Some(name),
            StepRef::ArrayElem => None,
        }
    }

    fn to_step(self) -> Step {
        match self {
            StepRef::Field(name) => Step::Field(name.to_string()),
            StepRef::ArrayElem => Step::ArrayElem,
        }
    }
}

/// Owned intern-map key. `name == None` is `Step::ArrayElem`. The manual
/// `Hash` MUST stay field-for-field identical to `InternProbe`'s so a
/// borrowed probe finds the owned key.
#[derive(PartialEq, Eq)]
struct InternKey {
    parent: NodeId,
    kind: Kind,
    name: Option<String>,
}

impl std::hash::Hash for InternKey {
    fn hash<H: std::hash::Hasher>(&self, h: &mut H) {
        self.parent.hash(h);
        self.kind.hash(h);
        self.name.as_deref().hash(h);
    }
}

/// Borrowed, allocation-free probe for `InternKey`.
struct InternProbe<'a> {
    parent: NodeId,
    kind: Kind,
    name: Option<&'a str>,
}

impl std::hash::Hash for InternProbe<'_> {
    fn hash<H: std::hash::Hasher>(&self, h: &mut H) {
        self.parent.hash(h);
        self.kind.hash(h);
        self.name.hash(h);
    }
}

impl hashbrown::Equivalent<InternKey> for InternProbe<'_> {
    fn equivalent(&self, key: &InternKey) -> bool {
        self.parent == key.parent && self.kind == key.kind && self.name == key.name.as_deref()
    }
}

/// Builds a [`SchemaTree`] while flattening a frame's resource, scope, and
/// records into it — interning shared columns across all of them.
pub struct Flattener {
    nodes: Vec<Node>,
    lookup: hashbrown::HashMap<InternKey, NodeId>,
    /// Collapsed path per node, built incrementally at interning time (the
    /// parent's path is always cached first) — must render exactly like
    /// [`SchemaTree::path`]. Lets `emit_one` hash
    /// `key=value` with no second pass over the entries.
    paths: Vec<String>,
    /// Reused `key=value` render buffer for the emit-time hash.
    kv_buf: String,
    sanitized_keys: u64,
}

impl Flattener {
    pub fn new() -> Self {
        // Root (node 0): a container with no parent edge.
        Self {
            nodes: vec![Node {
                kind: Kind::Kvlist,
                edge: None,
            }],
            lookup: hashbrown::HashMap::new(),
            paths: vec![String::new()],
            kv_buf: String::new(),
            sanitized_keys: 0,
        }
    }

    /// How many attribute keys were sanitized so far — `'='` rewritten to
    /// `'_'` (the key=value delimiter rule) or an empty key degraded to
    /// `"_"`. Callers log one aggregated warning per request when non-zero.
    pub fn sanitized_keys(&self) -> u64 {
        self.sanitized_keys
    }

    /// Finish building, yielding the structure (the building index is dropped).
    pub fn into_tree(self) -> SchemaTree {
        SchemaTree { nodes: self.nodes }
    }

    /// Merge a foreign per-frame [`SchemaTree`] into this builder's (global) tree,
    /// returning a `local → global` node-id map indexed by the foreign [`NodeId`].
    ///
    /// The read-side counterpart to flattening: rebuilds one global column space
    /// from many stored per-frame trees (the sfsq traces WAL-tail scan
    /// accumulates every frame's tree this way —
    /// `src/crates/sfsq/src/traces/wal_scan.rs`). A non-root node always has a
    /// smaller id than its children (children are interned after their parent),
    /// so a single ascending pass sees every parent already mapped. Interning
    /// each `(global_parent, step, kind)` reuses flattening's logic, so a column
    /// shared across frames collapses to one global node. The returned map
    /// renumbers foreign node ids into the global space (today's callers drop
    /// it — they resolve paths from the foreign per-frame tree).
    pub fn merge_tree(&mut self, foreign: &SchemaTree) -> Vec<NodeId> {
        let mut map = vec![ROOT; foreign.len()];
        for local in 1..foreign.len() as NodeId {
            let node = foreign.node(local);
            let edge = node.edge.as_ref().expect("non-root node has a parent edge");
            let global_parent = map[edge.parent as usize];
            map[local as usize] = self.child(global_parent, StepRef::of(&edge.step), node.kind);
        }
        map
    }

    /// Get-or-create the child of `parent` reached via `(step, kind)`. The
    /// probe is borrowed — owned strings are allocated only when a NEW node
    /// is interned (once per distinct column, not per occurrence).
    fn child(&mut self, parent: NodeId, step: StepRef<'_>, kind: Kind) -> NodeId {
        let probe = InternProbe {
            parent,
            kind,
            name: step.name(),
        };
        if let Some(&id) = self.lookup.get(&probe) {
            return id;
        }
        let id = self.nodes.len() as NodeId;
        // Incremental path, matching `SchemaTree::path` byte-for-byte:
        // fields joined with '.', array elems appended as "[]" with no dot.
        let mut path = self.paths[parent as usize].clone();
        match step {
            StepRef::Field(name) => {
                if !path.is_empty() {
                    path.push('.');
                }
                path.push_str(name);
            }
            StepRef::ArrayElem => path.push_str("[]"),
        }
        self.paths.push(path);
        self.nodes.push(Node {
            kind,
            edge: Some(Edge {
                parent,
                step: step.to_step(),
            }),
        });
        self.lookup.insert(
            InternKey {
                parent,
                kind,
                name: step.name().map(str::to_string),
            },
            id,
        );
        id
    }

    /// Descend a chain of (interior) field segments, returning the deepest node.
    fn descend(&mut self, mut node: NodeId, segments: &[&str]) -> NodeId {
        for &seg in segments {
            node = self.child(node, StepRef::Field(seg), Kind::Kvlist);
        }
        node
    }

    /// Build a leaf entry under `parent` via `step` (interning its node and
    /// filling the emit-time hash, rendered into the reused `kv_buf`).
    fn emit_one(&mut self, parent: NodeId, step: StepRef<'_>, value: Value) -> Entry {
        let node = self.child(parent, step, value.kind());
        let hash = hash_kv(&self.paths[node as usize], &value, &mut self.kv_buf);
        Entry { node, value, hash }
    }

    /// Emit a leaf entry under `parent` via `step`.
    fn emit(&mut self, parent: NodeId, step: StepRef<'_>, value: Value, out: &mut Vec<Entry>) {
        let entry = self.emit_one(parent, step, value);
        out.push(entry);
    }

    /// Flatten one OTLP `AnyValue` reached from `parent` via `step`. Consumes
    /// the value: string/bytes payloads are MOVED into the entry — prost
    /// already allocated them and the caller was about to drop the request.
    fn flatten_value(
        &mut self,
        parent: NodeId,
        step: StepRef<'_>,
        av: AnyValue,
        out: &mut Vec<Entry>,
    ) {
        match av.value {
            Some(Av::StringValue(s)) => self.emit(parent, step, Value::Str(s), out),
            Some(Av::BoolValue(b)) => self.emit(parent, step, Value::Bool(b), out),
            Some(Av::IntValue(i)) => self.emit(parent, step, Value::Int(i), out),
            Some(Av::DoubleValue(d)) => self.emit(parent, step, Value::Double(d), out),
            Some(Av::BytesValue(b)) => self.emit(parent, step, Value::Bytes(b), out),
            Some(Av::ArrayValue(arr)) => {
                if arr.values.is_empty() {
                    self.emit(parent, step, Value::EmptyArray, out);
                } else {
                    // Array indices collapse to one element node (`[]`).
                    let node = self.child(parent, step, Kind::Array);
                    for v in arr.values {
                        self.flatten_value(node, StepRef::ArrayElem, v, out);
                    }
                }
            }
            Some(Av::KvlistValue(kvl)) => {
                if kvl.values.is_empty() {
                    self.emit(parent, step, Value::EmptyKvlist, out);
                } else {
                    let node = self.child(parent, step, Kind::Kvlist);
                    for kv in kvl.values {
                        self.flatten_kv(node, kv, out);
                    }
                }
            }
            // Profiling-only string-table reference; OTLP says other signals
            // process it as an absent value.
            Some(Av::StringValueStrindex(_)) | None => self.emit(parent, step, Value::Null, out),
        }
    }

    fn flatten_kv(&mut self, parent: NodeId, kv: KeyValue, out: &mut Vec<Entry>) {
        // '=' is the key=value delimiter everywhere downstream (`build_kv`,
        // the interner's per-field grouping, the WAL-tail `split_kv`), so a
        // key carrying it would forge a field/value boundary. Every
        // user-controlled key passes through this single choke point, which
        // rewrites '=' to '_' and counts the rename for ingest to surface.
        let sanitized;
        let name: &str = if kv.key.is_empty() {
            // Proto3 accepts an empty key (the spec requires non-empty
            // attribute keys, but nothing on the wire enforces it), yet
            // stored bare it becomes a prefix-only field that cannot
            // round-trip through selections — degrade to "_", same as the
            // '=' rewrite, at the same choke point.
            self.sanitized_keys += 1;
            "_"
        } else if kv.key.contains('=') {
            self.sanitized_keys += 1;
            sanitized = kv.key.replace('=', "_");
            &sanitized
        } else {
            &kv.key
        };
        let step = StepRef::Field(name);
        match kv.value {
            Some(av) => self.flatten_value(parent, step, av, out),
            None => self.emit(parent, step, Value::Null, out),
        }
    }

    /// Flatten a resource's attributes under `resource.attributes.*`
    /// (consuming: payloads move into the entries).
    pub fn flatten_resource(&mut self, resource: Resource) -> Vec<Entry> {
        let mut out = Vec::new();
        if !resource.attributes.is_empty() {
            let base = self.descend(ROOT, &["resource", "attributes"]);
            for kv in resource.attributes {
                self.flatten_kv(base, kv, &mut out);
            }
        }
        out
    }

    /// Flatten an instrumentation scope: `scope.name`, `scope.version`,
    /// `scope.attributes.*`.
    pub fn flatten_scope(&mut self, scope: InstrumentationScope) -> Vec<Entry> {
        let mut out = Vec::new();
        let scope_node = self.descend(ROOT, &["scope"]);
        if !scope.name.is_empty() {
            self.emit(
                scope_node,
                StepRef::Field("name"),
                Value::Str(scope.name),
                &mut out,
            );
        }
        if !scope.version.is_empty() {
            self.emit(
                scope_node,
                StepRef::Field("version"),
                Value::Str(scope.version),
                &mut out,
            );
        }
        if !scope.attributes.is_empty() {
            let attrs = self.child(scope_node, StepRef::Field("attributes"), Kind::Kvlist);
            for kv in scope.attributes {
                self.flatten_kv(attrs, kv, &mut out);
            }
        }
        out
    }

    /// Flatten a log record's own fields — scalar fields, body, and attributes
    /// (`attributes.*`). Resource/scope context is flattened separately.
    pub fn flatten_record(&mut self, record: LogRecord) -> Vec<Entry> {
        let mut out = Vec::new();

        // Queryable scalar fields; OTLP encodes unset as 0/"" → treated as
        // absent. Identifier/timing fields are NOT emitted as entries — they
        // ride as columns on `Record` (normalized at ingest), used for row
        // ordering or per-row retrieval, not indexed facets:
        // `time_unix_nano`/`observed_time_unix_nano` (→ `ts`/`observed_ts`),
        // `trace_id`/`span_id` (near-unique identifiers), `flags`,
        // `dropped_attributes_count`.
        if record.severity_number != 0 {
            self.scalar(
                "severity_number",
                Value::Int(record.severity_number as i64),
                &mut out,
            );
        }
        if !record.severity_text.is_empty() {
            self.scalar("severity_text", Value::Str(record.severity_text), &mut out);
        }
        if !record.event_name.is_empty() {
            self.scalar("event_name", Value::Str(record.event_name), &mut out);
        }

        if let Some(body) = record.body {
            self.flatten_value(ROOT, StepRef::Field("body"), body, &mut out);
        }
        if !record.attributes.is_empty() {
            let base = self.descend(ROOT, &["attributes"]);
            for kv in record.attributes {
                self.flatten_kv(base, kv, &mut out);
            }
        }
        out
    }

    /// Flatten a profile's sample type under `profile.type` / `profile.unit`,
    /// appending to `out`. An empty string is absent, as elsewhere.
    pub fn flatten_profile_type(&mut self, sample_type: &str, unit: &str, out: &mut Vec<Entry>) {
        let profile = self.descend(ROOT, &["profile"]);
        if !sample_type.is_empty() {
            let value = Value::Str(sample_type.to_string());
            self.emit(profile, StepRef::Field("type"), value, out);
        }
        if !unit.is_empty() {
            let value = Value::Str(unit.to_string());
            self.emit(profile, StepRef::Field("unit"), value, out);
        }
    }

    /// Flatten a list of attributes under `attributes.*`, appending to `out`.
    /// Used by signals whose attributes do not arrive inside a record message
    /// (profiles resolve them from a dictionary first).
    pub fn flatten_attributes(&mut self, attributes: Vec<KeyValue>, out: &mut Vec<Entry>) {
        if attributes.is_empty() {
            return;
        }
        let base = self.descend(ROOT, &["attributes"]);
        for kv in attributes {
            self.flatten_kv(base, kv, out);
        }
    }

    /// Emit a top-level scalar record field (a leaf directly under the root).
    fn scalar(&mut self, name: &str, value: Value, out: &mut Vec<Entry>) {
        self.emit(ROOT, StepRef::Field(name), value, out);
    }

    /// Flatten a span's own fields — the queryable scalar facets (`name`, `kind`,
    /// `role`, `status.code`, `status.message`, `trace_state`), `attributes.*`, and the
    /// structured `events[]` / `links[]` lists. Facet names are OTLP field paths
    /// (the status lives under a `status` node, as in OTLP). Identifier/timing
    /// fields (`trace_id`, `span_id`, `parent_span_id`, start/duration, `flags`,
    /// the dropped counts) are carried as per-row scalars on
    /// [`crate::traces::SpanRecord`], not as entries — same split as
    /// [`Flattener::flatten_record`] for logs.
    ///
    /// Enum facets (`kind`, `status.code`) store **both** representations:
    /// - the clean name (`kind`, `status.code`) carries the user-facing **label**
    ///   (`SERVER`, `ERROR`, …) — what an operator queries; a variant unknown to
    ///   this build is labelled with its decimal number, so the label is total;
    /// - the `_`-prefixed name (`_kind`, `_status_code`) carries the raw **int**
    ///   for internal use (indexing's rollup reads `_kind`, and takes the status
    ///   from the `status.code` label); it never surfaces as a key.
    ///
    /// Defaults are stored too (`UNSPECIFIED` kind; `UNSET` status — also what
    /// an absent status object means), so they stay filterable and enumerable.
    /// This dual form is span-specific: `SpanKind`/`StatusCode` are closed enums
    /// whose labels are worth indexing, unlike the open numeric
    /// `severity_number`.
    ///
    /// `role` is derived from the span alone, so every reader sees the same
    /// value (WAL entries, chunk images, sealed files): `ROOT` when the span has
    /// no parent, else `INBOUND` (SERVER/CONSUMER: work received from a caller),
    /// `OUTBOUND` (CLIENT/PRODUCER: work sent to another service) or `INTERNAL`
    /// (everything else, UNSPECIFIED and unknown kinds included).
    ///
    /// `trace_state` is carried **verbatim** (it can carry the
    /// OpenTelemetry sampling threshold, `ot=th:`); `status.message` is emitted
    /// whenever non-empty, independent of the status code.
    pub fn flatten_span(&mut self, span: Span) -> FlattenedSpan {
        let mut out = Vec::new();

        if !span.name.is_empty() {
            self.scalar("name", Value::Str(span.name), &mut out);
        }

        // UNSPECIFIED (0) is stored as itself, never rewritten to INTERNAL.
        self.scalar("kind", Value::Str(span_kind_label(span.kind)), &mut out);
        self.scalar("_kind", Value::Int(span.kind as i64), &mut out);
        // Normalization already cleared a wrong-length parent id to empty.
        let has_parent = span.parent_span_id.iter().any(|&b| b != 0);
        let role = span_role_label(span.kind, has_parent);
        self.scalar("role", Value::Str(role.to_string()), &mut out);

        if !span.trace_state.is_empty() {
            self.scalar("trace_state", Value::Str(span.trace_state), &mut out);
        }

        // An absent status object is the OTel default: UNSET.
        let status = span.status.unwrap_or_default();
        let status_node = self.descend(ROOT, &["status"]);
        self.emit(
            status_node,
            StepRef::Field("code"),
            Value::Str(status_code_label(status.code)),
            &mut out,
        );
        self.scalar("_status_code", Value::Int(status.code as i64), &mut out);
        if !status.message.is_empty() {
            self.emit(
                status_node,
                StepRef::Field("message"),
                Value::Str(status.message),
                &mut out,
            );
        }

        if !span.attributes.is_empty() {
            let base = self.descend(ROOT, &["attributes"]);
            for kv in span.attributes {
                self.flatten_kv(base, kv, &mut out);
            }
        }

        let events = span
            .events
            .into_iter()
            .map(|ev| self.flatten_event(ev))
            .collect();
        let links = span
            .links
            .into_iter()
            .map(|link| self.flatten_link(link))
            .collect();

        FlattenedSpan {
            entries: out,
            events,
            links,
        }
    }

    /// Flatten one span event under the reserved `events.` namespace:
    /// `events.name` plus `events.attributes.*`. The name entry is emitted even
    /// for a (malformed) empty name — the sealed `EVNB` structure references a
    /// name token per event, so it must always exist; a span attribute can never
    /// collide with this namespace (span attributes live under `attributes.*`).
    fn flatten_event(&mut self, ev: SpanEvent) -> crate::traces::EventRecord {
        let events_node = self.descend(ROOT, &["events"]);
        let name = self.emit_one(events_node, StepRef::Field("name"), Value::Str(ev.name));

        let mut attributes = Vec::new();
        if !ev.attributes.is_empty() {
            let base = self.child(events_node, StepRef::Field("attributes"), Kind::Kvlist);
            for kv in ev.attributes {
                self.flatten_kv(base, kv, &mut attributes);
            }
        }
        crate::traces::EventRecord {
            time_unix_nano: ev.time_unix_nano,
            dropped_attributes_count: ev.dropped_attributes_count,
            name,
            attributes,
        }
    }

    /// Flatten one span link: attributes under `links.attributes.*`; the linked
    /// ids, `trace_state`, and flags stay structured scalars (ids are near-unique
    /// and deliberately not faceted — the same rule that keeps log correlation
    /// ids out; see `crate::logs`).
    fn flatten_link(&mut self, link: SpanLink) -> crate::traces::LinkRecord {
        let mut attributes = Vec::new();
        if !link.attributes.is_empty() {
            let base = self.descend(ROOT, &["links", "attributes"]);
            for kv in link.attributes {
                self.flatten_kv(base, kv, &mut attributes);
            }
        }
        crate::traces::LinkRecord {
            trace_id: TraceId::from_bytes(&link.trace_id).unwrap_or_default(),
            span_id: SpanId::from_bytes(&link.span_id).unwrap_or_default(),
            trace_state: link.trace_state,
            flags: link.flags,
            dropped_attributes_count: link.dropped_attributes_count,
            attributes,
        }
    }
}

/// Label for an OTLP `SpanKind`: the proto value name without its
/// `SPAN_KIND_` prefix, or the decimal number for a variant this build does
/// not know, so the label field stays total and filterable.
fn span_kind_label(kind: i32) -> String {
    match kind {
        0 => "UNSPECIFIED".to_string(),
        1 => "INTERNAL".to_string(),
        2 => "SERVER".to_string(),
        3 => "CLIENT".to_string(),
        4 => "PRODUCER".to_string(),
        5 => "CONSUMER".to_string(),
        other => other.to_string(),
    }
}

/// A span's role in its trace: `ROOT` without a parent, else by kind.
fn span_role_label(kind: i32, has_parent: bool) -> &'static str {
    if !has_parent {
        return "ROOT";
    }
    match kind {
        2 | 5 => "INBOUND",
        3 | 4 => "OUTBOUND",
        _ => "INTERNAL",
    }
}

/// Label for an OTLP `Status.StatusCode`: the proto value name without its
/// `STATUS_CODE_` prefix, or the decimal number for an unknown variant.
fn status_code_label(code: i32) -> String {
    match code {
        0 => "UNSET".to_string(),
        1 => "OK".to_string(),
        2 => "ERROR".to_string(),
        other => other.to_string(),
    }
}

impl Default for Flattener {
    fn default() -> Self {
        Self::new()
    }
}

/// A W3C trace id: a fixed 16-byte identifier. The all-zero value is the
/// OTLP/W3C "unset/invalid" sentinel. `Copy` + inline (no per-id heap allocation,
/// unlike the raw OTLP `Vec<u8>`) and `Serialize`/`Deserialize` (it is carried in
/// the WAL frame). Mirrors `sfst::TraceId`; the `ng-index` boundary converts
/// between them (this crate has no `sfst` dependency).
#[derive(Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Hash, Default, Serialize, Deserialize)]
pub struct TraceId([u8; TRACE_ID_LEN]);

/// A W3C span id: a fixed 8-byte identifier. See [`TraceId`] for the shared
/// semantics; used for both `Span.span_id` and `Span.parent_span_id`.
#[derive(Clone, Copy, PartialEq, Eq, PartialOrd, Ord, Hash, Default, Serialize, Deserialize)]
pub struct SpanId([u8; SPAN_ID_LEN]);

/// Generate the shared id API (`from_bytes`/`as_bytes`/`is_unset`/`UNSET`,
/// `From<[u8; W]>`, hex `Display`/`Debug`) for the fixed-width id newtypes.
/// Mirrors the `sfst` id types so the conversion at the `ng-index` boundary is
/// a byte copy.
macro_rules! id_newtype {
    ($ty:ident, $width:expr) => {
        impl $ty {
            /// The all-zero "unset/invalid" id (OTLP/W3C sentinel).
            pub const UNSET: Self = Self([0u8; $width]);

            /// Parse **exactly** `$width` bytes; `None` for any other length. An
            /// empty/wrong-length id is the caller's to map (commonly
            /// `.unwrap_or_default()` → [`UNSET`](Self::UNSET)). Ingest normalization
            /// (`normalize_log_request`/`normalize_trace_request`) already clears
            /// wrong-length ids to empty, so a conformant id round-trips.
            pub fn from_bytes(bytes: &[u8]) -> Option<Self> {
                <[u8; $width]>::try_from(bytes).ok().map(Self)
            }

            /// The raw fixed-width bytes.
            pub fn as_bytes(&self) -> &[u8; $width] {
                &self.0
            }

            /// Whether this is the all-zero unset/invalid sentinel.
            pub fn is_unset(&self) -> bool {
                self.0 == [0u8; $width]
            }
        }

        impl From<[u8; $width]> for $ty {
            fn from(bytes: [u8; $width]) -> Self {
                Self(bytes)
            }
        }

        impl std::fmt::Display for $ty {
            /// Lowercase hex, the W3C trace-context text format.
            fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
                for b in &self.0 {
                    write!(f, "{b:02x}")?;
                }
                Ok(())
            }
        }

        impl std::fmt::Debug for $ty {
            /// Hex (via [`std::fmt::Display`]) so `{:?}`/log output is the readable W3C id.
            fn fmt(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
                write!(f, concat!(stringify!($ty), "({})"), self)
            }
        }
    };
}

id_newtype!(TraceId, TRACE_ID_LEN);
id_newtype!(SpanId, SPAN_ID_LEN);

/// OTLP/W3C fixed id widths (`opentelemetry/proto/logs/v1/logs.proto`): a
/// `trace_id` is 16 bytes, a `span_id` is 8 bytes, each empty if unset.
pub const TRACE_ID_LEN: usize = 16;
pub const SPAN_ID_LEN: usize = 8;

/// How many malformed ids a single export request carried (wrong-length, non-empty).
#[derive(Debug, Default, Clone, Copy, PartialEq, Eq)]
pub struct MalformedIds {
    pub trace: u64,
    pub span: u64,
}

impl MalformedIds {
    pub fn any(self) -> bool {
        self.trace > 0 || self.span > 0
    }
}

/// Inclusive client-timestamp acceptance window `[min_ns, max_ns]` for
/// ingestion, signal-neutral. Logs judge a record's resolved `time_unix_nano`
/// against it (`crate::logs::normalize_log_request`); traces judge the span's
/// whole `[start, effective end]` interval
/// (`crate::traces::normalize_trace_request`). Out-of-window items are dropped
/// and counted as `rejected`.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub struct TimeBounds {
    pub min_ns: u64,
    pub max_ns: u64,
}

/// Render a typed value's half of the canonical `key=value` form, appended to
/// `out`: strings raw, ints/doubles decimal, bools `true`/`false`, bytes
/// lowercase hex, `Null` nothing, the flatten-only empties structurally
/// (`[]`/`{}`). This is the single canonical rendering shared by the
/// flattener's emit-time hash and SFST indexing, so both agree on the exact
/// `key=value` bytes.
pub fn append_value(value: &Value, out: &mut String) {
    use std::fmt::Write as _;
    match value {
        Value::Null => {}
        Value::Bool(b) => out.push_str(if *b { "true" } else { "false" }),
        Value::Int(i) => {
            let _ = write!(out, "{i}");
        }
        Value::Double(d) => {
            let _ = write!(out, "{d}");
        }
        Value::Str(s) => out.push_str(s),
        Value::Bytes(b) => {
            for byte in b {
                let _ = write!(out, "{byte:02x}");
            }
        }
        Value::EmptyArray => out.push_str("[]"),
        Value::EmptyKvlist => out.push_str("{}"),
    }
}

/// Build `path=value` into `out` (cleared first).
pub fn build_kv(path: &str, value: &Value, out: &mut String) {
    out.clear();
    out.push_str(path);
    out.push('=');
    append_value(value, out);
}

/// `xxhash64(path=value)` with seed 0 — the hash an SFST-style interner keys on.
pub(crate) fn hash_kv(path: &str, value: &Value, buf: &mut String) -> u64 {
    build_kv(path, value, buf);
    let mut h = twox_hash::XxHash64::default();
    h.write(buf.as_bytes());
    h.finish()
}

/// Bincode config for the flattened-frame payload (the standard fixed config).
fn frame_config() -> impl bincode::config::Config {
    bincode::config::standard()
}

/// Bincode-encode any flattened-frame payload `T`. The single codec the
/// per-signal `encode_*_frame` wrappers delegate to, so logs and traces ride the
/// identical `frame_config` — the two cannot drift apart.
pub(crate) fn encode<T: Serialize>(req: &T) -> Result<Vec<u8>, bincode::error::EncodeError> {
    bincode::serde::encode_to_vec(req, frame_config())
}

/// Bincode-decode a flattened-frame payload `T` — the counterpart to [`encode`].
pub(crate) fn decode<T: DeserializeOwned>(bytes: &[u8]) -> Result<T, bincode::error::DecodeError> {
    Ok(bincode::serde::decode_from_slice(bytes, frame_config())?.0)
}
