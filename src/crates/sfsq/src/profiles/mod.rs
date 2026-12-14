//! Multi-source profile-query subsystem: which call stacks account for a
//! profile's value over a time range and a set of conditions, as a merged
//! call tree, a timeline and a comparison of two selections, plus the
//! filter suggestions.
//!
//! Same philosophy as [`traces`](crate::traces): neutral, transport-free —
//! plain Rust data in and out; the consumer (the ledger's `otel-profiles`
//! Function) maps its own request and response format onto it. The same
//! two contracts hold: no silent degradation (a source that fails, or
//! whose bytes could not be obtained, is a reason in the
//! [`QueryStatus`], and the rest still count) and validated source
//! identity ([`validate_sources`]).
//!
//! Stored shape (`ng-flatten/src/profiles.rs`): one row per sample, with a
//! timestamp, a signed `value`, a `stack_id`, and facet fields
//! (`resource.attributes.*`, `scope.*`, `profile.type`, `profile.unit`,
//! `attributes.*`); each file carries the dictionary resolving its stack
//! ids to frames — a function name, a runtime kind and, where the sender
//! named one and the file was written since they are stored, the source
//! file of the function — and, when a sample of it links to a span, the trace id
//! and span id columns. Values of different profile types have different
//! units and are never summed together: every aggregation reads ONE
//! `profile.type`.
//!
//! Flow: [`open`] maps the sealed files and chunk images and indexes each
//! WAL tail into an image with the code that indexes files
//! (`ng_index::index_profiles_range`), once; every operation then reads
//! every source one way, through the index reader, so conditions evaluate
//! identically everywhere. The operations take the opened set by
//! reference: one request can run several over it (a view, then its
//! baseline) without mapping or indexing twice.
//!
//! # Module map
//!
//! - open — [`open`] and [`Opened`]: the source set made readable.
//! - select — [`Selection`], [`Condition`] and [`Link`]: the window, the
//!   conditions and the linked spans, lowered to `sfst::TracePlan`s and
//!   compiled per file.
//! - aggregate — [`view`] (what the selection holds per profile type, and
//!   one type's value by stack and by time bucket with its stacks
//!   resolved, in one pass), [`aggregate`] (one type only) and
//!   [`stored_types`] (the types the sources hold, from the indexes);
//!   [`view_by`] and [`aggregate_by`] also sum the type read per value of
//!   a grouping field, in the same pass.
//! - group — [`breakdown`]: the largest groups of one or two aggregates,
//!   the rest summed.
//! - tree — [`build_tree`]: the root-first call tree of one or two
//!   aggregates, cut to a node budget with exact totals, and their top
//!   functions; [`build_focus`]: one function's caller and callee trees.
//! - suggest — [`suggest`]: field names, or the values of one field, of
//!   a selection.
//!
//! The source model is the traces one, which holds nothing trace-specific
//! (ids, WAL coverage, the three source kinds): it is re-exported here
//! under signal-neutral aliases instead of copied.

mod aggregate;
mod group;
mod open;
mod select;
mod suggest;
mod tree;

pub use crate::traces::{
    PartialReason, QueryStatus, SourceId, SourceSetError, TimeWindow, WalCoverage, WindowError,
    validate_sources,
};

/// A source of profile data: a sealed SFST or an in-memory chunk image, a
/// WAL tail, or a source whose bytes could not be obtained. The traces
/// source model, which is signal-neutral.
pub type ProfileSource = crate::traces::TraceSource;
/// A sealed or in-memory SFST source ([`ProfileSource::Sfst`]).
pub type ProfileSfstCandidate = crate::traces::TraceSfstCandidate;
/// An active WAL's un-indexed tail ([`ProfileSource::Tail`]).
pub type ProfileWalTail = crate::traces::TraceWalTail;
/// A source whose bytes could not be obtained
/// ([`ProfileSource::Unavailable`]).
pub type ProfileUnavailable = crate::traces::TraceUnavailable;

pub use aggregate::{
    Aggregate, DEFAULT_LIMITS, Frame, GROUP_VALUES_MAX, GroupSum, Groups, ProfileType, StoredType,
    StoredTypes, UNKNOWN_FRAME, View, aggregate, aggregate_by, stored_types, view, view_by,
};
pub use group::{Breakdown, OtherGroups, breakdown};
pub use open::{Opened, open};
pub use select::{
    Condition, Link, Op, PROFILE_TYPE_FIELD, PROFILE_UNIT_FIELD, ProfilesRequestError, Selection,
};
pub use suggest::{
    SUGGEST_ITEMS_MAX, SUGGEST_SCAN_ROWS, SuggestData, SuggestQuery, SuggestedValue, Suggestions,
    UNCOUNTED_VALUES_MAX, suggest,
};
pub use tree::{
    Focus, FocusTarget, OTHER_NODE, ROOT_NODE, TopFunctions, Tree, build_focus, build_tree,
};
