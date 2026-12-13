//! Netdata function wire types for `otel-profiles`.
//!
//! The transport layer between the netdata function protocol and the
//! wire-neutral `sfsq::profiles` engine. A request without a selector is
//! the view: one profile type's merged call tree, top functions and
//! timeline over a window and conditions, with `diff` compared against a
//! second selection, with `group_by` broken down by a field and with
//! `focus` around one function, wrapped as `type: "profiles"`. Two
//! selectors pick the other modes, each a strict object: `info`
//! (capability discovery and the stored profile types) and `suggest`
//! (field names, or one field's values).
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
//!   Two keys are not storage fields: [`TRACE_ID_KEY`] and
//!   [`SPAN_ID_KEY`] select the samples linked to a span. Their values
//!   are ids as hex text (32 and 16 characters, either case), their only
//!   op is `=`, and they AND with the other conditions like any other.
//!   A sample without a link matches no id. The ids are compared row by
//!   row over the window (the files keep no index of them).
//! - `profile_type`: the `profile.type` to read; absent, the type with
//!   the most rows in the window.
//! - `max_nodes`: the tree's node budget ([`MAX_NODES_DEFAULT`], held to
//!   [`MAX_NODES_MIN`]..=[`MAX_NODES_MAX`]).
//! - `max_functions`: how many top functions to list
//!   ([`MAX_FUNCTIONS_DEFAULT`], cut to [`MAX_FUNCTIONS_MAX`]; `0` lists
//!   none).
//! - `diff`: `{"after", "before", "conditions"}`, the baseline selection;
//!   the top-level fields are the comparison side.
//! - `group_by`: a string, one storage field name exactly as stored (any
//!   field `conditions` accept as a storage field; `suggest` lists them).
//!   The view then also answers `groups` (below). Not [`TRACE_ID_KEY`]
//!   or [`SPAN_ID_KEY`], which are not storage fields; an empty name, one
//!   longer than [`REQUEST_TEXT_MAX_BYTES`] or a value that is not a
//!   string is a client error (`null` reads as absent, as it does for
//!   `profile_type`). A field no file of the window holds is not an
//!   error: every sample is then in the group `""`.
//! - `max_groups`: how many groups to list ([`MAX_GROUPS_DEFAULT`], held
//!   to [`MAX_GROUPS_MIN`]..=[`MAX_GROUPS_MAX`]). Read with `group_by`;
//!   without it, it is checked and has no effect.
//! - `focus`: `{"name", "kind", "file"}`, a strict object of strings
//!   naming one function as `top_functions` lists it (see "Functions and
//!   source files" below). `name` and `kind` are required (`kind` may be
//!   the empty string); `file` is optional; each is at most
//!   [`REQUEST_TEXT_MAX_BYTES`]. With `file`, the focus is the function
//!   of that name and kind in that source file exactly — the empty
//!   string `""` is the function whose source file is unknown. Without
//!   `file` (or with `"file": null`), it is every function of that name
//!   and kind whatever its source file, taken together as one: what a
//!   client that does not know source files asks for. The view then also
//!   answers `focus` (below).
//! - `suggest`: `{"key", "term", "max_items"}`, read with the top-level
//!   `after`/`before`, `conditions` and `profile_type`: suggestions come
//!   from the rows those select. For the values of a key, the conditions
//!   on that key itself are left out (and `profile_type` for
//!   `profile.type`), so the values not picked stay listed.
//! - `info`: `{}`; reads `tenant` only.
//! - `tenant`: whose data the call reads.
//!
//! `suggest` and `info` refuse `diff`, `max_nodes`, `max_functions`,
//! `group_by`, `max_groups` and `focus`: only the view reads them.
//!
//! View response (`data`), beside the profile types, window, totals, tree
//! and timeline. `groups` and `focus` are present only when the request
//! carries `group_by` and `focus`; a request without them answers exactly
//! as before they existed.
//!
//! Functions and source files. A function is a `(name, kind, file)`:
//! its name, its frame kind (the runtime: `native`, `kernel`, `cpython`,
//! ...) and the source file that defines it, as the sender named it (a
//! path or a bare file name; never a line number). The file is known
//! only where the sender names one — the eBPF profiler does for
//! interpreted and managed runtimes and for Go, not for native or kernel
//! frames — and only for samples stored since source files are stored.
//! Two functions of one name and kind in two files are two functions:
//! two nodes under one parent, two rows of `top_functions`. A function
//! whose file is unknown is its own function, distinct from one of the
//! same name and kind with a known file.
//!
//! - `file[]` — in `tree`, in `top_functions` and in the two trees of
//!   `focus`: per node (per function), an index into the same string
//!   table as its `name` and `kind` (`tree.names`; in a focus tree, that
//!   tree's own `names`). The string there is the source file, or the
//!   empty string `""` when the node's source file is unknown (the root
//!   `all` and the `other` fold nodes always are).
//! - The column is OPTIONAL in each of those objects on its own: it is
//!   present exactly when at least one of that object's entries has a
//!   known source file, and absent otherwise — an absent `file` means
//!   every entry's source file is unknown. So an answer over samples
//!   without source files is exactly the answer of before they were
//!   stored, and a tree cut by `max_nodes` below its only nodes with a
//!   file has no column while `top_functions` (taken before the cut) may.
//!
//! - `top_functions`: `{name[], kind[], file[]?, self[], total[]}`, one
//!   entry per function, `name`, `kind` and `file` indexes into
//!   `tree.names`. A function is
//!   a `(name, kind, file)` wherever it is called from: `self` is the value of
//!   the samples it is the leaf of, `total` the value of the samples whose
//!   stack holds it, each sample once however deep it recurs. Summed over
//!   every selected sample, so `max_nodes` never changes them and the
//!   tree's `all` and `other` are not functions. Ordered by `self`
//!   descending. With `diff`, `baseline_self[]` and `baseline_total[]`
//!   too, and the cut to `max_functions` keeps the largest
//!   `max(self, baseline_self)`.
//! - `groups` (with `group_by`): `{"key", "values"[], "total"[], "rows"[],
//!   "series"[][], "other": {"total", "rows", "series"[], "count"},
//!   "truncated"}`, the selected samples of the answered profile type
//!   broken down by the field `key`, columnar: one entry per listed group
//!   in `values`, `total`, `rows` and `series`.
//!   - A group is one distinct value of the field. Every sample is in
//!     exactly one group: a sample without the field is in the group of
//!     the empty string `""` (as is a sample whose value is the empty
//!     string), and a sample carrying several values of the field is in
//!     the group of the first.
//!   - `total[i]` is the sum of the group's sample values, `rows[i]` its
//!     samples, `series[i]` its value per bucket of `timeline`: the same
//!     bucket count, start and width as `timeline.values`.
//!   - Listed: the `max_groups` groups with the largest `total`, ordered
//!     by `total` descending, then by value. Everything else is summed in
//!     `other`, which is always present: `count` is the number of
//!     distinct values folded into it (`0`, with zero sums, when none).
//!   - Exact sums: the listed `total`s plus `other.total` equal
//!     `data.total`, the `rows` plus `other.rows` equal `data.rows`, and
//!     per bucket the listed `series` plus `other.series` equal
//!     `timeline.values`.
//!   - `truncated`: the selection held more than
//!     `sfsq::profiles::GROUP_VALUES_MAX` (10,000) distinct values. The
//!     samples of the values beyond it are in `other` (the sums stay
//!     exact), but those values are not in `other.count` and could not
//!     be ranked.
//!   - With `diff`: `baseline_total[]`, each listed value's total in the
//!     baseline selection, and `other.baseline_total` (they sum to
//!     `baseline.total`). The cut to `max_groups` then keeps the largest
//!     `max(total, baseline_total)`, so a value only the baseline holds
//!     can be listed with zeros; the order is by `total` descending, then
//!     `baseline_total` descending, then value. `other.count` counts the
//!     folded values of either side. `series` are the comparison side's.
//!   - Computed in the view's one pass: the field is one more column
//!     read at the selected samples of the answered type, which counts
//!     into the work budget (a grouped view reaches `work_ceiling` at
//!     half the samples).
//! - `focus` (with `focus`): `{"self", "total", "occurrences",
//!   "callers", "callees"}`, the named function in every selected sample
//!   of the answered profile type, before `max_nodes` is applied.
//!   - `self` and `total` are the function's `top_functions` values: the
//!     value of the samples it is the leaf of, and of the samples whose
//!     stack holds it, each sample once. `occurrences` is the number of
//!     distinct call stacks of the selection (not of the baseline) that
//!     hold it.
//!   - `callees` and `callers` are trees in exactly the shape of `tree`
//!     (the same columns, the optional `file[]` included, parents before
//!     children), each with its OWN `names` table, and each cut to
//!     `max_nodes` on its own with the `other` folding of `tree`. Node 0
//!     of both is the function itself as the request named it (its name,
//!     its kind, and the requested `file`, or an unknown file when the
//!     request named none) instead of `all`, and its `total` is `total`.
//!   - Without `file` in the request, a stack is cut at the outermost
//!     frame of that name and kind in ANY file, and `self`, `total` and
//!     `occurrences` are sums over all of them (each sample once).
//!   - A stack is cut at the function's OUTERMOST occurrence (the one
//!     nearest the stack's root), so recursion does not count a sample
//!     twice. `callees`: the frames the function calls from there down
//!     to the leaf, merged under the root; a node's `self` is the value
//!     of the samples whose leaf it is, so the root's `self` is the
//!     value of the samples where the function calls nothing further
//!     (less than `self` above when the function recurs). `callers`:
//!     the frames from there up to the stack's root as an inverted
//!     chain — the root's children are the function's callers, their
//!     children the callers of those; a node's `self` is the value of
//!     the samples whose stack starts at it, so the root's `self` is the
//!     value of the samples where the function has no caller.
//!   - With `diff`: `baseline_self` and `baseline_total`, and both trees
//!     carry `baseline_self[]` and `baseline_total[]` as `tree` does.
//!   - A function no selected sample holds is not an error: zeros, and
//!     two trees of the root alone.
//!
//! Info response: the descriptor — its `accepted_params` are
//! [`ACCEPTED_PARAMS`], so a client detects `group_by`, `max_groups` and
//! `focus` there; source files add no top-level key (a client detects
//! them by the `file` columns) — and `profile_types` — every profile
//! type the tenant's stored data holds, `[{"name", "unit", "rows"}]`,
//! most rows first — with `query_status` saying whether every local file
//! was read. The types come from each file's index (no sample is read);
//! every local file of the retention is opened, and offloaded files are
//! not downloaded (`remote_unavailable`).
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
    "max_functions",
    "group_by",
    "max_groups",
    "focus",
];

/// The condition key selecting the samples linked to a trace.
pub const TRACE_ID_KEY: &str = "trace_id";
/// The condition key selecting the samples linked to a span.
pub const SPAN_ID_KEY: &str = "span_id";

/// The tree's node budget when the request names none.
pub const MAX_NODES_DEFAULT: usize = 4_000;
/// The smallest node budget; a smaller `max_nodes` is raised to it.
pub const MAX_NODES_MIN: usize = 100;
/// The largest node budget; a larger `max_nodes` is cut to it.
pub const MAX_NODES_MAX: usize = 20_000;

/// How many top functions the view lists when the request names none.
pub const MAX_FUNCTIONS_DEFAULT: usize = 100;
/// The most top functions; a larger `max_functions` is cut to it.
pub const MAX_FUNCTIONS_MAX: usize = 1_000;

/// How many groups the view lists when the request names no `max_groups`.
pub const MAX_GROUPS_DEFAULT: usize = 10;
/// The fewest groups listed; a smaller `max_groups` is raised to it.
pub const MAX_GROUPS_MIN: usize = 1;
/// The most groups listed; a larger `max_groups` is cut to it.
pub const MAX_GROUPS_MAX: usize = 50;

/// Most conditions one selection carries.
pub const CONDITIONS_MAX: usize = 32;
/// Most values one condition carries.
pub const CONDITION_VALUES_MAX: usize = 64;
/// Longest request string, in bytes: a key, a condition value, a profile
/// type, a suggestion term, a grouping field, a focus name or kind. A
/// longer one is a client error.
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
    #[serde(default, deserialize_with = "present")]
    max_functions: Option<serde_json::Value>,
    #[serde(default, deserialize_with = "present")]
    group_by: Option<serde_json::Value>,
    #[serde(default, deserialize_with = "present")]
    max_groups: Option<serde_json::Value>,
    #[serde(default, deserialize_with = "present")]
    focus: Option<serde_json::Value>,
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
        // The fields only the view reads; `suggest` reads the selection
        // too.
        let view_only = [
            ("diff", raw.diff.is_some()),
            ("max_nodes", raw.max_nodes.is_some()),
            ("max_functions", raw.max_functions.is_some()),
            ("group_by", raw.group_by.is_some()),
            ("max_groups", raw.max_groups.is_some()),
            ("focus", raw.focus.is_some()),
        ];
        let selection = [
            ("after", raw.after.is_some()),
            ("before", raw.before.is_some()),
            ("conditions", raw.conditions.is_some()),
            ("profile_type", raw.profile_type.is_some()),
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
            refuse("info", &selection)?;
            typed::<InfoParams>("info selector", v)?;
            ProfilesMode::Info
        } else if let Some(v) = &raw.suggest {
            refuse("suggest", &view_only)?;
            let selection: SelectionParams = typed(
                "suggest request",
                &object(&[
                    ("after", &raw.after),
                    ("before", &raw.before),
                    ("conditions", &raw.conditions),
                    ("profile_type", &raw.profile_type),
                ]),
            )?;
            let selector: SuggestSelector = typed("suggest selector", v)?;
            ProfilesMode::Suggest(SuggestParams {
                after: selection.after,
                before: selection.before,
                conditions: selection.conditions,
                profile_type: selection.profile_type,
                key: selector.key,
                term: selector.term,
                max_items: selector.max_items,
            })
        } else {
            for (name, value) in [("diff", &raw.diff), ("focus", &raw.focus)] {
                if value.as_ref().is_some_and(|v| !v.is_object()) {
                    return Err(format!("invalid {name}: expected an object"));
                }
            }
            ProfilesMode::View(typed(
                "request",
                &object(&[
                    ("after", &raw.after),
                    ("before", &raw.before),
                    ("conditions", &raw.conditions),
                    ("profile_type", &raw.profile_type),
                    ("max_nodes", &raw.max_nodes),
                    ("max_functions", &raw.max_functions),
                    ("diff", &raw.diff),
                    ("group_by", &raw.group_by),
                    ("max_groups", &raw.max_groups),
                    ("focus", &raw.focus),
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

/// A selection on its own (what `suggest` reads of the top level): the
/// Functions-convention window, the conditions and the profile type.
#[derive(Debug, Deserialize)]
#[serde(deny_unknown_fields)]
struct SelectionParams {
    #[serde(default)]
    after: i64,
    #[serde(default)]
    before: i64,
    #[serde(default)]
    conditions: Vec<ConditionParams>,
    #[serde(default)]
    profile_type: Option<String>,
}

/// The view's parameters: the comparison side's selection, the profile
/// type, the budgets, and the optional baseline, grouping field and
/// focus.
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
    /// How many top functions to list; see [`Self::function_budget`].
    #[serde(default)]
    pub max_functions: Option<u64>,
    /// The baseline selection of a comparison.
    #[serde(default)]
    pub diff: Option<DiffParams>,
    /// The storage field to break the answer down by.
    #[serde(default)]
    pub group_by: Option<String>,
    /// How many groups to list; see [`Self::group_budget`].
    #[serde(default)]
    pub max_groups: Option<u64>,
    /// The function to answer the callers and callees of.
    #[serde(default)]
    pub focus: Option<FocusParams>,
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

    /// How many top functions to list: `max_functions`, or
    /// [`MAX_FUNCTIONS_DEFAULT`], at most [`MAX_FUNCTIONS_MAX`].
    pub fn function_budget(&self) -> usize {
        match self.max_functions {
            None => MAX_FUNCTIONS_DEFAULT,
            Some(n) => usize::try_from(n)
                .unwrap_or(MAX_FUNCTIONS_MAX)
                .min(MAX_FUNCTIONS_MAX),
        }
    }

    /// How many groups to list: `max_groups`, or [`MAX_GROUPS_DEFAULT`],
    /// held to [`MAX_GROUPS_MIN`]..=[`MAX_GROUPS_MAX`].
    pub fn group_budget(&self) -> usize {
        match self.max_groups {
            None => MAX_GROUPS_DEFAULT,
            Some(n) => usize::try_from(n)
                .unwrap_or(MAX_GROUPS_MAX)
                .clamp(MAX_GROUPS_MIN, MAX_GROUPS_MAX),
        }
    }
}

/// The function a view is focused on, as the top functions list it.
/// `name` and `kind` are required; `kind` may be empty.
#[derive(Debug, Clone, Deserialize)]
#[serde(deny_unknown_fields)]
pub struct FocusParams {
    pub name: String,
    pub kind: String,
    /// The function's source file; `""` is the function without a known
    /// one. Absent: every function of the name and kind, together.
    #[serde(default)]
    pub file: Option<String>,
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

/// One condition on a storage field, or on the linked span.
///
/// - `key`: the field name exactly as stored
///   (`resource.attributes.service.name`, `attributes.thread.name`,
///   `profile.unit`, ...); `suggest` lists them. Or [`TRACE_ID_KEY`] or
///   [`SPAN_ID_KEY`], with hex ids as values and `=` as the only op.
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
    /// The top-level selection, with the view's conventions: suggestions
    /// come from the rows it holds.
    pub after: i64,
    pub before: i64,
    pub conditions: Vec<ConditionParams>,
    pub profile_type: Option<String>,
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
    /// Every profile type the stored data holds; most rows first.
    pub profile_types: Vec<StoredTypeWire>,
    /// Whether every stored file was read for `profile_types` (the
    /// view's `status`; named apart from the envelope's numeric `status`).
    pub query_status: StatusWire,
}

/// A profile type the stored data holds.
#[derive(Debug, Serialize)]
pub struct StoredTypeWire {
    pub name: String,
    /// The unit most of its samples carry; empty when unknown.
    pub unit: String,
    /// Its stored samples.
    pub rows: u64,
}

impl InfoResponse {
    pub fn new(stored: sfsq::profiles::StoredTypes) -> Self {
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
            profile_types: stored
                .types
                .into_iter()
                .map(|t| StoredTypeWire {
                    name: t.name,
                    unit: t.unit,
                    rows: t.rows,
                })
                .collect(),
            query_status: StatusWire::from(&stored.status),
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
    /// The functions with the largest self value, from every selected
    /// sample (before the tree's node budget).
    pub top_functions: TopFunctionsWire,
    pub timeline: TimelineWire,
    /// The baseline side of a comparison; absent without `diff`.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub baseline: Option<BaselineWire>,
    /// The breakdown by the grouping field; absent without `group_by`.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub groups: Option<GroupsWire>,
    /// The focused function; absent without `focus`.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub focus: Option<FocusWire>,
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
    /// The string table of `name`, `kind` and `file`.
    pub names: Vec<String>,
    /// Per node: its function name, an index into `names`.
    pub name: Vec<u32>,
    /// Per node: its frame kind (`native`, `kernel`, ...), an index into
    /// `names`.
    pub kind: Vec<u32>,
    /// Per node: its function's source file, an index into `names` (of
    /// the empty string when unknown). Present when a node of this tree
    /// has a known source file.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub file: Option<Vec<u32>>,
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
            file: tree.file,
            parent: tree.parent,
            self_value: tree.self_value,
            total: tree.total_value,
            baseline_self: tree.baseline_self,
            baseline_total: tree.baseline_total,
        }
    }
}

/// The top functions, columnar: one entry per function in every array,
/// ordered by `self` descending. A function is a `(name, kind, file)`
/// wherever it is called from.
#[derive(Debug, Serialize)]
pub struct TopFunctionsWire {
    /// Per function: its name, an index into the tree's `names`.
    pub name: Vec<u32>,
    /// Per function: its frame kind, an index into the tree's `names`.
    pub kind: Vec<u32>,
    /// Per function: its source file, an index into the tree's `names`
    /// (of the empty string when unknown). Present when a listed function
    /// has a known source file.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub file: Option<Vec<u32>>,
    /// Per function: the value of the samples it is the leaf of.
    #[serde(rename = "self")]
    pub self_value: Vec<i64>,
    /// Per function: the value of the samples whose stack holds it, each
    /// sample once.
    pub total: Vec<i64>,
    /// The baseline's `self`; present with `diff`.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub baseline_self: Option<Vec<i64>>,
    /// The baseline's `total`; present with `diff`.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub baseline_total: Option<Vec<i64>>,
}

impl From<sfsq::profiles::TopFunctions> for TopFunctionsWire {
    fn from(top: sfsq::profiles::TopFunctions) -> Self {
        Self {
            name: top.name,
            kind: top.kind,
            file: top.file,
            self_value: top.self_value,
            total: top.total_value,
            baseline_self: top.baseline_self,
            baseline_total: top.baseline_total,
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

/// The breakdown by a grouping field, columnar: one entry per listed
/// group in `values`, `total`, `rows` and `series` (and
/// `baseline_total`), largest `total` first. The listed groups and
/// `other` sum to the view's total, rows and timeline.
#[derive(Debug, Serialize)]
pub struct GroupsWire {
    /// The grouping field, as asked.
    pub key: String,
    /// Per group: the field's value; `""` for the samples without the
    /// field.
    pub values: Vec<String>,
    /// Per group: the sum of its sample values.
    pub total: Vec<i64>,
    /// Per group: its samples.
    pub rows: Vec<u64>,
    /// Per group: its value per bucket of the view's `timeline`.
    pub series: Vec<Vec<i64>>,
    /// Per group: its total in the baseline selection; present with
    /// `diff`.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub baseline_total: Option<Vec<i64>>,
    pub other: OtherGroupsWire,
    /// More distinct values existed than the engine tracks; their samples
    /// are in `other`.
    pub truncated: bool,
}

/// The samples outside the listed groups, together; zeros when none.
#[derive(Debug, Serialize)]
pub struct OtherGroupsWire {
    pub total: i64,
    pub rows: u64,
    pub series: Vec<i64>,
    /// The distinct values folded here.
    pub count: u64,
    /// The baseline's total; present with `diff`.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub baseline_total: Option<i64>,
}

impl GroupsWire {
    pub fn new(key: String, groups: sfsq::profiles::Breakdown) -> Self {
        Self {
            key,
            values: groups.values,
            total: groups.total,
            rows: groups.rows,
            series: groups.series,
            baseline_total: groups.baseline_total,
            other: OtherGroupsWire {
                total: groups.other.total,
                rows: groups.other.rows,
                series: groups.other.series,
                count: groups.other.count,
                baseline_total: groups.other.baseline_total,
            },
            truncated: groups.truncated,
        }
    }
}

/// One function in every selected sample: its sums, and its caller and
/// callee trees, each a [`TreeWire`] whose node 0 is the function.
#[derive(Debug, Serialize)]
pub struct FocusWire {
    /// The value of the samples the function is the leaf of.
    #[serde(rename = "self")]
    pub self_value: i64,
    /// The value of the samples whose stack holds the function, each
    /// sample once.
    pub total: i64,
    /// The distinct call stacks of the selection that hold the function.
    pub occurrences: u64,
    /// The baseline's `self`; present with `diff`.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub baseline_self: Option<i64>,
    /// The baseline's `total`; present with `diff`.
    #[serde(skip_serializing_if = "Option::is_none")]
    pub baseline_total: Option<i64>,
    /// Who calls the function: a node's children are its callers.
    pub callers: TreeWire,
    /// What the function calls: a node's children are its callees.
    pub callees: TreeWire,
}

impl From<sfsq::profiles::Focus> for FocusWire {
    fn from(focus: sfsq::profiles::Focus) -> Self {
        Self {
            self_value: focus.self_value,
            total: focus.total_value,
            occurrences: focus.occurrences,
            baseline_self: focus.baseline_self,
            baseline_total: focus.baseline_total,
            callers: TreeWire::from(focus.callers),
            callees: TreeWire::from(focus.callees),
        }
    }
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
