//! The source set made readable, once per request.
//!
//! [`open`] validates the set, drops the sources that hold nothing for
//! the request's window, maps each sealed file and chunk image, and
//! indexes each WAL tail into an in-memory image with the code that
//! indexes files (`ng_index::index_profiles_range`) — so a tail evaluates
//! exactly like a sealed file and there is no second evaluator to keep
//! equal. What could not be opened is recorded as a partial reason that
//! every operation over the set reports.
//!
//! Sources are kept newest first (the traces order: tails, then by
//! summary end, then by id), so an operation that stops at its work
//! ceiling has left out the older data, and the caller's vector order
//! never changes a result.

use std::sync::Arc;
use std::sync::atomic::{AtomicUsize, Ordering};

use tokio_util::sync::CancellationToken;

use super::select::ProfilesRequestError;
use super::{ProfileSource, SourceId};
use crate::source::{Mapped, map_source};
use crate::traces::order::newest_first;
use crate::traces::{PartialReason, StatusBuilder, TimeWindow, validate_sources};

/// One source's bytes, ready for the index reader.
pub(super) struct OpenSource {
    pub(super) id: SourceId,
    pub(super) mapped: Mapped,
}

/// A source set opened by [`open`]: what every operation of one request
/// reads. Holds the file mappings and the tail images, so the data stays
/// readable (and unchanged) across the operations.
pub struct Opened {
    pub(super) sources: Vec<OpenSource>,
    /// Why the set lacks data the window may hold: sources that failed or
    /// could not be obtained, or a cancelled open.
    reasons: Vec<PartialReason>,
}

impl Opened {
    /// A status builder holding the open's partial reasons, for an
    /// operation to add its own to.
    pub(super) fn status(&self) -> StatusBuilder {
        let mut status = StatusBuilder::new();
        for &reason in &self.reasons {
            status.add(reason);
        }
        status
    }

    /// Whether the open was cancelled: the set is then empty and every
    /// operation over it answers empty.
    pub(super) fn cancelled(&self) -> bool {
        self.reasons.contains(&PartialReason::Cancelled)
    }

    /// How many sources are readable.
    pub fn len(&self) -> usize {
        self.sources.len()
    }

    /// Whether no source is readable.
    pub fn is_empty(&self) -> bool {
        self.sources.is_empty()
    }
}

/// Open `sources` for the operations of one request over `window` (the
/// widest window the request reads; sources entirely outside it are
/// dropped by their summaries). `progress` ticks once per source.
/// Cancellation is all-or-empty: a cancelled open holds no source and
/// the `Cancelled` reason. Pure sync — invoke off any async runtime
/// thread.
pub fn open(
    mut sources: Vec<ProfileSource>,
    window: TimeWindow,
    cancel: &CancellationToken,
    progress: &Arc<AtomicUsize>,
) -> Result<Opened, ProfilesRequestError> {
    validate_sources(&sources)?;
    newest_first(&mut sources);
    let mut opened = Opened {
        sources: Vec::with_capacity(sources.len()),
        reasons: Vec::new(),
    };
    for source in &sources {
        if cancel.is_cancelled() {
            return Ok(Opened {
                sources: Vec::new(),
                reasons: vec![PartialReason::Cancelled],
            });
        }
        match prepare(source, &window) {
            Prepared::Outside => {}
            Prepared::Unavailable => opened.reasons.push(PartialReason::RemoteUnavailable),
            Prepared::Failed(error) => {
                tracing::warn!(
                    "sfsq profiles: source {} failed: {error}",
                    source.source_id()
                );
                opened.reasons.push(PartialReason::SourceFailure);
            }
            Prepared::Open(mapped) => opened.sources.push(OpenSource {
                id: source.source_id().clone(),
                mapped,
            }),
        }
        progress.fetch_add(1, Ordering::Relaxed);
    }
    Ok(opened)
}

/// What one source contributes to a request.
enum Prepared {
    Open(Mapped),
    /// Holds data for the window but cannot be read.
    Failed(String),
    /// A remote file whose bytes could not be obtained.
    Unavailable,
    /// Holds no data for the window.
    Outside,
}

/// Map a source, or index a WAL tail into an image.
fn prepare(source: &ProfileSource, window: &TimeWindow) -> Prepared {
    let overlaps = |summary: &sfst::Summary| {
        window.overlaps_summary(summary.min_timestamp_s, summary.max_timestamp_s)
    };
    match source {
        ProfileSource::Sfst(candidate) => {
            if !overlaps(&candidate.summary) {
                return Prepared::Outside;
            }
            match map_source(&candidate.source) {
                Ok(mapped) => Prepared::Open(mapped),
                Err(error) => Prepared::Failed(error.to_string()),
            }
        }
        ProfileSource::Tail(tail) => {
            match ng_index::index_profiles_range(&tail.path, tail.coverage.range) {
                Ok((summary, _)) if !overlaps(&summary) => Prepared::Outside,
                Ok((_, bytes)) => Prepared::Open(Mapped::Memory(Arc::new(bytes))),
                Err(error) => Prepared::Failed(format!("indexing the tail image: {error}")),
            }
        }
        ProfileSource::Unavailable(unavailable) => {
            if overlaps(&unavailable.summary) {
                Prepared::Unavailable
            } else {
                Prepared::Outside
            }
        }
    }
}
