//! Filter suggestions: the field names the opened sources hold, or the
//! values of one field with their row counts. Consumer: the `suggest`
//! mode of the otel-profiles Function.
//!
//! Pinned semantics:
//!
//! - **Selection**: suggestions come from the rows of the request's
//!   selection — its window, its conditions and, when given, its profile
//!   type. For the values of a key, the conditions on that key itself are
//!   left out (and the profile type, for `profile.type`), so the values
//!   the user did not pick stay listed.
//! - **Keys**: every storage field name of the opened sources (those
//!   overlapping the window), without the internal `_`-prefixed ones, in
//!   name order. File-granular: with conditions or a profile type, the
//!   names of the files holding at least one selected row.
//! - **Values**: the values of the key with at least one selected row,
//!   most rows first, then by value. Rows are counted from the index
//!   where the file can (a low- or mid-cardinality field). A file where
//!   the field is high-cardinality cannot count per value without reading
//!   its rows. When conditions or a profile type narrow the selection, its
//!   selected rows are read and counted, up to [`SUGGEST_SCAN_ROWS`] over
//!   the request. Otherwise, and past that bound, the file's values are
//!   listed whole-file (not clipped to the selection) with no rows added,
//!   at most [`UNCOUNTED_VALUES_MAX`] of them over the request (more sets
//!   `truncated`).
//! - **Term**: when given and not empty, only names or values containing
//!   it, case-insensitively (`sfst::ContainsMatcher`, the rule of the
//!   contains conditions).
//! - **Bound**: at most `max_items` items, itself at most
//!   [`SUGGEST_ITEMS_MAX`]; `truncated` says a further one existed.
//!
//! Source failures and cancellation as in the aggregations.

use std::collections::{BTreeSet, HashMap};
use std::ops::ControlFlow;

use tokio_util::sync::CancellationToken;

use super::aggregate::DEFAULT_LIMITS;
use super::open::Opened;
use super::select::{Lowered, PROFILE_TYPE_FIELD, ProfilesRequestError, Selection};
use crate::traces::{PartialReason, QueryStatus};

/// The most items one answer lists; a larger `max_items` is cut to it.
pub const SUGGEST_ITEMS_MAX: usize = 200;

/// The most values held without a row count (see the module docs).
pub const UNCOUNTED_VALUES_MAX: usize = 10_000;

/// The most rows one request reads to count the values of
/// high-cardinality fields (see the module docs).
pub const SUGGEST_SCAN_ROWS: u64 = 200_000;

/// A suggestion request.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SuggestQuery {
    /// The rows the suggestions come from.
    pub selection: Selection,
    /// Only the rows of this `profile.type`; `None` for every type.
    pub profile_type: Option<String>,
    /// `None`: suggest field names. `Some`: the values of this storage
    /// field.
    pub key: Option<String>,
    /// Only items containing it; `None` or empty for all.
    pub term: Option<String>,
    /// At least one; cut to [`SUGGEST_ITEMS_MAX`].
    pub max_items: usize,
}

/// One value of the requested field.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SuggestedValue {
    pub value: String,
    /// The window's rows carrying it, where countable (module docs).
    pub rows: u64,
}

/// The items of a suggestion answer.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Suggestions {
    /// Field names, in name order.
    Keys(Vec<String>),
    /// The requested field's values, most rows first.
    Values(Vec<SuggestedValue>),
}

/// One suggestion answer.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SuggestData {
    pub items: Suggestions,
    /// A further matching item existed.
    pub truncated: bool,
    pub status: QueryStatus,
}

/// Run a suggestion request over the opened sources. See the module docs
/// for the pinned semantics.
pub fn suggest(
    opened: &Opened,
    query: &SuggestQuery,
    cancel: &CancellationToken,
) -> Result<SuggestData, ProfilesRequestError> {
    if query.max_items == 0 {
        return Err(ProfilesRequestError::ZeroItems);
    }
    if query.key.as_deref() == Some("") {
        return Err(ProfilesRequestError::EmptyKey);
    }
    if query.profile_type.as_deref() == Some("") {
        return Err(ProfilesRequestError::EmptyProfileType);
    }
    let max_items = query.max_items.min(SUGGEST_ITEMS_MAX);
    // The selection without what the suggested key itself is held to.
    let mut selection = query.selection.clone();
    let mut profile_type = query.profile_type.as_deref();
    if let Some(key) = &query.key {
        selection.conditions.retain(|c| &c.key != key);
        if key == PROFILE_TYPE_FIELD {
            profile_type = None;
        }
    }
    let narrowed = !selection.is_unconditional() || profile_type.is_some();
    let lowered = Lowered::new(&selection, profile_type.map(|t| (PROFILE_TYPE_FIELD, t)))?;
    let scope = Scope {
        lowered: narrowed.then_some(&lowered),
        range: selection.window.range_ns(),
    };
    let mut work = sfst::ScanWork::default();
    let mut scanned = 0u64;
    let matcher = query
        .term
        .as_deref()
        .filter(|term| !term.is_empty())
        .map(|term| Matcher(sfst::ContainsMatcher::new(term)));
    let matches = |candidate: &[u8]| matcher.as_ref().is_none_or(|m| m.is_match(candidate));

    let mut status = opened.status();
    let mut keys: BTreeSet<String> = BTreeSet::new();
    let mut values = Values::default();
    let mut cancelled = opened.cancelled();
    if !cancelled {
        for source in &opened.sources {
            if cancel.is_cancelled() {
                cancelled = true;
                status.add(PartialReason::Cancelled);
                break;
            }
            let bytes = source.mapped.bytes();
            let visited = match &query.key {
                None => source_keys(bytes, &scope, &mut work, &matches, &mut keys),
                Some(key) => {
                    let mut counts = Counts {
                        values: &mut values,
                        scanned: &mut scanned,
                    };
                    source_values(bytes, key, &scope, &mut work, &matches, &mut counts)
                }
            };
            match visited {
                Ok(true) => {}
                Ok(false) => {
                    status.add(PartialReason::WorkCeiling);
                    break;
                }
                Err(error) => {
                    tracing::warn!("sfsq profiles: source {} failed: {error}", source.id);
                    status.add(PartialReason::SourceFailure);
                }
            }
        }
    }
    if cancelled {
        keys.clear();
        values = Values::default();
    }

    let (items, truncated) = match &query.key {
        None => {
            let truncated = keys.len() > max_items;
            (
                Suggestions::Keys(keys.into_iter().take(max_items).collect()),
                truncated,
            )
        }
        Some(_) => {
            let mut items: Vec<SuggestedValue> = values
                .rows
                .into_iter()
                .map(|(value, rows)| SuggestedValue { value, rows })
                .collect();
            items.sort_unstable_by(|a, b| b.rows.cmp(&a.rows).then_with(|| a.value.cmp(&b.value)));
            let truncated = values.overflowed || items.len() > max_items;
            items.truncate(max_items);
            (Suggestions::Values(items), truncated)
        }
    };
    Ok(SuggestData {
        items,
        truncated,
        status: status.finish(),
    })
}

/// The term's matcher; `None` inside for a term the regex engine refuses
/// (beyond its size limits), which then matches nothing.
struct Matcher(Option<sfst::ContainsMatcher>);

impl Matcher {
    fn is_match(&self, candidate: &[u8]) -> bool {
        self.0.as_ref().is_some_and(|m| m.is_match(candidate))
    }
}

/// The values gathered so far.
#[derive(Default)]
struct Values {
    rows: HashMap<String, u64>,
    /// Values held with no count from any file.
    uncounted: usize,
    /// More uncounted values existed than are held.
    overflowed: bool,
}

/// The rows suggestions come from, for every source.
struct Scope<'a> {
    /// The selection's conditions and profile type; `None` when the
    /// selection is the whole window.
    lowered: Option<&'a Lowered>,
    /// The window, `[start, end)` nanoseconds.
    range: std::ops::Range<i64>,
}

/// What a source holds of a scope.
enum Selected {
    /// Every row of the window.
    Window,
    /// The compiled selection over the position range.
    Rows(sfst::CompiledTracePlan, u32, u32),
    /// No row.
    Nothing,
}

impl Scope<'_> {
    /// The rows of `reader`'s file in the scope. `Ok(None)`: the
    /// request's budget ran out.
    fn select(
        &self,
        reader: &sfst::IndexReader<'_>,
        work: &mut sfst::ScanWork,
    ) -> Result<Option<Selected>, sfst::Error> {
        let (lo, hi) = reader.load_timestamps()?.window(self.range.clone());
        if lo >= hi {
            return Ok(Some(Selected::Nothing));
        }
        let Some(lowered) = self.lowered else {
            return Ok(Some(Selected::Window));
        };
        if lowered.links_absent(reader) {
            return Ok(Some(Selected::Nothing));
        }
        let Some(set) = lowered.compile(reader, (lo, hi), DEFAULT_LIMITS, work)? else {
            return Ok(None);
        };
        Ok(Some(if set.count_in_range(lo, hi) == 0 {
            Selected::Nothing
        } else {
            Selected::Rows(set, lo, hi)
        }))
    }
}

/// Add one source's field names. `Ok(false)`: the request's budget ran
/// out.
fn source_keys(
    bytes: &[u8],
    scope: &Scope<'_>,
    work: &mut sfst::ScanWork,
    matches: &impl Fn(&[u8]) -> bool,
    keys: &mut BTreeSet<String>,
) -> Result<bool, sfst::Error> {
    if scope.lowered.is_some() {
        let reader = sfst::IndexReader::open(bytes)?;
        match scope.select(&reader, work)? {
            None => return Ok(false),
            Some(Selected::Nothing) => return Ok(true),
            Some(_) => {}
        }
    }
    let meta = sfst::MetaReader::open(bytes)?;
    for name in meta.field_table()?.names() {
        if !name.starts_with('_') && matches(name.as_bytes()) && !keys.contains(name) {
            keys.insert(name.to_string());
        }
    }
    Ok(true)
}

/// Where a source's value counts go, and the rows read so far to count
/// high-cardinality values.
struct Counts<'a> {
    values: &'a mut Values,
    scanned: &'a mut u64,
}

/// Add one source's values of `key` with selected rows. `Ok(false)`: the
/// request's budget ran out.
fn source_values(
    bytes: &[u8],
    key: &str,
    scope: &Scope<'_>,
    work: &mut sfst::ScanWork,
    matches: &impl Fn(&[u8]) -> bool,
    counts: &mut Counts<'_>,
) -> Result<bool, sfst::Error> {
    let reader = sfst::IndexReader::open(bytes)?;
    if !reader.field_table().contains(key) {
        return Ok(true);
    }
    let (filter, rows) = match scope.select(&reader, work)? {
        None => return Ok(false),
        Some(Selected::Nothing) => return Ok(true),
        Some(Selected::Window) => (reader.compile_filter(&sfst::Filter::new(), None)?, None),
        Some(Selected::Rows(set, lo, hi)) => (set.to_filter(), Some((set, lo, hi))),
    };
    let values = &mut *counts.values;
    match reader.facets(&[key], &filter, scope.range.clone()) {
        Ok(facets) => {
            for (value, rows) in facets.into_iter().flat_map(|facet| facet.values) {
                if rows > 0 && matches(value.as_bytes()) {
                    *values.rows.entry(value).or_default() += u64::from(rows);
                }
            }
            Ok(true)
        }
        Err(sfst::Error::HighCardFacet(_)) => {
            // High-cardinality here. A narrowed selection within the
            // bound: read its rows and count.
            if let Some((set, lo, hi)) = rows {
                let selected = set.count_in_range(lo, hi);
                if counts.scanned.saturating_add(selected) <= SUGGEST_SCAN_ROWS {
                    *counts.scanned += selected;
                    let positions = set.matched_in_range(lo, hi, work);
                    for value in reader
                        .materialize_field(key, &positions)?
                        .into_iter()
                        .flatten()
                    {
                        if matches(value.as_bytes()) {
                            *values.rows.entry(value).or_default() += 1;
                        }
                    }
                    return Ok(true);
                }
            }
            // Otherwise list the values, uncounted.
            reader
                .into_meta_reader()
                .for_each_field_value(key, |value| {
                    if !matches(value) {
                        return ControlFlow::Continue(());
                    }
                    let value = String::from_utf8_lossy(value);
                    if values.rows.contains_key(value.as_ref()) {
                        return ControlFlow::Continue(());
                    }
                    if values.uncounted == UNCOUNTED_VALUES_MAX {
                        values.overflowed = true;
                        return ControlFlow::Break(());
                    }
                    values.uncounted += 1;
                    values.rows.insert(value.into_owned(), 0);
                    ControlFlow::Continue(())
                })?;
            Ok(true)
        }
        Err(error) => Err(error),
    }
}
