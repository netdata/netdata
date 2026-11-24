//! OTel **profiles** flattening: the request/record types, the flatten entry
//! point, and the profile frame codec. The profiles analog of [`crate::traces`],
//! built on the same neutral substrate in [`crate::common`]; distinct types keep
//! the logs and traces paths untouched.
//!
//! The wire format (`opentelemetry.proto.profiles.v1development`) is Alpha and
//! index-based: samples reference stacks, attributes and links in a
//! request-level dictionary. Nothing of that shape is stored. One wire `Sample`
//! → one row:
//! - per-row columns from [`SampleRecord`]: `ts` (row key), `value`,
//!   `stack_id`, `trace_id`/`span_id` (from the sample's link);
//! - interned facets: `resource.attributes.*`, `scope.*`, `profile.type`,
//!   `profile.unit`, and `attributes.*` (the profile's and the sample's own);
//! - the call stacks, resolved to frame names, in the frame's
//!   [`StackDictionary`], keyed by a content hash so the same stack has the same
//!   id in every frame, file and node.
//!
//! [`prepare_profile_frame`] is the single resolve → flatten → encode recipe.
//! Same frame rule as logs and traces: positional bincode with no inner
//! version — the WAL header's `payload_format` id
//! ([`PROFILE_FRAME_PAYLOAD_FORMAT`]) carries the version.

use std::hash::Hasher;

use hashbrown::HashMap;
use serde::{Deserialize, Serialize};

use opentelemetry_proto::tonic::collector::profiles::v1development::ExportProfilesServiceRequest;
use opentelemetry_proto::tonic::common::v1::{AnyValue, KeyValue, any_value::Value as Av};
use opentelemetry_proto::tonic::profiles::v1development::{
    Location, Profile, ProfilesDictionary, Sample,
};

use crate::common::*;

/// The location attribute that carries a frame's runtime (`native`, `kernel`,
/// `jvm`, ...), per the OpenTelemetry profiles semantic conventions.
const FRAME_TYPE_ATTRIBUTE: &str = "profile.frame.type";

/// Frames kept per stack. A deeper stack keeps its leaf-side frames and gets
/// [`TRUNCATED_FRAME`] as its root, so one request cannot store unbounded stacks.
pub const MAX_STACK_DEPTH: usize = 512;

/// The synthetic root frame of a stack cut at [`MAX_STACK_DEPTH`].
pub const TRUNCATED_FRAME: &str = "[truncated]";

/// The name of a frame the sender could not describe at all.
pub const UNKNOWN_FRAME: &str = "[unknown]";

/// A flattened **profiles** request — the profiles analog of
/// [`crate::traces::FlattenedTraceRequest`]: one shared schema tree, the OTLP
/// grouping, and the stacks the rows reference.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct FlattenedProfileRequest {
    pub tree: SchemaTree,
    pub resources: Vec<ProfileResourceGroup>,
    pub stacks: StackDictionary,
}

/// One resource and the scope groups under it.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct ProfileResourceGroup {
    pub resource: Vec<Entry>,
    pub scopes: Vec<ProfileScopeGroup>,
}

/// One scope and the samples under it (all profiles of the scope together; the
/// profile a sample came from is carried by its `profile.*` entries).
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct ProfileScopeGroup {
    pub scope: Vec<Entry>,
    pub samples: Vec<SampleRecord>,
}

/// One profile sample: its per-row columns and its flattened entries.
///
/// `ts` is the sample's earliest timestamp, or the profile's start time when
/// the sample has none. `value` is the sum of the sample's values, or its
/// number of timestamps when it carries no values (one observation each).
/// `stack_id` references [`StackDictionary::stacks`]. Absent or malformed link
/// ids are the all-zero UNSET sentinel.
#[derive(Debug, Clone, PartialEq, Serialize, Deserialize)]
pub struct SampleRecord {
    pub ts: i64,
    pub value: i64,
    pub stack_id: u64,
    pub trace_id: TraceId,
    pub span_id: SpanId,
    pub entries: Vec<Entry>,
}

/// The call stacks referenced by a set of rows, self-contained: frames point
/// into `strings`, stacks point into `frames`.
#[derive(Debug, Clone, Default, PartialEq, Serialize, Deserialize)]
pub struct StackDictionary {
    pub strings: Vec<String>,
    pub frames: Vec<FrameRecord>,
    pub stacks: Vec<StackRecord>,
}

/// One frame: its display name and its runtime, as indexes into
/// [`StackDictionary::strings`]. The name is the function name, or
/// `file+0xaddress` when the sender had no symbol.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Hash, Serialize, Deserialize)]
pub struct FrameRecord {
    pub name: u32,
    pub kind: u32,
}

/// One stack: its content hash and its frames, leaf first, as indexes into
/// [`StackDictionary::frames`].
#[derive(Debug, Clone, PartialEq, Eq, Serialize, Deserialize)]
pub struct StackRecord {
    pub id: u64,
    pub frames: Vec<u32>,
}

impl StackDictionary {
    /// The `(name, kind)` strings of one frame.
    pub fn frame(&self, index: u32) -> Option<(&str, &str)> {
        let frame = self.frames.get(index as usize)?;
        Some((
            self.strings.get(frame.name as usize)?.as_str(),
            self.strings.get(frame.kind as usize)?.as_str(),
        ))
    }
}

/// The content hash of a stack: `xxhash64` over each frame's name and kind,
/// leaf first. Depends only on what the frames say, never on dictionary
/// positions, so independent senders and files agree on it.
pub fn stack_id<'a>(frames: impl Iterator<Item = (&'a str, &'a str)>) -> u64 {
    let mut h = twox_hash::XxHash64::default();
    for (name, kind) in frames {
        h.write(name.as_bytes());
        h.write_u8(0);
        h.write(kind.as_bytes());
        h.write_u8(1);
    }
    h.finish()
}

/// Builds a [`StackDictionary`], interning strings, frames and stacks.
#[derive(Default)]
struct StackBuilder {
    dict: StackDictionary,
    strings: HashMap<String, u32>,
    frames: HashMap<FrameRecord, u32>,
    stacks: HashMap<u64, ()>,
}

impl StackBuilder {
    fn string(&mut self, s: &str) -> u32 {
        if let Some(&i) = self.strings.get(s) {
            return i;
        }
        let i = self.dict.strings.len() as u32;
        self.dict.strings.push(s.to_string());
        self.strings.insert(s.to_string(), i);
        i
    }

    fn frame(&mut self, name: &str, kind: &str) -> u32 {
        let record = FrameRecord {
            name: self.string(name),
            kind: self.string(kind),
        };
        if let Some(&i) = self.frames.get(&record) {
            return i;
        }
        let i = self.dict.frames.len() as u32;
        self.dict.frames.push(record);
        self.frames.insert(record, i);
        i
    }

    /// Intern a stack given its frames (leaf first) and return its id.
    fn stack(&mut self, frames: Vec<u32>) -> u64 {
        let id = stack_id(frames.iter().filter_map(|&f| self.dict.frame(f)));
        if self.stacks.insert(id, ()).is_none() {
            self.dict.stacks.push(StackRecord { id, frames });
        }
        id
    }
}

/// Read access to the wire dictionary with every index checked: a negative or
/// out-of-range index reads as absent.
struct Wire<'a> {
    dict: &'a ProfilesDictionary,
}

fn at<T>(table: &[T], index: i32) -> Option<&T> {
    usize::try_from(index).ok().and_then(|i| table.get(i))
}

impl<'a> Wire<'a> {
    fn string(&self, index: i32) -> &'a str {
        at(&self.dict.string_table, index).map_or("", String::as_str)
    }

    /// The attribute at `index` as an owned `KeyValue` with string-table
    /// references resolved, ready for the shared flattener.
    fn attribute(&self, index: i32) -> Option<KeyValue> {
        let attr = at(&self.dict.attribute_table, index)?;
        let key = self.string(attr.key_strindex);
        if key.is_empty() {
            return None;
        }
        Some(KeyValue {
            key: key.to_string(),
            value: attr.value.clone().map(|v| self.resolve_value(v)),
            ..Default::default()
        })
    }

    fn resolve_value(&self, value: AnyValue) -> AnyValue {
        match value.value {
            Some(Av::StringValueStrindex(i)) => AnyValue {
                value: Some(Av::StringValue(self.string(i).to_string())),
            },
            _ => value,
        }
    }

    fn attributes(&self, indices: &[i32]) -> Vec<KeyValue> {
        indices.iter().filter_map(|&i| self.attribute(i)).collect()
    }

    /// The string value of the attribute named `key` among `indices`.
    fn string_attribute(&self, indices: &[i32], key: &str) -> &'a str {
        for &i in indices {
            let Some(attr) = at(&self.dict.attribute_table, i) else {
                continue;
            };
            if self.string(attr.key_strindex) != key {
                continue;
            }
            return match attr.value.as_ref().and_then(|v| v.value.as_ref()) {
                Some(Av::StringValue(s)) => s.as_str(),
                Some(Av::StringValueStrindex(i)) => self.string(*i),
                _ => "",
            };
        }
        ""
    }
}

/// Append the frames of one wire location (leaf first: an inlined callee comes
/// before its caller) to `out`.
fn location_frames(wire: &Wire<'_>, loc: &Location, stacks: &mut StackBuilder, out: &mut Vec<u32>) {
    let kind = wire.string_attribute(&loc.attribute_indices, FRAME_TYPE_ATTRIBUTE);
    let mut named = false;
    for line in &loc.lines {
        let name = at(&wire.dict.function_table, line.function_index)
            .map_or("", |f| wire.string(f.name_strindex));
        if !name.is_empty() {
            out.push(stacks.frame(name, kind));
            named = true;
        }
    }
    if named {
        return;
    }
    // No symbol from the sender: name the frame by its file and address, the
    // only stable identity it has.
    let file = at(&wire.dict.mapping_table, loc.mapping_index)
        .map_or("", |m| wire.string(m.filename_strindex));
    let file = file.rsplit('/').next().unwrap_or(file);
    let name = match (file.is_empty(), loc.address) {
        (true, 0) => UNKNOWN_FRAME.to_string(),
        (true, address) => format!("0x{address:x}"),
        (false, address) => format!("{file}+0x{address:x}"),
    };
    out.push(stacks.frame(&name, kind));
}

/// Resolve the wire stack at `stack_index` and intern it. `None` when the
/// index does not exist: the sample cannot be attributed and is rejected.
fn resolve_stack(wire: &Wire<'_>, stack_index: i32, stacks: &mut StackBuilder) -> Option<u64> {
    let stack = at(&wire.dict.stack_table, stack_index)?;
    let mut frames = Vec::with_capacity(stack.location_indices.len().min(MAX_STACK_DEPTH));
    for &loc_index in &stack.location_indices {
        if frames.len() >= MAX_STACK_DEPTH {
            frames.truncate(MAX_STACK_DEPTH - 1);
            frames.push(stacks.frame(TRUNCATED_FRAME, ""));
            break;
        }
        match at(&wire.dict.location_table, loc_index) {
            Some(loc) => location_frames(wire, loc, stacks, &mut frames),
            None => frames.push(stacks.frame(UNKNOWN_FRAME, "")),
        }
    }
    if frames.len() > MAX_STACK_DEPTH {
        frames.truncate(MAX_STACK_DEPTH - 1);
        frames.push(stacks.frame(TRUNCATED_FRAME, ""));
    }
    Some(stacks.stack(frames))
}

/// What flattening one request observed — the profiles analog of
/// [`crate::traces::TraceNormalization`].
#[derive(Debug, Default, Clone, Copy, PartialEq, Eq)]
pub struct ProfileNormalization {
    /// Malformed (non-empty, wrong-length) link ids cleared to absent.
    pub bad_ids: MalformedIds,
    /// Samples kept.
    pub records: usize,
    /// `(min, max)` of the kept rows' `ts`. `None` when no samples were kept.
    pub ts_range: Option<(u64, u64)>,
    /// Samples dropped: outside the ingestion [`TimeBounds`], without a value,
    /// or referencing a stack that the dictionary does not have.
    pub rejected: usize,
}

struct SampleContext<'a> {
    wire: &'a Wire<'a>,
    profile: &'a Profile,
    profile_entries: &'a [Entry],
    fallback_base_ns: u64,
    bounds: Option<TimeBounds>,
}

/// Resolve one wire sample into a row, or `None` when it is rejected.
fn flatten_sample(
    ctx: &SampleContext<'_>,
    sample: &Sample,
    flattener: &mut Flattener,
    stacks: &mut StackBuilder,
    stack_cache: &mut HashMap<i32, Option<u64>>,
    norm: &mut ProfileNormalization,
    fallback_offset: &mut u64,
) -> Option<SampleRecord> {
    let value = if sample.values.is_empty() {
        i64::try_from(sample.timestamps_unix_nano.len()).unwrap_or(i64::MAX)
    } else {
        sample
            .values
            .iter()
            .fold(0i64, |acc, &v| acc.saturating_add(v))
    };
    if value == 0 {
        return None;
    }

    let raw_ts = sample
        .timestamps_unix_nano
        .iter()
        .copied()
        .min()
        .unwrap_or(ctx.profile.time_unix_nano);
    let ts = if raw_ts == 0 {
        // Server-stamped, so exempt from the client-time bounds.
        *fallback_offset += 1;
        ctx.fallback_base_ns.saturating_add(*fallback_offset)
    } else {
        if let Some(b) = ctx.bounds
            && (raw_ts < b.min_ns || raw_ts > b.max_ns)
        {
            return None;
        }
        raw_ts
    };

    let stack_id = (*stack_cache
        .entry(sample.stack_index)
        .or_insert_with(|| resolve_stack(ctx.wire, sample.stack_index, stacks)))?;

    let (mut trace_id, mut span_id) = (TraceId::UNSET, SpanId::UNSET);
    if let Some(link) = at(&ctx.wire.dict.link_table, sample.link_index) {
        match TraceId::from_bytes(&link.trace_id) {
            Some(id) => trace_id = id,
            None if !link.trace_id.is_empty() => norm.bad_ids.trace += 1,
            None => {}
        }
        match SpanId::from_bytes(&link.span_id) {
            Some(id) => span_id = id,
            None if !link.span_id.is_empty() => norm.bad_ids.span += 1,
            None => {}
        }
    }

    let mut entries = ctx.profile_entries.to_vec();
    flattener.flatten_attributes(ctx.wire.attributes(&sample.attribute_indices), &mut entries);

    norm.records += 1;
    Some(SampleRecord {
        ts: i64::try_from(ts).unwrap_or(i64::MAX),
        value,
        stack_id,
        trace_id,
        span_id,
        entries,
    })
}

/// Flatten a decoded **profiles** request: resolve every sample against the
/// request dictionary, apply the ingestion time bounds, and build the stored
/// form. Samples with a zero timestamp are stamped `fallback_base_ns + k`
/// (strictly increasing per frame). Scopes and resources left without samples
/// are dropped, so their attributes are never interned as zero-row values.
///
/// Also returns the number of attribute keys sanitized, as
/// [`crate::traces::flatten_trace_request`] does.
pub fn flatten_profile_request(
    request: ExportProfilesServiceRequest,
    fallback_base_ns: u64,
    bounds: Option<TimeBounds>,
) -> (FlattenedProfileRequest, ProfileNormalization, u64) {
    let empty = ProfilesDictionary::default();
    let wire = Wire {
        dict: request.dictionary.as_ref().unwrap_or(&empty),
    };
    let mut flattener = Flattener::new();
    let mut stacks = StackBuilder::default();
    let mut stack_cache: HashMap<i32, Option<u64>> = HashMap::new();
    let mut norm = ProfileNormalization::default();
    let mut fallback_offset = 0u64;
    let (mut min, mut max) = (u64::MAX, 0u64);

    let mut resources = Vec::with_capacity(request.resource_profiles.len());
    for rp in request.resource_profiles {
        let mut scopes = Vec::with_capacity(rp.scope_profiles.len());
        for sp in rp.scope_profiles {
            let mut samples = Vec::new();
            for profile in &sp.profiles {
                let mut profile_entries = Vec::new();
                let sample_type = profile.sample_type.as_ref();
                flattener.flatten_profile_type(
                    wire.string(sample_type.map_or(0, |t| t.type_strindex)),
                    wire.string(sample_type.map_or(0, |t| t.unit_strindex)),
                    &mut profile_entries,
                );
                flattener.flatten_attributes(
                    wire.attributes(&profile.attribute_indices),
                    &mut profile_entries,
                );
                let ctx = SampleContext {
                    wire: &wire,
                    profile,
                    profile_entries: &profile_entries,
                    fallback_base_ns,
                    bounds,
                };
                for sample in &profile.samples {
                    match flatten_sample(
                        &ctx,
                        sample,
                        &mut flattener,
                        &mut stacks,
                        &mut stack_cache,
                        &mut norm,
                        &mut fallback_offset,
                    ) {
                        Some(record) => {
                            min = min.min(record.ts as u64);
                            max = max.max(record.ts as u64);
                            samples.push(record);
                        }
                        None => norm.rejected += 1,
                    }
                }
            }
            if samples.is_empty() {
                continue;
            }
            let scope = sp
                .scope
                .map(|s| flattener.flatten_scope(s))
                .unwrap_or_default();
            scopes.push(ProfileScopeGroup { scope, samples });
        }
        if scopes.is_empty() {
            continue;
        }
        let resource = rp
            .resource
            .map(|r| flattener.flatten_resource(r))
            .unwrap_or_default();
        resources.push(ProfileResourceGroup { resource, scopes });
    }
    if norm.records > 0 {
        norm.ts_range = Some((min, max));
    }
    let sanitized_keys = flattener.sanitized_keys();
    (
        FlattenedProfileRequest {
            tree: flattener.into_tree(),
            resources,
            stacks: stacks.dict,
        },
        norm,
        sanitized_keys,
    )
}

/// A profiles request fully prepared for a WAL frame — the profiles analog of
/// [`crate::traces::PreparedTraceFrame`].
#[derive(Debug, Clone)]
pub struct PreparedProfileFrame {
    /// The bincode-encoded flattened-frame payload; empty when `records == 0`.
    pub data: Vec<u8>,
    /// Samples in the frame.
    pub records: usize,
    /// `(min, max)` of the rows' `ts`. `None` iff `records == 0`.
    pub ts_range: Option<(u64, u64)>,
    /// Malformed link ids cleared (already warned).
    pub bad_ids: MalformedIds,
    /// Attribute keys sanitized during flattening (already warned).
    pub sanitized_keys: u64,
    /// Samples dropped (see [`ProfileNormalization::rejected`]).
    pub rejected: usize,
}

/// The single owner of the profiles frame-payload recipe: resolve and flatten
/// ([`flatten_profile_request`]) → bincode-encode ([`encode_profile_frame`]).
/// Logs the aggregated per-request warnings itself.
pub fn prepare_profile_frame(
    req: ExportProfilesServiceRequest,
    fallback_base_ns: u64,
    bounds: Option<TimeBounds>,
) -> Result<PreparedProfileFrame, bincode::error::EncodeError> {
    let (flattened, norm, sanitized_keys) = flatten_profile_request(req, fallback_base_ns, bounds);
    if norm.records == 0 {
        return Ok(PreparedProfileFrame {
            data: Vec::new(),
            records: 0,
            ts_range: None,
            bad_ids: norm.bad_ids,
            sanitized_keys: 0,
            rejected: norm.rejected,
        });
    }
    if norm.bad_ids.any() {
        tracing::warn!(
            bad_trace_ids = norm.bad_ids.trace,
            bad_span_ids = norm.bad_ids.span,
            "dropped malformed profile link ids at ingest (expected {}/{} bytes); stored as zero",
            TRACE_ID_LEN,
            SPAN_ID_LEN,
        );
    }
    if sanitized_keys > 0 {
        tracing::warn!(
            sanitized_keys,
            "sanitized attribute keys at ingest ('=' rewritten to '_' — the key=value \
             delimiter — and empty keys degraded to '_')",
        );
    }
    let data = encode_profile_frame(&flattened)?;
    Ok(PreparedProfileFrame {
        data,
        records: norm.records,
        ts_range: norm.ts_range,
        bad_ids: norm.bad_ids,
        sanitized_keys,
        rejected: norm.rejected,
    })
}

/// WAL `payload_format` id of the bincode [`FlattenedProfileRequest`] frame
/// codec — same append-only id space as
/// [`crate::logs::LOG_FRAME_PAYLOAD_FORMAT`] and
/// [`crate::traces::TRACE_FRAME_PAYLOAD_FORMAT`].
pub const PROFILE_FRAME_PAYLOAD_FORMAT: u16 = 4;

/// Encode a [`FlattenedProfileRequest`] to the bincode bytes stored in a
/// profiles WAL frame.
pub fn encode_profile_frame(
    req: &FlattenedProfileRequest,
) -> Result<Vec<u8>, bincode::error::EncodeError> {
    crate::common::encode(req)
}

/// Decode a profiles WAL frame's bincode payload.
pub fn decode_profile_frame(
    bytes: &[u8],
) -> Result<FlattenedProfileRequest, bincode::error::DecodeError> {
    crate::common::decode(bytes)
}

#[cfg(test)]
mod tests {
    use super::*;
    use opentelemetry_proto::tonic::common::v1::InstrumentationScope;
    use opentelemetry_proto::tonic::profiles::v1development::{
        Function, KeyValueAndUnit, Line, Link, Mapping, ResourceProfiles, ScopeProfiles, Stack,
        ValueType,
    };
    use opentelemetry_proto::tonic::resource::v1::Resource;

    const T0: u64 = 1_700_000_000_000_000_000;

    fn string_value(s: &str) -> Option<AnyValue> {
        Some(AnyValue {
            value: Some(Av::StringValue(s.to_string())),
        })
    }

    /// Strings: 0 "", 1 samples, 2 count, 3 main, 4 work, 5 inlined, 6 /usr/bin/app,
    /// 7 profile.frame.type, 8 native, 9 thread.name, 10 worker.
    /// Functions: 1 main, 2 work, 3 inlined. Mapping 1: /usr/bin/app.
    /// Locations: 1 main, 2 work (with `inlined` inlined into it), 3 unsymbolized
    /// at 0x1f in mapping 1, all `native`. Stack 1: [3, 2, 1] leaf first.
    fn dictionary() -> ProfilesDictionary {
        let strings = [
            "",
            "samples",
            "count",
            "main",
            "work",
            "inlined",
            "/usr/bin/app",
            FRAME_TYPE_ATTRIBUTE,
            "native",
            "thread.name",
            "worker",
        ];
        let function = |name| Function {
            name_strindex: name,
            ..Default::default()
        };
        let line = |function_index| Line {
            function_index,
            ..Default::default()
        };
        let location = |mapping_index, address, lines| Location {
            mapping_index,
            address,
            lines,
            attribute_indices: vec![1],
        };
        ProfilesDictionary {
            string_table: strings.iter().map(|s| s.to_string()).collect(),
            function_table: vec![Function::default(), function(3), function(4), function(5)],
            mapping_table: vec![
                Mapping::default(),
                Mapping {
                    filename_strindex: 6,
                    ..Default::default()
                },
            ],
            location_table: vec![
                Location::default(),
                location(1, 0x10, vec![line(1)]),
                location(1, 0x20, vec![line(3), line(2)]),
                location(1, 0x1f, vec![]),
            ],
            stack_table: vec![
                Stack::default(),
                Stack {
                    location_indices: vec![3, 2, 1],
                },
            ],
            attribute_table: vec![
                KeyValueAndUnit::default(),
                KeyValueAndUnit {
                    key_strindex: 7,
                    value: string_value("native"),
                    unit_strindex: 0,
                },
                KeyValueAndUnit {
                    key_strindex: 9,
                    value: Some(AnyValue {
                        value: Some(Av::StringValueStrindex(10)),
                    }),
                    unit_strindex: 0,
                },
            ],
            link_table: vec![
                Link::default(),
                Link {
                    trace_id: vec![7; TRACE_ID_LEN],
                    span_id: vec![9; SPAN_ID_LEN],
                },
            ],
        }
    }

    fn request(samples: Vec<Sample>) -> ExportProfilesServiceRequest {
        ExportProfilesServiceRequest {
            resource_profiles: vec![ResourceProfiles {
                resource: Some(Resource {
                    attributes: vec![KeyValue {
                        key: "service.name".to_string(),
                        value: string_value("checkout"),
                        ..Default::default()
                    }],
                    ..Default::default()
                }),
                scope_profiles: vec![ScopeProfiles {
                    scope: Some(InstrumentationScope {
                        name: "test".to_string(),
                        ..Default::default()
                    }),
                    profiles: vec![Profile {
                        sample_type: Some(ValueType {
                            type_strindex: 1,
                            unit_strindex: 2,
                        }),
                        samples,
                        time_unix_nano: T0,
                        ..Default::default()
                    }],
                    ..Default::default()
                }],
                ..Default::default()
            }],
            dictionary: Some(dictionary()),
        }
    }

    fn sample(timestamps: Vec<u64>, values: Vec<i64>) -> Sample {
        Sample {
            stack_index: 1,
            attribute_indices: vec![2],
            link_index: 1,
            values,
            timestamps_unix_nano: timestamps,
        }
    }

    fn rows(flat: &FlattenedProfileRequest) -> Vec<&SampleRecord> {
        flat.resources
            .iter()
            .flat_map(|r| &r.scopes)
            .flat_map(|s| &s.samples)
            .collect()
    }

    fn leaves(flat: &FlattenedProfileRequest, row: &SampleRecord) -> Vec<(String, Value)> {
        let mut all = flat.resources[0].resource.clone();
        all.extend(flat.resources[0].scopes[0].scope.clone());
        all.extend(row.entries.clone());
        flat.tree
            .resolve(&all)
            .into_iter()
            .map(|l| (l.path, l.value))
            .collect()
    }

    fn stack_names(dict: &StackDictionary, id: u64) -> Vec<(String, String)> {
        let stack = dict.stacks.iter().find(|s| s.id == id).expect("stack");
        stack
            .frames
            .iter()
            .map(|&f| {
                let (name, kind) = dict.frame(f).expect("frame");
                (name.to_string(), kind.to_string())
            })
            .collect()
    }

    #[test]
    fn sample_becomes_row_with_columns_facets_and_stack() {
        let req = request(vec![sample(vec![T0 + 30, T0 + 10, T0 + 20], vec![])]);
        let (flat, norm, sanitized) = flatten_profile_request(req, T0, None);

        assert_eq!(sanitized, 0);
        assert_eq!(
            norm,
            ProfileNormalization {
                bad_ids: MalformedIds::default(),
                records: 1,
                ts_range: Some((T0 + 10, T0 + 10)),
                rejected: 0,
            }
        );
        let rows = rows(&flat);
        assert_eq!(rows.len(), 1);
        let row = rows[0];
        assert_eq!(
            (row.ts, row.value, row.trace_id, row.span_id),
            (
                (T0 + 10) as i64,
                3,
                TraceId::from_bytes(&[7; TRACE_ID_LEN]).unwrap(),
                SpanId::from_bytes(&[9; SPAN_ID_LEN]).unwrap(),
            )
        );
        assert_eq!(
            leaves(&flat, row),
            vec![
                (
                    "resource.attributes.service.name".to_string(),
                    Value::Str("checkout".to_string())
                ),
                ("scope.name".to_string(), Value::Str("test".to_string())),
                (
                    "profile.type".to_string(),
                    Value::Str("samples".to_string())
                ),
                ("profile.unit".to_string(), Value::Str("count".to_string())),
                (
                    "attributes.thread.name".to_string(),
                    Value::Str("worker".to_string())
                ),
            ]
        );
        let native = |name: &str| (name.to_string(), "native".to_string());
        assert_eq!(
            stack_names(&flat.stacks, row.stack_id),
            vec![
                native("app+0x1f"),
                native("inlined"),
                native("work"),
                native("main")
            ]
        );
    }

    #[test]
    fn value_is_the_sum_of_values_when_present() {
        let req = request(vec![sample(vec![T0, T0 + 1], vec![40, 2])]);
        let (flat, _, _) = flatten_profile_request(req, T0, None);
        assert_eq!(rows(&flat)[0].value, 42);
    }

    #[test]
    fn rejected_samples_are_counted_and_leave_nothing_behind() {
        let cases: std::collections::BTreeMap<&str, Sample> = [
            ("no value", sample(vec![], vec![])),
            ("before window", sample(vec![T0 - 10], vec![])),
            ("after window", sample(vec![T0 + 1000], vec![])),
            (
                "unknown stack",
                Sample {
                    stack_index: 99,
                    ..sample(vec![T0], vec![])
                },
            ),
            (
                "negative stack",
                Sample {
                    stack_index: -1,
                    ..sample(vec![T0], vec![])
                },
            ),
        ]
        .into_iter()
        .collect();
        let bounds = Some(TimeBounds {
            min_ns: T0,
            max_ns: T0 + 100,
        });
        for (name, rejected) in cases {
            let (flat, norm, _) = flatten_profile_request(request(vec![rejected]), T0, bounds);
            assert_eq!(
                (
                    norm.records,
                    norm.rejected,
                    norm.ts_range,
                    flat.resources.len()
                ),
                (0, 1, None, 0),
                "{name}"
            );
        }
    }

    #[test]
    fn zero_timestamp_is_server_stamped_and_exempt_from_bounds() {
        let mut req = request(vec![sample(vec![], vec![5]), sample(vec![], vec![6])]);
        req.resource_profiles[0].scope_profiles[0].profiles[0].time_unix_nano = 0;
        let bounds = Some(TimeBounds {
            min_ns: T0 + 500,
            max_ns: T0 + 600,
        });
        let (flat, norm, _) = flatten_profile_request(req, T0, bounds);
        let ts: Vec<i64> = rows(&flat).iter().map(|r| r.ts).collect();
        assert_eq!(ts, vec![(T0 + 1) as i64, (T0 + 2) as i64]);
        assert_eq!(norm.ts_range, Some((T0 + 1, T0 + 2)));
    }

    #[test]
    fn malformed_link_ids_are_cleared_and_counted() {
        let mut req = request(vec![sample(vec![T0], vec![])]);
        let link = &mut req.dictionary.as_mut().unwrap().link_table[1];
        link.trace_id = vec![1, 2, 3];
        link.span_id = vec![4];
        let (flat, norm, _) = flatten_profile_request(req, T0, None);
        let row = rows(&flat)[0];
        assert_eq!((row.trace_id, row.span_id), (TraceId::UNSET, SpanId::UNSET));
        assert_eq!(norm.bad_ids, MalformedIds { trace: 1, span: 1 });
    }

    #[test]
    fn stack_id_does_not_depend_on_dictionary_positions() {
        let first = request(vec![sample(vec![T0], vec![])]);
        let mut second = request(vec![sample(vec![T0], vec![])]);
        // Same stack content, different table positions.
        let dict = second.dictionary.as_mut().unwrap();
        dict.string_table.push("padding".to_string());
        dict.stack_table.insert(1, Stack::default());
        second.resource_profiles[0].scope_profiles[0].profiles[0].samples[0].stack_index = 2;

        let (a, _, _) = flatten_profile_request(first, T0, None);
        let (b, _, _) = flatten_profile_request(second, T0, None);
        assert_eq!(rows(&a)[0].stack_id, rows(&b)[0].stack_id);
    }

    #[test]
    fn deep_stack_keeps_leaf_side_and_gets_truncation_root() {
        let mut req = request(vec![sample(vec![T0], vec![])]);
        let dict = req.dictionary.as_mut().unwrap();
        dict.stack_table[1].location_indices = std::iter::once(2)
            .chain(std::iter::repeat_n(1, MAX_STACK_DEPTH * 2))
            .collect();
        let (flat, _, _) = flatten_profile_request(req, T0, None);
        let names = stack_names(&flat.stacks, rows(&flat)[0].stack_id);
        assert_eq!(names.len(), MAX_STACK_DEPTH);
        assert_eq!(names[0].0, "inlined");
        assert_eq!(names[MAX_STACK_DEPTH - 1].0, TRUNCATED_FRAME);
    }

    #[test]
    fn frame_round_trips_through_the_codec() {
        let req = request(vec![
            sample(vec![T0], vec![]),
            sample(vec![T0 + 5], vec![9]),
        ]);
        let prepared = prepare_profile_frame(req.clone(), T0, None).unwrap();
        assert_eq!((prepared.records, prepared.rejected), (2, 0));
        assert_eq!(prepared.ts_range, Some((T0, T0 + 5)));

        let decoded = decode_profile_frame(&prepared.data).unwrap();
        let (expected, _, _) = flatten_profile_request(req, T0, None);
        assert_eq!(rows(&decoded), rows(&expected));
        assert_eq!(decoded.stacks, expected.stacks);
        // Both samples share one stack: it is stored once.
        assert_eq!(decoded.stacks.stacks.len(), 1);
    }

    #[test]
    fn request_without_samples_prepares_an_empty_frame() {
        let prepared = prepare_profile_frame(request(vec![]), T0, None).unwrap();
        assert!(prepared.data.is_empty());
        assert_eq!((prepared.records, prepared.ts_range), (0, None));
    }
}
