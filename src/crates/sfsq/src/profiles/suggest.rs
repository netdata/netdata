//! Filter suggestions: the field names the opened sources hold, or the
//! values of one field with their row counts. Consumer: the `suggest`
//! mode of the otel-profiles Function.
//!
//! Pinned semantics:
//!
//! - **Keys**: every storage field name of the opened sources (those
//!   overlapping the window, file-granular), without the internal
//!   `_`-prefixed ones, in name order.
//! - **Values**: the values of the key with at least one row in the
//!   window, most rows first, then by value. Rows are counted from the
//!   index where the file can (a low- or mid-cardinality field). A file
//!   where the field is high-cardinality cannot count per value without
//!   scanning its rows: its values are listed whole-file (not clipped to
//!   the window) with no rows added, at most [`UNCOUNTED_VALUES_MAX`] of
//!   them over the request (more sets `truncated`).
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

use super::open::Opened;
use super::select::ProfilesRequestError;
use crate::traces::{PartialReason, QueryStatus, TimeWindow};

/// The most items one answer lists; a larger `max_items` is cut to it.
pub const SUGGEST_ITEMS_MAX: usize = 200;

/// The most values held without a row count (see the module docs).
pub const UNCOUNTED_VALUES_MAX: usize = 10_000;

/// A suggestion request.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SuggestQuery {
    /// Values count the rows inside it.
    pub window: TimeWindow,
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
    let max_items = query.max_items.min(SUGGEST_ITEMS_MAX);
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
                None => source_keys(bytes, &matches, &mut keys),
                Some(key) => source_values(bytes, key, query.window, &matches, &mut values),
            };
            if let Err(error) = visited {
                tracing::warn!("sfsq profiles: source {} failed: {error}", source.id);
                status.add(PartialReason::SourceFailure);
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

/// Add one source's field names.
fn source_keys(
    bytes: &[u8],
    matches: &impl Fn(&[u8]) -> bool,
    keys: &mut BTreeSet<String>,
) -> Result<(), sfst::Error> {
    let meta = sfst::MetaReader::open(bytes)?;
    for name in meta.field_table()?.names() {
        if !name.starts_with('_') && matches(name.as_bytes()) && !keys.contains(name) {
            keys.insert(name.to_string());
        }
    }
    Ok(())
}

/// Add one source's values of `key` with rows in the window.
fn source_values(
    bytes: &[u8],
    key: &str,
    window: TimeWindow,
    matches: &impl Fn(&[u8]) -> bool,
    values: &mut Values,
) -> Result<(), sfst::Error> {
    let reader = sfst::IndexReader::open(bytes)?;
    if !reader.field_table().contains(key) {
        return Ok(());
    }
    let range = window.range_ns();
    let (lo, hi) = reader.load_timestamps()?.window(range.clone());
    if lo >= hi {
        return Ok(());
    }
    let every_row = reader.compile_filter(&sfst::Filter::new(), None)?;
    match reader.facets(&[key], &every_row, range) {
        Ok(facets) => {
            for (value, rows) in facets.into_iter().flat_map(|facet| facet.values) {
                if rows > 0 && matches(value.as_bytes()) {
                    *values.rows.entry(value).or_default() += u64::from(rows);
                }
            }
            Ok(())
        }
        // High-cardinality here: list the values, uncounted.
        Err(sfst::Error::HighCardFacet(_)) => {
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
            Ok(())
        }
        Err(error) => Err(error),
    }
}
