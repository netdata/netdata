//! Netdata function wire types for `otel-profiles`.
//!
//! The transport layer between the netdata function protocol and the
//! wire-neutral `sfsq::profiles` engine. A request without a selector is
//! the view: one profile type's merged call tree and timeline over a
//! window and conditions, with `diff` compared against a second
//! selection, wrapped as `type: "profiles"`. Two selectors pick the other
//! modes, each a strict object: `info` (capability discovery) and
//! `suggest` (field names, or one field's values).
//!
//! Strictness follows the traces Function: an unknown key inside a mode
//! object, a condition or `diff` is a client error, as is naming both
//! selectors or mixing one with view parameters it does not read. An
//! unknown TOP-LEVEL key is ignored: generic Functions clients build the
//! top level and add keys of their own (such as `timeout`), so
//! [`ACCEPTED_PARAMS`] is the contract there, not a rejection.
//!
//! Request (top-level keys):
//!
//! - `after`, `before`: the window, unix seconds, with the Functions
//!   conventions: `0` or absent is unspecified (`before` → now, `after` →
//!   900 s before it), a negative value is relative.
//! - `conditions`: `[{"key", "op", "values"}]` on storage field names
//!   (`resource.attributes.service.name`, `attributes.thread.name`, ...);
//!   ops `=`, `!=`, `=~` (contains, case-insensitive), `!~`. The values of
//!   one condition OR, the conditions AND.
//! - `profile_type`: the `profile.type` to read; absent, the type with
//!   the most rows in the window.
//! - `max_nodes`: the tree's node budget ([`MAX_NODES_DEFAULT`], held to
//!   [`MAX_NODES_MIN`]..=[`MAX_NODES_MAX`]).
//! - `diff`: `{"after", "before", "conditions"}`, the baseline selection;
//!   the top-level fields are the comparison side.
//! - `suggest`: `{"key", "term", "max_items"}`, read with the top-level
//!   `after`/`before`.
//! - `tenant`: whose data the call reads.
//!
//! Sample values and their sums are 64-bit JSON numbers: beyond 2^53 a
//! JavaScript consumer reads them rounded, as it does the traces
//! Function's nanosecond values.
//!
//! Consumer: the mode dispatcher is [`super::handler`].

use serde::{Deserialize, Serialize};

use super::super::traces::StatusWire;

// ── Request ─────────────────────────────────────────────────────────

/// Request param names accepted by this function, advertised to the UI in
/// [`InfoResponse`]: exactly the top-level keys.
pub const ACCEPTED_PARAMS: &[&str] = &[
    "info",
    "suggest",
    "diff",
    "tenant",
    "after",
    "before",
    "conditions",
    "profile_type",
    "max_nodes",
];

/// The tree's node budget when the request names none.
pub const MAX_NODES_DEFAULT: usize = 4_000;
/// The smallest node budget; a smaller `max_nodes` is raised to it.
pub const MAX_NODES_MIN: usize = 100;
/// The largest node budget; a larger `max_nodes` is cut to it.
pub const MAX_NODES_MAX: usize = 20_000;

/// Most conditions one selection carries.
pub const CONDITIONS_MAX: usize = 32;
/// Most values one condition carries.
pub const CONDITION_VALUES_MAX: usize = 64;
/// Longest request string, in bytes: a key, a condition value, a profile
/// type, a suggestion term. A longer one is a client error.
pub const REQUEST_TEXT_MAX_BYTES: usize = 1024;

/// The raw top-level shape: the two mode selectors and the view's fields
/// captured presence-preserving (see [`present`]), plus `tenant`.
/// Private: deserialized only through [`OtelProfilesRequest`]'s manual
/// `Deserialize` and converted at once by [`TryFrom`].
///
/// No `deny_unknown_fields`: a top-level key that is not a field here is
/// ignored (see the module doc). The inner objects stay strict.
#[derive(Debug, Deserialize)]
struct RawOtelProfilesRequest {
    #[serde(default, deserialize_with = "present")]
    info: Option<serde_json::Value>,
    #[serde(default, deserialize_with = "present")]
    suggest: Option<serde_json::Value>,
    #[serde(default, deserialize_with = "present")]
    diff: Option<serde_json::Value>,
    #[serde(default, deserialize_with = "present")]
    after: Option<serde_json::Value>,
    #[serde(default, deserialize_with = "present")]
    before: Option<serde_json::Value>,
    #[serde(default, deserialize_with = "present")]
    conditions: Option<serde_json::Value>,
    #[serde(default, deserialize_with = "present")]
    profile_type: Option<serde_json::Value>,
    #[serde(default, deserialize_with = "present")]
    max_nodes: Option<serde_json::Value>,
    /// Tenant whose data the query reads — a scoping selector supplied by
    /// the caller, not a security boundary; omitted or invalid falls back
    /// to the default tenant (`file_registry::TenantId::resolve_query`).
    #[serde(default)]
    tenant: Option<String>,
}

/// Presence-preserving deserializer: a present-but-`null` key becomes
/// `Some(Value::Null)`, so it selects its mode (or names its field) and
/// the typed parse rejects the null, instead of reading as absent.
fn present<'de, D>(d: D) -> Result<Option<serde_json::Value>, D::Error>
where
    D: serde::Deserializer<'de>,
{
    serde_json::Value::deserialize(d).map(Some)
}

/// A validated `otel-profiles` request: one mode, plus the optional
/// call-scoping `tenant`. `Deserialize` is manual so the top level is
/// held to a JSON object (arrays and scalars are client errors).
#[derive(Debug, Clone)]
pub struct OtelProfilesRequest {
    pub tenant: Option<String>,
    pub mode: ProfilesMode,
}

/// What one `otel-profiles` call asks for. [`ProfilesMode::View`] is the
/// selector-less default.
#[derive(Debug, Clone)]
pub enum ProfilesMode {
    /// The call tree and timeline of one profile type.
    View(ViewParams),
    /// Capability discovery.
    Info,
    /// Field names, or one field's values.
    Suggest(SuggestParams),
}

impl<'de> Deserialize<'de> for OtelProfilesRequest {
    fn deserialize<D>(deserializer: D) -> Result<Self, D::Error>
    where
        D: serde::Deserializer<'de>,
    {
        struct TopLevel;
        impl<'de> serde::de::Visitor<'de> for TopLevel {
            type Value = OtelProfilesRequest;

            fn expecting(&self, f: &mut std::fmt::Formatter<'_>) -> std::fmt::Result {
                f.write_str("an otel-profiles request object")
            }

            fn visit_map<A>(self, map: A) -> Result<Self::Value, A::Error>
            where
                A: serde::de::MapAccess<'de>,
            {
                let raw = RawOtelProfilesRequest::deserialize(
                    serde::de::value::MapAccessDeserializer::new(map),
                )?;
                OtelProfilesRequest::try_from(raw).map_err(serde::de::Error::custom)
            }
        }
        deserializer.deserialize_map(TopLevel)
    }
}

impl TryFrom<RawOtelProfilesRequest> for OtelProfilesRequest {
    type Error = String;

    /// Mode resolution, then the typed parse: the selectors are counted
    /// before either is decoded, so a conflicting body reports the
    /// conflict even when a selector is also malformed.
    fn try_from(raw: RawOtelProfilesRequest) -> Result<Self, String> {
        if raw.info.is_some() && raw.suggest.is_some() {
            return Err("conflicting mode selectors: info, suggest".into());
        }
        // The fields only the view reads; `suggest` reads the window too.
        let view_only = [
            ("diff", raw.diff.is_some()),
            ("conditions", raw.conditions.is_some()),
            ("profile_type", raw.profile_type.is_some()),
            ("max_nodes", raw.max_nodes.is_some()),
        ];
        let window = [
            ("after", raw.after.is_some()),
            ("before", raw.before.is_some()),
        ];
        let refuse =
            |selector: &str, fields: &[(&str, bool)]| match fields.iter().find(|(_, set)| *set) {
                Some((name, _)) => Err(format!("cannot mix the {selector} selector with '{name}'")),
                None => Ok(()),
            };

        /// The typed parse behind an explicit object gate: serde's derived
        /// struct visitors also accept JSON sequences (positional
        /// arrays), so `is_object` is checked before delegating.
        fn typed<T: serde::de::DeserializeOwned>(
            what: &str,
            v: &serde_json::Value,
        ) -> Result<T, String> {
            if !v.is_object() {
                return Err(format!("invalid {what}: expected an object"));
            }
            T::deserialize(v).map_err(|e| format!("invalid {what}: {e}"))
        }
        /// The top-level fields a mode reads, as one object for its typed
        /// parse.
        fn object(fields: &[(&str, &Option<serde_json::Value>)]) -> serde_json::Value {
            serde_json::Value::Object(
                fields
                    .iter()
                    .filter_map(|(name, value)| Some((name.to_string(), (*value).clone()?)))
                    .collect(),
            )
        }

        let mode = if let Some(v) = &raw.info {
            refuse("info", &view_only)?;
            refuse("info", &window)?;
            typed::<InfoParams>("info selector", v)?;
            ProfilesMode::Info
        } else if let Some(v) = &raw.suggest {
            refuse("suggest", &view_only)?;
            let window: WindowParams = typed(
                "suggest request",
                &object(&[("after", &raw.after), ("before", &raw.before)]),
            )?;
            let selector: SuggestSelector = typed("suggest selector", v)?;
            ProfilesMode::Suggest(SuggestParams {
                after: window.after,
                before: window.before,
                key: selector.key,
                term: selector.term,
                max_items: selector.max_items,
            })
        } else {
            if let Some(diff) = &raw.diff
                && !diff.is_object()
            {
                return Err("invalid diff: expected an object".into());
            }
            ProfilesMode::View(typed(
                "request",
                &object(&[
                    ("after", &raw.after),
                    ("before", &raw.before),
                    ("conditions", &raw.conditions),
                    ("profile_type", &raw.profile_type),
                    ("max_nodes", &raw.max_nodes),
                    ("diff", &raw.diff),
                ]),
            )?)
        };
        Ok(Self {
            tenant: raw.tenant,
            mode,
        })
    }
}

/// The `info` selector's params: the strict empty object.
#[derive(Debug, Deserialize)]
#[serde(deny_unknown_fields)]
struct InfoParams {}

/// A Functions-convention window on its own (what `suggest` reads of the
/// top level).
#[derive(Debug, Deserialize)]
#[serde(deny_unknown_fields)]
struct WindowParams {
    #[serde(default)]
    after: i64,
    #[serde(default)]
    before: i64,
}

/// The view's parameters: the comparison side's selection, the profile
/// type, the node budget, and the optional baseline.
#[derive(Debug, Clone, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ViewParams {
    /// The window, unix seconds, with the Functions conventions: `0`
    /// means "unspecified" and a NEGATIVE value is relative — `before`
    /// counted back from now, `after` from the resolved `before`.
    #[serde(default)]
    pub after: i64,
    #[serde(default)]
    pub before: i64,
    /// See [`ConditionParams`]; at most [`CONDITIONS_MAX`].
    #[serde(default)]
    pub conditions: Vec<ConditionParams>,
    /// The `profile.type` to read. Absent: the type with the most rows in
    /// the window.
    #[serde(default)]
    pub profile_type: Option<String>,
    /// The tree's node budget; see [`Self::node_budget`].
    #[serde(default)]
    pub max_nodes: Option<u64>,
    /// The baseline selection of a comparison.
    #[serde(default)]
    pub diff: Option<DiffParams>,
}

impl ViewParams {
    /// The tree's node budget: `max_nodes`, or [`MAX_NODES_DEFAULT`],
    /// held to [`MAX_NODES_MIN`]..=[`MAX_NODES_MAX`].
    pub fn node_budget(&self) -> usize {
        match self.max_nodes {
            None => MAX_NODES_DEFAULT,
            Some(n) => usize::try_from(n)
                .unwrap_or(MAX_NODES_MAX)
                .clamp(MAX_NODES_MIN, MAX_NODES_MAX),
        }
    }
}

/// The baseline selection of a comparison: what the top-level selection
/// is compared against.
#[derive(Debug, Clone, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct DiffParams {
    /// The baseline window, with the conventions of the top-level one.
    /// Both unspecified: the top-level window (a comparison of two
    /// condition sets over one range).
    #[serde(default)]
    pub after: i64,
    #[serde(default)]
    pub before: i64,
    /// Absent: the top-level conditions (a comparison of two windows).
    #[serde(default)]
    pub conditions: Option<Vec<ConditionParams>>,
}

/// One condition on a storage field.
///
/// - `key`: the field name exactly as stored
///   (`resource.attributes.service.name`, `attributes.thread.name`,
///   `profile.unit`, ...); `suggest` lists them.
/// - `op`: see [`OpWire`].
/// - `values`: one to [`CONDITION_VALUES_MAX`] strings; several OR.
#[derive(Debug, Clone, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct ConditionParams {
    pub key: String,
    pub op: OpWire,
    pub values: Vec<String>,
}

/// A condition's operator. A `!` op holds for a row that carries the
/// field with no matching value; a row without the field satisfies
/// neither form.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Deserialize)]
pub enum OpWire {
    /// The field holds one of the values.
    #[serde(rename = "=")]
    Eq,
    #[serde(rename = "!=")]
    Ne,
    /// The field holds a value containing one of the values,
    /// case-insensitively.
    #[serde(rename = "=~")]
    Contains,
    #[serde(rename = "!~")]
    NotContains,
}

impl From<OpWire> for sfsq::profiles::Op {
    fn from(op: OpWire) -> Self {
        match op {
            OpWire::Eq => Self::Eq,
            OpWire::Ne => Self::Ne,
            OpWire::Contains => Self::Contains,
            OpWire::NotContains => Self::NotContains,
        }
    }
}

/// The `suggest` selector object.
#[derive(Debug, Deserialize)]
#[serde(deny_unknown_fields)]
struct SuggestSelector {
    #[serde(default)]
    key: Option<String>,
    #[serde(default)]
    term: Option<String>,
    #[serde(default)]
    max_items: Option<usize>,
}

/// The `suggest` mode's parameters: without `key`, field names; with it,
/// that field's values. Both narrowed to those containing `term`.
#[derive(Debug, Clone)]
pub struct SuggestParams {
    /// The top-level window, with the view's conventions: suggestions
    /// come from the data it holds.
    pub after: i64,
    pub before: i64,
    pub key: Option<String>,
    pub term: Option<String>,
    /// At most `sfsq::profiles::SUGGEST_ITEMS_MAX`, which is also the
    /// default.
    pub max_items: Option<usize>,
}

// ── Response ────────────────────────────────────────────────────────

/// One `otel-profiles` answer; untagged — each mode has its own shape.
#[derive(Debug, Serialize)]
#[serde(untagged)]
pub enum OtelProfilesResponse {
    Info(InfoResponse),
    Suggest(SuggestResponse),
    View(Box<ViewResponse>),
}

#[derive(Debug, Serialize)]
pub struct InfoResponse {
    /// The response's self-description: always `"info"`.
    pub mode: &'static str,
    /// This info response's own schema version.
    version: u32,
    status: u32,
    #[serde(rename = "type")]
    response_type: &'static str,
    has_history: bool,
    /// The netdata Functions protocol version, wired as `v`: always 3.
    #[serde(rename = "v")]
    protocol_version: u32,
    accepted_params: Vec<&'static str>,
    required_params: Vec<&'static str>,
    help: &'static str,
}

impl Default for InfoResponse {
    fn default() -> Self {
        Self {
            mode: "info",
            version: 1,
            status: 200,
            response_type: "profiles",
            has_history: true,
            protocol_version: 3,
            accepted_params: ACCEPTED_PARAMS.to_vec(),
            required_params: vec![],
            help: "Query and visualize OpenTelemetry profiles.",
        }
    }
}

/// The view, in the Functions envelope.
#[derive(Debug, Serialize)]
pub struct ViewResponse {
    status: u32,
    #[serde(rename = "type")]
    response_type: &'static str,
    pub data: ViewData,
}

impl ViewResponse {
    pub fn new(data: ViewData) -> Self {
        Self {
            status: 200,
            response_type: "profiles",
            data,
        }
    }
}

/// One profile type's value over the selection.
#[derive(Debug, Serialize)]
pub struct ViewData {
    /// The profile type the tree and the timeline read: the requested
    /// one, or the one with the most rows. `null` when none was asked
    /// for and the window holds no rows.
    pub profile_type: Option<String>,
    /// The unit of every value below (`nanoseconds`, `bytes`, ...);
    /// empty when unknown.
    pub unit: String,
    /// What the selection holds, per profile type; most rows first.
    pub profile_types: Vec<ProfileTypeWire>,
    /// The window the answer covers: the requested one snapped outward
    /// to the timeline's buckets.
    pub window: WindowWire,
    /// The sum of the selection's values of this type: the tree root's
    /// total and the sum of the timeline.
    pub total: i64,
    /// The rows (samples) summed.
    pub rows: u64,
    pub tree: TreeWire,
    pub timeline: TimelineWire,
    /// The baseline side of a comparison; absent without `diff`.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub baseline: Option<BaselineWire>,
    pub status: StatusWire,
}

#[derive(Debug, Serialize)]
pub struct ProfileTypeWire {
    pub name: String,
    pub unit: String,
    pub rows: u64,
    pub total: i64,
}

/// A half-open `[after, before)` window, unix seconds.
#[derive(Debug, Clone, Copy, PartialEq, Eq, Serialize)]
pub struct WindowWire {
    pub after: u32,
    pub before: u32,
}

/// The call tree, columnar: one entry per node in every array, parents
/// before children (depth first), node 0 the root `all`. A parent's
/// dropped children (the node budget) are one child named `other`.
#[derive(Debug, Serialize)]
pub struct TreeWire {
    /// The string table of `name` and `kind`.
    pub names: Vec<String>,
    /// Per node: its function name, an index into `names`.
    pub name: Vec<u32>,
    /// Per node: its frame kind (`native`, `kernel`, ...), an index into
    /// `names`.
    pub kind: Vec<u32>,
    /// Per node: its parent's index; `-1` for the root.
    pub parent: Vec<i32>,
    /// Per node: the value of the stacks ending at it.
    #[serde(rename = "self")]
    pub self_value: Vec<i64>,
    /// Per node: the value of the stacks passing through it.
    pub total: Vec<i64>,
    /// The baseline's `self`; present with `diff`.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub baseline_self: Option<Vec<i64>>,
    /// The baseline's `total`; present with `diff`.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub baseline_total: Option<Vec<i64>>,
}

impl From<sfsq::profiles::Tree> for TreeWire {
    fn from(tree: sfsq::profiles::Tree) -> Self {
        Self {
            names: tree.names,
            name: tree.name,
            kind: tree.kind,
            parent: tree.parent,
            self_value: tree.self_value,
            total: tree.total_value,
            baseline_self: tree.baseline_self,
            baseline_total: tree.baseline_total,
        }
    }
}

/// The value per time bucket: bucket `i` covers `bucket_width_s` seconds
/// from `bucket_start_s + i * bucket_width_s`.
#[derive(Debug, Serialize)]
pub struct TimelineWire {
    pub bucket_start_s: u32,
    pub bucket_width_s: u32,
    pub values: Vec<i64>,
}

/// The baseline side of a comparison, over its own window.
#[derive(Debug, Serialize)]
pub struct BaselineWire {
    pub window: WindowWire,
    pub total: i64,
    pub rows: u64,
    pub timeline: TimelineWire,
}

/// Suggestions: `keys` (field names, in name order) or `values` (the
/// requested field's values, most rows first), whichever was asked for.
#[derive(Debug, Serialize)]
pub struct SuggestResponse {
    /// The response's self-description: always `"suggest"`.
    pub mode: &'static str,
    status: u32,
    #[serde(rename = "type")]
    response_type: &'static str,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub keys: Option<Vec<String>>,
    #[serde(skip_serializing_if = "Option::is_none")]
    pub values: Option<Vec<SuggestedValueWire>>,
    /// A further matching item existed.
    pub truncated: bool,
    /// Whether every source of the window was read (the view's `status`;
    /// named apart from the envelope's numeric `status`).
    pub query_status: StatusWire,
}

impl SuggestResponse {
    pub fn new(data: sfsq::profiles::SuggestData) -> Self {
        let (keys, values) = match data.items {
            sfsq::profiles::Suggestions::Keys(keys) => (Some(keys), None),
            sfsq::profiles::Suggestions::Values(values) => (
                None,
                Some(
                    values
                        .into_iter()
                        .map(|v| SuggestedValueWire {
                            value: v.value,
                            rows: v.rows,
                        })
                        .collect(),
                ),
            ),
        };
        Self {
            mode: "suggest",
            status: 200,
            response_type: "profiles",
            keys,
            values,
            truncated: data.truncated,
            query_status: StatusWire::from(&data.status),
        }
    }
}

#[derive(Debug, Serialize)]
pub struct SuggestedValueWire {
    pub value: String,
    /// The window's rows carrying it; `0` where a file could not count
    /// them (a high-cardinality field).
    pub rows: u64,
}

#[cfg(test)]
mod tests;
