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
//! ids to frames. Values of different profile types have different units
//! and are never summed together: every aggregation reads ONE
//! `profile.type`.
//!
//! Flow: [`open`] maps the sealed files and chunk images and indexes each
//! WAL tail into an image with the code that indexes files
//! (`ng_index::index_profiles_range`), once; every operation then reads
//! every source one way, through the index reader, so conditions evaluate
//! identically everywhere. The operations take the opened set by
//! reference: one request runs several over it (the types of the window,
//! then the aggregate of one type) without mapping or indexing twice.
//!
//! # Module map
//!
//! - open — [`open`] and [`Opened`]: the source set made readable.
//! - select — [`Selection`] and [`Condition`]: the window and the
//!   conditions, lowered to `sfst::TracePlan`s and compiled per file.
//! - aggregate — [`profile_types`] (what the selection holds, per profile
//!   type) and [`aggregate`] (one type's value by stack and by time
//!   bucket, with its stacks resolved).
//! - tree — [`build_tree`]: the root-first call tree of one or two
//!   aggregates, cut to a node budget with exact totals.
//! - suggest — [`suggest`]: field names, or the values of one field.
//!
//! The source model is the traces one, which holds nothing trace-specific
//! (ids, WAL coverage, the three source kinds): it is re-exported here
//! under signal-neutral aliases instead of copied.

mod aggregate;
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
    Aggregate, DEFAULT_LIMITS, Frame, ProfileType, ProfileTypes, UNKNOWN_FRAME, aggregate,
    profile_types,
};
pub use open::{Opened, open};
pub use select::{
    Condition, Op, PROFILE_TYPE_FIELD, PROFILE_UNIT_FIELD, ProfilesRequestError, Selection,
};
pub use suggest::{
    SUGGEST_ITEMS_MAX, SuggestData, SuggestQuery, SuggestedValue, Suggestions,
    UNCOUNTED_VALUES_MAX, suggest,
};
pub use tree::{OTHER_NODE, ROOT_NODE, Tree, build_tree};
