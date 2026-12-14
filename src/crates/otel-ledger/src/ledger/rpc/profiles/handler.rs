//! `OtelProfilesHandler` — the typed `FunctionHandler` for the
//! `otel-profiles` Function.
//!
//! Three modes: the view (one profile type's merged call tree, top
//! functions and timeline over a window and conditions, optionally
//! compared with a baseline selection, broken down by a field and
//! focused on one function), `info` (capability discovery and
//! the stored profile types) and `suggest` (field names, or one field's
//! values, of a selection). Mode selection and every request-SHAPE check
//! happen at deserialization ([`super::wire`]); this handler owns the
//! semantic validation (windows, condition limits, trace and span ids,
//! the grouping field).
//!
//! The view answers over its window snapped outward to the timeline's
//! buckets (the shared grid derivation, `rpc/grid.rs`), so the tree's
//! root total, the reported total and the sum of the timeline are one
//! number. One engine pass over the selected rows answers the profile
//! types, the type read and its groups; the baseline is a second pass
//! over its own selection. The trees (the view's, and a focus's two) are
//! walks over the distinct stacks the pass summed, not over rows.
//! Offloaded files download as for the traces list; suggestions and
//! `info` never download (each offloaded file reports
//! `remote_unavailable`).
//!
//! Netdata-plugin glue only: the engine ([`sfsq::profiles`]) stays
//! wire-neutral; `otel-bridge`'s `HandlerAdapter` owns the JSON
//! round-trip, progress ticker, and cancellation.

use std::sync::Arc;

use async_trait::async_trait;
use file_lifecycle::chunk::ChunkCache;
use file_lifecycle::registry::TenantRegistries;
use file_lifecycle::remote_read::RemoteRead;
use file_registry::TenantId;
use netdata_plugin_protocol::FunctionDeclaration;
use netdata_plugin_types::HttpAccess;
use otel_bridge::function::{FunctionCallContext, FunctionHandler};
use tokio::sync::RwLock;
use tokio_util::sync::CancellationToken;

use sfsq::profiles::{
    Aggregate, Condition, DEFAULT_LIMITS, FocusTarget, Opened, PartialReason, ProfileSource,
    ProfileType, ProfilesRequestError, QueryStatus, SUGGEST_ITEMS_MAX, Selection, StoredTypes,
    SuggestData, SuggestQuery, Suggestions, TimeWindow, aggregate_by, breakdown, build_focus,
    build_tree, open, stored_types, suggest, view_by,
};

use super::super::grid::grid_for_window_s;
use super::super::traces::{
    Capture, CaptureError, RemotePolicy, StatusWire, TracesSourceSupplier, parse_span_id,
    parse_trace_id, resolve_relative_window, resolve_window,
};
use super::wire::{
    BaselineWire, CONDITION_VALUES_MAX, CONDITIONS_MAX, ConditionParams, FocusParams, FocusWire,
    GroupsWire, InfoResponse, OpWire, OtelProfilesRequest, OtelProfilesResponse, ProfileTypeWire,
    ProfilesMode, REQUEST_TEXT_MAX_BYTES, SPAN_ID_KEY, SuggestParams, SuggestResponse,
    TRACE_ID_KEY, TimelineWire, TopFunctionsWire, TreeWire, ViewData, ViewParams, ViewResponse,
    WindowWire,
};
use crate::ledger::wal_prefix::WalPrefixes;

const NS_PER_S: i64 = 1_000_000_000;

/// Shorthand for a failure on the agent's side (HTTP 500).
fn handler_err(message: String) -> netdata_plugin_error::NetdataPluginError {
    netdata_plugin_error::NetdataPluginError::FunctionHandler { message }
}

/// A request the handler rejects (HTTP 400): resending it unchanged fails
/// again.
fn client_err(e: impl std::fmt::Display) -> netdata_plugin_error::NetdataPluginError {
    netdata_plugin_error::NetdataPluginError::BadRequest {
        message: format!("invalid otel-profiles request: {e}"),
    }
}

/// An engine request error after the handler's own checks passed: a
/// rejected source set is the supplier's inconsistency, anything else a
/// disagreement between the handler's checks and the engine's. Either is
/// the agent's failure (HTTP 500), not the caller's.
fn engine_rejected(e: ProfilesRequestError) -> netdata_plugin_error::NetdataPluginError {
    match e {
        ProfilesRequestError::SourceSet(e) => handler_err(format!(
            "otel-profiles internal error: captured source set is inconsistent: {e}"
        )),
        e => handler_err(format!(
            "otel-profiles internal error: the engine rejected a request the handler accepted: \
             {e}"
        )),
    }
}

/// A capture that failed as a whole: a hard error the caller can act on.
/// Too much remote data is the request's (a narrower window fits).
fn capture_error(e: CaptureError) -> netdata_plugin_error::NetdataPluginError {
    let size = |bytes: u64| bytesize::ByteSize::b(bytes).display().si().to_string();
    match e {
        CaptureError::TooLarge { at_least, capacity } => {
            // A 400 is logged at `info` by the bridge; the cache size is
            // the operator's to raise, so say it where they look.
            tracing::warn!(
                "otel-profiles: a query needs at least {} of remote profile data, more than the \
                 {} download cache (`remote_storage.read_cache_max_size`)",
                size(at_least),
                size(capacity)
            );
            netdata_plugin_error::NetdataPluginError::BadRequest {
                message: format!(
                    "this query needs more than {} of remote profile data (at least {}), more \
                     than the download cache holds; narrow the time range or raise \
                     `remote_storage.read_cache_max_size`",
                    size(capacity),
                    size(at_least)
                ),
            }
        }
        CaptureError::EvictionFailed => handler_err(
            "the remote-read download cache directory is unwritable (eviction failed); check \
             its permissions and free space"
                .to_string(),
        ),
        CaptureError::Planning(e) => {
            handler_err(format!("otel-profiles remote planning task failed: {e}"))
        }
    }
}

/// How many views may run at once. A view over a long window reads every
/// row of it; beyond this one answers `busy` at once, so a burst of them
/// cannot stack CPU and memory.
const VIEW_CONCURRENCY: usize = 2;

/// How many suggestion and `info` requests may run at once (a pool of
/// their own, so a slow view never makes a keystroke `busy`).
const SUGGEST_CONCURRENCY: usize = 2;

pub(crate) struct OtelProfilesHandler {
    /// Live source resolution (registries snapshot + WAL chunk indexing),
    /// over the profiles pipeline.
    supplier: TracesSourceSupplier,
    /// Admission for views (see [`VIEW_CONCURRENCY`]).
    views: Arc<tokio::sync::Semaphore>,
    /// Admission for suggestions and `info` (see [`SUGGEST_CONCURRENCY`]).
    suggestions: Arc<tokio::sync::Semaphore>,
}

/// One side of a view, resolved from the wire: the selection the engine
/// reads, over the window snapped outward to its timeline grid.
struct Side {
    selection: Selection,
    grid: sfst::Grid,
    /// The snapped window, unix seconds: the capture range and the
    /// window the answer reports.
    after: u32,
    before: u32,
}

impl Side {
    /// `window` is the canonical `(after, before)` seconds.
    fn new(
        (after, before): (u32, u32),
        conditions: Conditions,
    ) -> netdata_plugin_error::Result<Self> {
        let (grid, after, before) = grid_for_window_s(after, before);
        let window = TimeWindow::new(i64::from(after) * NS_PER_S, i64::from(before) * NS_PER_S)
            .map_err(client_err)?;
        let selection = conditions.over(window);
        selection.validate().map_err(client_err)?;
        Ok(Self {
            selection,
            grid,
            after,
            before,
        })
    }

    fn window(&self) -> WindowWire {
        WindowWire {
            after: self.after,
            before: self.before,
        }
    }

    /// The timeline of this side's grid; all zeros when nothing was
    /// aggregated.
    fn timeline(&self, values: Option<Vec<i64>>) -> TimelineWire {
        TimelineWire {
            bucket_start_s: (self.grid.bucket_start_ns / NS_PER_S) as u32,
            bucket_width_s: (self.grid.bucket_width_ns / NS_PER_S) as u32,
            values: values.unwrap_or_else(|| vec![0; self.grid.num_buckets]),
        }
    }
}

/// What the view's blocking task computed.
struct Computed {
    types: Vec<ProfileType>,
    /// The profile type read; `None` when none was asked for and the
    /// window holds no rows.
    profile_type: Option<String>,
    current: Aggregate,
    baseline: Option<Aggregate>,
    /// Every partial reason of every pass.
    status: QueryStatus,
}

/// `status` with every reason of `other`.
fn merged(status: QueryStatus, other: &QueryStatus) -> QueryStatus {
    match other {
        QueryStatus::Complete => status,
        QueryStatus::Partial(reasons) => reasons.iter().fold(status, |s, &r| s.with(r)),
    }
}

/// The engine half of a view: synchronous, run off the runtime thread.
/// One pass over the current side's rows answers its profile types and
/// the type read; the baseline is one more pass, of that type only. Each
/// pass also sums the type read per value of `group_by` when given.
/// `baseline` carries the baseline side and its sources — `None` for the
/// sources when both sides read one range, which is then opened once.
fn compute(
    current: (&Side, Vec<ProfileSource>),
    baseline: Option<(&Side, Option<Vec<ProfileSource>>)>,
    asked_type: Option<String>,
    group_by: Option<&str>,
    cancel: &CancellationToken,
    progress: &Arc<std::sync::atomic::AtomicUsize>,
) -> Result<Computed, ProfilesRequestError> {
    let (side, sources) = current;
    let opened = open(sources, side.selection.window, cancel, progress)?;
    let seen = view_by(
        &opened,
        &side.selection,
        asked_type.as_deref(),
        group_by,
        Some(side.grid),
        DEFAULT_LIMITS,
        cancel,
    )?;
    let mut status = seen.aggregate.status.clone();
    let read = |opened: &Opened, side: &Side| match &seen.profile_type {
        Some(profile_type) => aggregate_by(
            opened,
            &side.selection,
            profile_type,
            group_by,
            Some(side.grid),
            DEFAULT_LIMITS,
            cancel,
        ),
        None => Ok(Aggregate::empty(None)),
    };
    let baseline = match baseline {
        None => None,
        Some((side, sources)) => {
            let data = match sources {
                Some(sources) => {
                    // The current side's mappings and tail images are
                    // done with.
                    drop(opened);
                    let opened = open(sources, side.selection.window, cancel, progress)?;
                    read(&opened, side)?
                }
                None => read(&opened, side)?,
            };
            status = merged(status, &data.status);
            Some(data)
        }
    };
    Ok(Computed {
        types: seen.types,
        profile_type: seen.profile_type,
        current: seen.aggregate,
        baseline,
        status,
    })
}

impl OtelProfilesHandler {
    /// Over the profiles pipeline's `registries` and WAL `prefixes`, the
    /// chunk cache every signal shares, and — `None` when remote storage
    /// is disabled — the reader of files local retention evicted.
    pub(crate) fn new(
        registries: Arc<RwLock<TenantRegistries>>,
        chunk_cache: Arc<ChunkCache>,
        prefixes: Arc<WalPrefixes>,
        remote: Option<RemoteRead>,
    ) -> Self {
        Self {
            supplier: TracesSourceSupplier::for_chunk_indexing(
                registries,
                chunk_cache,
                prefixes,
                remote,
                ng_index::index_profiles_range,
            ),
            views: Arc::new(tokio::sync::Semaphore::new(VIEW_CONCURRENCY)),
            suggestions: Arc::new(tokio::sync::Semaphore::new(SUGGEST_CONCURRENCY)),
        }
    }

    /// Test-only admission override: `0` makes every view and suggestion
    /// answer `busy`.
    #[cfg(test)]
    pub(crate) fn with_concurrency(mut self, permits: usize) -> Self {
        self.views = Arc::new(tokio::sync::Semaphore::new(permits));
        self.suggestions = Arc::new(tokio::sync::Semaphore::new(permits));
        self
    }

    /// The view: the profile types of the window, and one type's call
    /// tree, top functions and timeline — the requested type, or the one
    /// with the most rows. With `diff`, the same type over the baseline
    /// selection too, each tree node and function carrying both sides.
    async fn view(
        &self,
        ctx: &FunctionCallContext,
        params: &ViewParams,
        tenant: Option<&str>,
    ) -> netdata_plugin_error::Result<OtelProfilesResponse> {
        let now_s = unix_now_s();
        if let Some(profile_type) = &params.profile_type {
            check_text("profile_type", profile_type).map_err(client_err)?;
            if profile_type.is_empty() {
                return Err(client_err(
                    "'profile_type' is empty; omit it for the type with the most rows",
                ));
            }
        }
        let window = canonical_window(params.after, params.before, now_s).map_err(client_err)?;
        let conditions = conditions(&params.conditions).map_err(client_err)?;
        let baseline = match &params.diff {
            None => None,
            Some(diff) => {
                // No baseline window: the comparison's, for comparing
                // two condition sets over one range.
                let window = if diff.after == 0 && diff.before == 0 {
                    window
                } else {
                    canonical_window(diff.after, diff.before, now_s)
                        .map_err(|e| client_err(format!("diff: {e}")))?
                };
                let conditions = match &diff.conditions {
                    Some(own) => {
                        self::conditions(own).map_err(|e| client_err(format!("diff: {e}")))?
                    }
                    None => conditions.clone(),
                };
                Some(Side::new(window, conditions)?)
            }
        };
        let current = Side::new(window, conditions)?;
        if let Some(field) = &params.group_by {
            check_text("group_by", field).map_err(client_err)?;
            if field.is_empty() {
                return Err(client_err("'group_by' is empty; omit it for no breakdown"));
            }
            if field == TRACE_ID_KEY || field == SPAN_ID_KEY {
                return Err(client_err(format!(
                    "'group_by' cannot be {field:?}: it is not a storage field"
                )));
            }
        }
        if let Some(focus) = &params.focus {
            check_text("focus.name", &focus.name).map_err(client_err)?;
            check_text("focus.kind", &focus.kind).map_err(client_err)?;
            if let Some(file) = &focus.file {
                check_text("focus.file", file).map_err(client_err)?;
            }
        }
        let shape = Shape {
            max_nodes: params.node_budget(),
            max_functions: params.function_budget(),
            group_by: params.group_by.clone(),
            max_groups: params.group_budget(),
            focus: params.focus.clone(),
        };

        // Admission before capture (which may download); the permit
        // moves into the blocking task, held until the engine stops.
        let Ok(permit) = Arc::clone(&self.views).try_acquire_owned() else {
            return Ok(view_response(
                &current,
                baseline.as_ref(),
                Computed {
                    types: Vec::new(),
                    profile_type: params.profile_type.clone(),
                    current: Aggregate::empty(None),
                    baseline: baseline.as_ref().map(|_| Aggregate::empty(None)),
                    status: QueryStatus::Partial([PartialReason::Busy].into()),
                },
                &shape,
            ));
        };

        // ONE capture for both sides: one snapshot, so the comparison
        // and the baseline never describe two different corpora. Each
        // side is pruned by its own range; equal ranges are one set.
        let own_baseline_range = baseline
            .as_ref()
            .filter(|b| (b.after, b.before) != (current.after, current.before))
            .map(|b| b.after..b.before);
        let mut ranges = Vec::with_capacity(2);
        ranges.push(current.after..current.before);
        ranges.extend(own_baseline_range.clone());
        let Capture {
            mut sets,
            pins,
            refused,
        } = self
            .supplier
            .capture_ranges(
                &TenantId::resolve_query(tenant),
                &ranges,
                RemotePolicy::Download,
                &ctx.cancellation,
                &ctx.progress,
            )
            .await
            .map_err(capture_error)?;
        // A WAL the capture refused leaves its rows out of the answer: a
        // failed source, never a silent gap.
        let refused = refused.contains(&true);
        // The pops unwind `ranges` (the baseline's was pushed last). A
        // cancelled capture returns no sets; the empty default flows
        // into the engine, which polls the same token.
        let baseline_sources = own_baseline_range.map(|_| sets.pop().unwrap_or_default());
        let current_sources = sets.pop().unwrap_or_default();
        let done = ctx.progress.done_counter();
        let cancel = ctx.cancellation.clone();
        let asked_type = params.profile_type.clone();

        // Sync engine (maps and decompresses files, indexes WAL tails) —
        // off the runtime thread. A panicked task is a handler failure.
        let joined = tokio::task::spawn_blocking(move || {
            let _permit = permit;
            let _pins = pins;
            let computed = compute(
                (&current, current_sources),
                baseline.as_ref().map(|side| (side, baseline_sources)),
                asked_type,
                shape.group_by.as_deref(),
                &cancel,
                &done,
            );
            computed.map(|mut computed| {
                if refused {
                    computed.status = computed.status.with(PartialReason::SourceFailure);
                }
                view_response(&current, baseline.as_ref(), computed, &shape)
            })
        })
        .await;
        match joined {
            Ok(Ok(response)) => Ok(response),
            Ok(Err(e)) => Err(engine_rejected(e)),
            Err(e) => Err(handler_err(format!("otel-profiles view task failed: {e}"))),
        }
    }

    /// The `suggest` mode: field names, or one field's values with their
    /// row counts, from the rows of the request's selection (see
    /// `sfsq::profiles::suggest`).
    async fn suggest(
        &self,
        ctx: &FunctionCallContext,
        params: &SuggestParams,
        tenant: Option<&str>,
    ) -> netdata_plugin_error::Result<OtelProfilesResponse> {
        let max_items = params.max_items.unwrap_or(SUGGEST_ITEMS_MAX);
        if max_items == 0 {
            return Err(client_err(
                "a zero 'max_items' would return nothing; omit it or raise it",
            ));
        }
        if max_items > SUGGEST_ITEMS_MAX {
            return Err(client_err(format!(
                "'max_items' {max_items} exceeds the maximum {SUGGEST_ITEMS_MAX}"
            )));
        }
        if let Some(key) = &params.key {
            check_text("key", key).map_err(client_err)?;
            if key.is_empty() {
                return Err(client_err("'key' is empty; omit it to list the keys"));
            }
        }
        if let Some(term) = &params.term {
            check_text("term", term).map_err(client_err)?;
        }
        if let Some(profile_type) = &params.profile_type {
            check_text("profile_type", profile_type).map_err(client_err)?;
            if profile_type.is_empty() {
                return Err(client_err(
                    "'profile_type' is empty; omit it for every profile type",
                ));
            }
        }
        let (after, before) =
            canonical_window(params.after, params.before, unix_now_s()).map_err(client_err)?;
        let window = TimeWindow::new(i64::from(after) * NS_PER_S, i64::from(before) * NS_PER_S)
            .map_err(client_err)?;
        let selection = conditions(&params.conditions)
            .map_err(client_err)?
            .over(window);
        selection.validate().map_err(client_err)?;
        let query = SuggestQuery {
            selection,
            profile_type: params.profile_type.clone(),
            key: params.key.clone(),
            term: params.term.clone(),
            max_items,
        };
        let empty = |query: &SuggestQuery| match query.key {
            None => Suggestions::Keys(Vec::new()),
            Some(_) => Suggestions::Values(Vec::new()),
        };
        // Validated before admission: a bad request is a client error,
        // not `busy`.
        let Ok(permit) = Arc::clone(&self.suggestions).try_acquire_owned() else {
            return Ok(OtelProfilesResponse::Suggest(SuggestResponse::new(
                SuggestData {
                    items: empty(&query),
                    truncated: false,
                    status: QueryStatus::Partial([PartialReason::Busy].into()),
                },
            )));
        };
        let Capture {
            mut sets,
            pins,
            refused,
        } = self
            .supplier
            .capture(
                &TenantId::resolve_query(tenant),
                after..before,
                1,
                // Suggestions answer per keystroke: offloaded files are
                // reported, never downloaded.
                RemotePolicy::Skip,
                &ctx.cancellation,
                &ctx.progress,
            )
            .await
            .map_err(capture_error)?;
        let sources = sets.pop().unwrap_or_default();
        let refused = refused.first().copied().unwrap_or(false);
        let done = ctx.progress.done_counter();
        let cancel = ctx.cancellation.clone();
        match tokio::task::spawn_blocking(move || {
            let _permit = permit;
            let _pins = pins;
            let opened = open(sources, query.selection.window, &cancel, &done)?;
            suggest(&opened, &query, &cancel)
        })
        .await
        {
            Ok(Ok(mut data)) => {
                if refused {
                    data.status = data.status.with(PartialReason::SourceFailure);
                }
                Ok(OtelProfilesResponse::Suggest(SuggestResponse::new(data)))
            }
            Ok(Err(e)) => Err(engine_rejected(e)),
            Err(e) => Err(handler_err(format!(
                "otel-profiles suggest task failed: {e}"
            ))),
        }
    }

    /// The `info` mode: the descriptor and the profile types the
    /// tenant's stored data holds, from the index of every local file of
    /// the retention and of the active WAL (see
    /// `sfsq::profiles::stored_types`).
    async fn info(
        &self,
        ctx: &FunctionCallContext,
        tenant: Option<&str>,
    ) -> netdata_plugin_error::Result<OtelProfilesResponse> {
        let answer = |stored| OtelProfilesResponse::Info(InfoResponse::new(stored));
        let Ok(permit) = Arc::clone(&self.suggestions).try_acquire_owned() else {
            return Ok(answer(StoredTypes {
                types: Vec::new(),
                status: QueryStatus::Partial([PartialReason::Busy].into()),
            }));
        };
        let Capture {
            mut sets,
            pins,
            refused,
        } = self
            .supplier
            .capture(
                &TenantId::resolve_query(tenant),
                0..u32::MAX,
                1,
                // The descriptor stays cheap whatever the retention
                // holds: offloaded files are reported, never downloaded.
                RemotePolicy::Skip,
                &ctx.cancellation,
                &ctx.progress,
            )
            .await
            .map_err(capture_error)?;
        let sources = sets.pop().unwrap_or_default();
        let refused = refused.first().copied().unwrap_or(false);
        let done = ctx.progress.done_counter();
        let cancel = ctx.cancellation.clone();
        let everything = TimeWindow::new(0, i64::from(u32::MAX) * NS_PER_S).map_err(client_err)?;
        match tokio::task::spawn_blocking(move || {
            let _permit = permit;
            let _pins = pins;
            let opened = open(sources, everything, &cancel, &done)?;
            Ok(stored_types(&opened, &cancel))
        })
        .await
        {
            Ok(Ok(mut stored)) => {
                if refused {
                    stored.status = stored.status.with(PartialReason::SourceFailure);
                }
                Ok(answer(stored))
            }
            Ok(Err(e)) => Err(engine_rejected(e)),
            Err(e) => Err(handler_err(format!("otel-profiles info task failed: {e}"))),
        }
    }
}

/// What a view's answer holds beside the selection: the sizes it is cut
/// to, and the optional breakdown and focus.
struct Shape {
    max_nodes: usize,
    max_functions: usize,
    /// The storage field to break the answer down by.
    group_by: Option<String>,
    max_groups: usize,
    /// The function to focus on.
    focus: Option<FocusParams>,
}

/// Shape a view's answer. The tree and the top functions are built here,
/// on the caller's (blocking) thread: one walk over every stack of both
/// sides; a focus is one more walk, for its two trees.
fn view_response(
    current: &Side,
    baseline: Option<&Side>,
    computed: Computed,
    shape: &Shape,
) -> OtelProfilesResponse {
    let Computed {
        types,
        profile_type,
        current: mut data,
        baseline: mut baseline_data,
        status,
    } = computed;
    let (tree, top_functions) = build_tree(
        &data,
        baseline_data.as_ref(),
        shape.max_nodes,
        shape.max_functions,
    );
    let focus = shape.focus.as_ref().map(|focus| {
        let target = FocusTarget {
            name: &focus.name,
            kind: &focus.kind,
            file: focus.file.as_deref(),
        };
        let focus = build_focus(&data, baseline_data.as_ref(), target, shape.max_nodes);
        FocusWire::from(focus)
    });
    // An answer that read nothing (busy) still carries the keys asked
    // for: an empty breakdown.
    let groups = shape.group_by.as_ref().map(|key| {
        let current_groups = data.groups.take().unwrap_or_default();
        let baseline_groups = baseline_data
            .as_mut()
            .map(|data| data.groups.take().unwrap_or_default());
        let groups = breakdown(
            current_groups,
            baseline_groups,
            shape.max_groups,
            current.grid.num_buckets,
        );
        GroupsWire::new(key.clone(), groups)
    });
    // The read type's unit, from the comparison side's rows; a type only
    // the baseline holds has none to report.
    let unit = profile_type
        .as_deref()
        .and_then(|name| types.iter().find(|t| t.name == name))
        .map(|t| t.unit.clone())
        .unwrap_or_default();
    let baseline = baseline
        .zip(baseline_data)
        .map(|(side, data)| BaselineWire {
            window: side.window(),
            total: data.total,
            rows: data.rows,
            timeline: side.timeline(data.timeline),
        });
    OtelProfilesResponse::View(Box::new(ViewResponse::new(ViewData {
        profile_type,
        unit,
        profile_types: types
            .into_iter()
            .map(|t| ProfileTypeWire {
                name: t.name,
                unit: t.unit,
                rows: t.rows,
                total: t.total,
            })
            .collect(),
        window: current.window(),
        total: data.total,
        rows: data.rows,
        tree: TreeWire::from(tree),
        top_functions: TopFunctionsWire::from(top_functions),
        timeline: current.timeline(data.timeline),
        baseline,
        groups,
        focus,
        status: StatusWire::from(&status),
    })))
}

/// Canonicalize a Functions-convention window into absolute
/// `(after, before)` seconds, exactly as the traces Functions view does:
/// negative values relative, unspecified bounds defaulted (`before` →
/// now, `after` → 900 s before it), `after < before` enforced.
fn canonical_window(after: i64, before: i64, now_s: u32) -> Result<(u32, u32), String> {
    let (after, before) = resolve_relative_window(after, before, now_s)?;
    let window = resolve_window(after, before, now_s, None)?;
    Ok((window.capture.start, window.capture.end))
}

/// The conditions of one selection as the engine reads them: those on
/// storage fields, and those on the linked span.
#[derive(Clone, Default)]
struct Conditions {
    fields: Vec<Condition>,
    /// Each list is one condition: the sample links to one of its ids.
    trace_ids: Vec<Vec<sfst::TraceId>>,
    span_ids: Vec<Vec<sfst::SpanId>>,
}

impl Conditions {
    /// The selection of the rows of `window` satisfying every condition.
    fn over(self, window: TimeWindow) -> Selection {
        let mut selection = Selection::new(window).conditions(self.fields);
        for ids in self.trace_ids {
            selection = selection.trace_ids(ids);
        }
        for ids in self.span_ids {
            selection = selection.span_ids(ids);
        }
        selection
    }
}

/// The wire conditions as the engine's, within the request limits.
fn conditions(params: &[ConditionParams]) -> Result<Conditions, String> {
    if params.len() > CONDITIONS_MAX {
        return Err(format!(
            "{} conditions exceed the limit of {CONDITIONS_MAX}",
            params.len()
        ));
    }
    let mut out = Conditions::default();
    for c in params {
        check_text("key", &c.key)?;
        if c.values.len() > CONDITION_VALUES_MAX {
            return Err(format!(
                "the condition on {:?} carries {} values, more than {CONDITION_VALUES_MAX}",
                c.key,
                c.values.len()
            ));
        }
        for value in &c.values {
            check_text("value", value)?;
        }
        let is_trace = c.key == TRACE_ID_KEY;
        if !is_trace && c.key != SPAN_ID_KEY {
            out.fields.push(Condition {
                key: c.key.clone(),
                op: c.op.into(),
                values: c.values.clone(),
            });
            continue;
        }
        // An id is compared whole: the other ops have no meaning for it.
        if c.op != OpWire::Eq {
            return Err(format!(
                "the condition on {:?} supports only the '=' operator",
                c.key
            ));
        }
        if c.values.is_empty() {
            return Err(format!("the condition on {:?} has no values", c.key));
        }
        let invalid = |e: String| format!("the condition on {:?}: {e}", c.key);
        if is_trace {
            let ids: Result<Vec<_>, _> = c.values.iter().map(|v| parse_trace_id(v)).collect();
            out.trace_ids.push(ids.map_err(invalid)?);
        } else {
            let ids: Result<Vec<_>, _> = c.values.iter().map(|v| parse_span_id(v)).collect();
            out.span_ids.push(ids.map_err(invalid)?);
        }
    }
    Ok(out)
}

/// Refuse a request string longer than [`REQUEST_TEXT_MAX_BYTES`].
fn check_text(name: &str, text: &str) -> Result<(), String> {
    if text.len() > REQUEST_TEXT_MAX_BYTES {
        return Err(format!(
            "'{name}' is {} bytes, more than the {REQUEST_TEXT_MAX_BYTES} allowed",
            text.len()
        ));
    }
    Ok(())
}

/// The wall clock as unix seconds, saturating at the u32 horizon (the
/// registry's second-granular time type).
fn unix_now_s() -> u32 {
    std::time::SystemTime::now()
        .duration_since(std::time::UNIX_EPOCH)
        .unwrap_or_default()
        .as_secs()
        .min(u64::from(u32::MAX)) as u32
}

#[async_trait]
impl FunctionHandler for OtelProfilesHandler {
    type Request = OtelProfilesRequest;
    type Response = OtelProfilesResponse;

    async fn on_call(
        &self,
        ctx: FunctionCallContext,
        req: Self::Request,
    ) -> netdata_plugin_error::Result<Self::Response> {
        let tenant = req.tenant.as_deref();
        match &req.mode {
            ProfilesMode::View(params) => self.view(&ctx, params, tenant).await,
            ProfilesMode::Info => self.info(&ctx, tenant).await,
            ProfilesMode::Suggest(params) => self.suggest(&ctx, params, tenant).await,
        }
    }

    /// Advertise the function to the agent/Cloud: `global` (not scoped to one
    /// node), tagged `profiles`, accessible to signed-in users of the same
    /// space on a commercial plan (profiles are a paid feature, as traces
    /// are), with the SENSITIVE_DATA flag since profiles reveal process and
    /// function names.
    fn declaration(&self) -> FunctionDeclaration {
        let mut d = FunctionDeclaration::new("otel-profiles", "Query OpenTelemetry profiles");
        d.global = true;
        d.tags = Some("profiles".to_string());
        d.access = Some(
            HttpAccess::SIGNED_ID
                | HttpAccess::SAME_SPACE
                | HttpAccess::COMMERCIAL_SPACE
                | HttpAccess::SENSITIVE_DATA,
        );
        d
    }
}

#[cfg(test)]
mod tests;
