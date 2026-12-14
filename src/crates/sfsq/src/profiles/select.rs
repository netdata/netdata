//! What a profile query selects: a time window and conditions on storage
//! fields, lowered once to `sfst::TracePlan`s and compiled per file.
//!
//! Pinned semantics:
//!
//! - A condition names a STORAGE field exactly as stored
//!   (`resource.attributes.service.name`, `attributes.thread.name`,
//!   `profile.type`); the engine keeps no key vocabulary for profiles.
//! - The values of one condition OR; the conditions AND, on the same row.
//! - [`Op::Eq`] is an exact value, [`Op::Contains`] a case-insensitive
//!   substring (`sfst::ContainsMatcher`, the free-text rule).
//! - The negated ops follow the index's pinned negation rule
//!   (`sfst/src/index_reader/trace_plan.rs`): a row satisfies one when it
//!   CARRIES the field and no value of the condition matches. A row
//!   without the field never satisfies a negated condition.
//! - A positive condition on a field a file does not hold selects nothing
//!   there.
//!
//! A selection can also name the spans its rows link to
//! ([`Selection::trace_ids`], [`Selection::span_ids`]). A sample's link is
//! stored in the per-row id columns, which a profiles file carries only
//! when one of its samples is linked and never indexes: the ids are
//! compared row by row over the window's position range (a fixed-width
//! column read), and a file without the columns holds no linked row. The
//! ids of one call OR; each call is one more condition. The all-zero id
//! is "no link" and never matches.
//!
//! One plan cannot OR several substring terms on one field (the index's
//! `PlanMatcher::Contains` holds one term), so a multi-value
//! [`Op::Contains`] compiles each value as its own plan and unions them
//! by complement: the rows matching none are removed from the selection.

use crate::traces::{SourceSetError, TimeWindow};

/// The storage field naming a row's profile type (`cpu`, `alloc_space`,
/// ...). Every aggregation reads the rows of one value.
pub const PROFILE_TYPE_FIELD: &str = "profile.type";
/// The storage field naming the unit of a row's value (`nanoseconds`,
/// `bytes`, `count`, ...).
pub const PROFILE_UNIT_FIELD: &str = "profile.unit";

/// How a [`Condition`] compares the field's stored values.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Op {
    /// The field holds one of the values.
    Eq,
    /// The field is present and holds none of the values.
    Ne,
    /// The field holds a value containing one of the terms,
    /// case-insensitively.
    Contains,
    /// The field is present and holds no value containing any of the
    /// terms.
    NotContains,
}

/// One condition on a storage field. See the module docs.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Condition {
    /// The storage field name, exactly as stored.
    pub key: String,
    pub op: Op,
    /// At least one; several OR.
    pub values: Vec<String>,
}

/// The rows a query reads: those inside `window` that satisfy every
/// condition.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Selection {
    /// Half-open `[after_ns, before_ns)`, on the sample timestamp.
    pub window: TimeWindow,
    pub conditions: Vec<Condition>,
    /// The conditions on the span a row links to; see the module docs.
    pub links: Vec<Link>,
}

/// One condition on the span a row links to: the row's id is one of the
/// listed ones.
#[derive(Debug, Clone, PartialEq, Eq)]
pub enum Link {
    Trace(Vec<sfst::TraceId>),
    Span(Vec<sfst::SpanId>),
}

impl Selection {
    /// Every row of `window`.
    pub fn new(window: TimeWindow) -> Self {
        Self {
            window,
            conditions: Vec::new(),
            links: Vec::new(),
        }
    }

    /// Only the rows that also satisfy `conditions`.
    pub fn conditions(mut self, conditions: Vec<Condition>) -> Self {
        self.conditions = conditions;
        self
    }

    /// Only the rows that also link to one of the traces `ids`.
    pub fn trace_ids(mut self, ids: Vec<sfst::TraceId>) -> Self {
        self.links.push(Link::Trace(ids));
        self
    }

    /// Only the rows that also link to one of the spans `ids`.
    pub fn span_ids(mut self, ids: Vec<sfst::SpanId>) -> Self {
        self.links.push(Link::Span(ids));
        self
    }

    /// Every check an operation makes on the selection before it reads a
    /// source, runnable first: a wire can refuse a bad request before
    /// capturing sources.
    pub fn validate(&self) -> Result<(), ProfilesRequestError> {
        Lowered::new(self, None).map(|_| ())
    }

    /// Whether the selection is the whole window.
    pub(super) fn is_unconditional(&self) -> bool {
        self.conditions.is_empty() && self.links.is_empty()
    }
}

/// A profile request error — nothing was queried.
#[derive(Debug, thiserror::Error)]
pub enum ProfilesRequestError {
    /// A condition (or a suggestion) names no field.
    #[error("a key is empty")]
    EmptyKey,
    /// A condition with nothing to compare against.
    #[error("the condition on {key:?} has no values")]
    NoValues { key: String },
    /// A substring condition with an empty term, which would match nothing.
    #[error("the condition on {key:?} has an empty substring term")]
    EmptyTerm { key: String },
    /// A link condition with no id to compare against.
    #[error("a trace or span id condition has no ids")]
    NoIds,
    /// An aggregation with no profile type to read.
    #[error("the profile type is empty")]
    EmptyProfileType,
    #[error("the grid is empty (zero buckets or non-positive width)")]
    EmptyGrid,
    #[error("the grid's end overflows i64 (width x buckets past the epoch range)")]
    GridOverflow,
    /// A suggestion list of no items.
    #[error("a suggestion request for zero items would return nothing")]
    ZeroItems,
    #[error(transparent)]
    SourceSet(#[from] SourceSetError),
}

/// A selection's conditions lowered once, compiled per file.
pub(super) struct Lowered {
    /// The conditions one plan expresses, AND-combined.
    all_of: sfst::TracePlan,
    /// Per multi-value [`Op::Contains`] condition: one plan per term, of
    /// which a row must match at least one.
    any_of: Vec<Vec<sfst::TracePlan>>,
    /// The trace ids a row must link to: one of each list.
    trace_ids: Vec<Vec<sfst::TraceId>>,
    /// Whether a row must link to listed span ids (terms of `all_of`).
    span_ids: bool,
}

impl Lowered {
    /// Lower the conditions of `selection`, with `only` — a `(field,
    /// value)` every row must also carry (the profile type of an
    /// aggregation).
    pub(super) fn new(
        selection: &Selection,
        only: Option<(&str, &str)>,
    ) -> Result<Self, ProfilesRequestError> {
        let conditions = &selection.conditions;
        let field = |key: &str, matcher, negated| sfst::PlanTerm::Fields {
            fields: vec![key.to_string()],
            matcher,
            negated,
        };
        let mut all_of = Vec::new();
        let mut any_of = Vec::new();
        for condition in conditions {
            let key = condition.key.as_str();
            if key.is_empty() {
                return Err(ProfilesRequestError::EmptyKey);
            }
            if condition.values.is_empty() {
                return Err(ProfilesRequestError::NoValues {
                    key: key.to_string(),
                });
            }
            match condition.op {
                Op::Eq | Op::Ne => all_of.push(field(
                    key,
                    sfst::PlanMatcher::Tokens {
                        exact: condition.values.clone(),
                        patterns: Vec::new(),
                    },
                    condition.op == Op::Ne,
                )),
                Op::Contains | Op::NotContains => {
                    if condition.values.iter().any(String::is_empty) {
                        return Err(ProfilesRequestError::EmptyTerm {
                            key: key.to_string(),
                        });
                    }
                    let negated = condition.op == Op::NotContains;
                    let terms = condition
                        .values
                        .iter()
                        .map(|term| field(key, sfst::PlanMatcher::Contains(term.clone()), negated));
                    // Negated terms AND (the field holds none of them), as
                    // does a single positive one; several positive terms OR.
                    if negated || condition.values.len() == 1 {
                        all_of.extend(terms);
                    } else {
                        any_of.push(
                            terms
                                .map(|term| sfst::TracePlan { terms: vec![term] })
                                .collect(),
                        );
                    }
                }
            }
        }
        if let Some((key, value)) = only {
            all_of.push(sfst::PlanTerm::tokens(
                key,
                vec![value.to_string()],
                Vec::new(),
            ));
        }
        let mut trace_ids = Vec::new();
        let mut span_ids = false;
        for link in &selection.links {
            match link {
                Link::Trace(ids) if ids.is_empty() => return Err(ProfilesRequestError::NoIds),
                Link::Span(ids) if ids.is_empty() => return Err(ProfilesRequestError::NoIds),
                Link::Trace(ids) => trace_ids.push(ids.clone()),
                Link::Span(ids) => {
                    span_ids = true;
                    all_of.push(sfst::PlanTerm::IdColumn {
                        column: sfst::IdColumnKind::SpanId,
                        ids: ids.clone(),
                        negated: false,
                    });
                }
            }
        }
        Ok(Self {
            all_of: sfst::TracePlan { terms: all_of },
            any_of,
            trace_ids,
            span_ids,
        })
    }

    /// Whether the selection needs an id column that `reader`'s file does
    /// not carry: no row of the file is linked, so it holds none of the
    /// selection. Checked before [`compile`](Self::compile), which reads
    /// the columns.
    pub(super) fn links_absent(&self, reader: &sfst::IndexReader<'_>) -> bool {
        let columns = reader.columns_table();
        (!self.trace_ids.is_empty() && !columns.contains(sfst::TraceIds::NAME))
            || (self.span_ids && !columns.contains(sfst::SpanIds::NAME))
    }

    /// The rows of `reader` in the position range that the selection
    /// holds. `Ok(None)`: the request's budget ran out.
    pub(super) fn compile(
        &self,
        reader: &sfst::IndexReader<'_>,
        range: (u32, u32),
        limits: sfst::ScanLimits,
        work: &mut sfst::ScanWork,
    ) -> Result<Option<sfst::CompiledTracePlan>, sfst::Error> {
        // Compiled together, so every high-cardinality probe shares one
        // stream-batch pass: the AND plan, then per OR group every row
        // (the empty plan) followed by the group's terms.
        let mut plans = vec![self.all_of.clone()];
        for group in &self.any_of {
            plans.push(sfst::TracePlan::default());
            plans.extend(group.iter().cloned());
        }
        let Some(compiled) = reader.compile_trace_plans(&plans, range, limits, work)? else {
            return Ok(None);
        };
        let mut compiled = compiled.into_iter();
        let mut set = compiled.next().expect("one compiled plan per plan");
        for group in &self.any_of {
            // The rows matching none of the group's terms leave the set.
            let mut none = compiled.next().expect("one compiled plan per plan");
            for _ in group {
                none.and_not_assign(&compiled.next().expect("one compiled plan per plan"));
            }
            set.and_not_assign(&none);
        }
        for ids in &self.trace_ids {
            set.and_assign(&reader.compile_trace_ids(ids, range)?);
        }
        Ok(Some(set))
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn condition(key: &str, op: Op, values: &[&str]) -> Condition {
        Condition {
            key: key.to_string(),
            op,
            values: values.iter().map(|v| v.to_string()).collect(),
        }
    }

    #[test]
    fn malformed_conditions_are_typed_errors() {
        let window = TimeWindow::new(0, 1).unwrap();
        let lower = |c: Condition| Selection::new(window).conditions(vec![c]).validate();
        assert!(matches!(
            lower(condition("", Op::Eq, &["a"])),
            Err(ProfilesRequestError::EmptyKey)
        ));
        assert!(matches!(
            lower(condition("k", Op::Ne, &[])),
            Err(ProfilesRequestError::NoValues { key }) if key == "k"
        ));
        assert!(matches!(
            lower(condition("k", Op::Contains, &["a", ""])),
            Err(ProfilesRequestError::EmptyTerm { key }) if key == "k"
        ));
        // An empty EXACT value is a value like any other.
        assert!(lower(condition("k", Op::Eq, &[""])).is_ok());
        assert!(matches!(
            Selection::new(window).trace_ids(Vec::new()).validate(),
            Err(ProfilesRequestError::NoIds)
        ));
        assert!(matches!(
            Selection::new(window).span_ids(Vec::new()).validate(),
            Err(ProfilesRequestError::NoIds)
        ));
    }

    #[test]
    fn only_a_multi_value_contains_needs_its_own_plans() {
        let selection = Selection::new(TimeWindow::new(0, 1).unwrap()).conditions(vec![
            condition("a", Op::Eq, &["1", "2"]),
            condition("b", Op::Contains, &["x"]),
            condition("c", Op::NotContains, &["y", "z"]),
            condition("d", Op::Contains, &["p", "q"]),
        ]);
        let lowered = Lowered::new(&selection, Some((PROFILE_TYPE_FIELD, "cpu"))).unwrap();
        // a, b, c's two negated terms, and the profile type.
        assert_eq!(lowered.all_of.terms.len(), 5);
        assert_eq!(lowered.any_of.len(), 1);
        assert_eq!(lowered.any_of[0].len(), 2);
    }
}
