//! The two aggregations over a selection: what it holds per profile type
//! ([`profile_types`]), and one type's value by call stack and by time
//! bucket with its stacks resolved to frames ([`aggregate`]).
//!
//! Pinned semantics:
//!
//! - **Rows**: one stored sample is one row; a resent sample counts each
//!   time it is stored. A row counts when its timestamp is inside the
//!   selection's window and it satisfies every condition.
//! - **One type per sum**: values of different profile types have
//!   different units, so [`aggregate`] reads the rows of exactly one
//!   `profile.type` and [`profile_types`] sums each type on its own.
//! - **Sums saturate** at the `i64` range instead of wrapping.
//! - **Stacks**: a stack id is a content hash, equal for the same frames
//!   in every file, so values sum across files by id and the first file
//!   that resolves an id names its frames (leaf first, as stored). An id
//!   no visited file's dictionary holds resolves to the single frame
//!   [`UNKNOWN_FRAME`]: its value stays in the totals.
//! - **Timeline**: with a grid, the value per bucket of the rows the
//!   grid's range holds. A grid covering the window makes the buckets sum
//!   to the total; rows of the window outside the grid count in the total
//!   only.
//! - **One budget**: sources are read newest first; plan compiles and
//!   extracted rows count into one budget ([`DEFAULT_LIMITS`]), and once
//!   it runs out the older sources are left out
//!   ([`WorkCeiling`](PartialReason::WorkCeiling)).
//!
//! A source that cannot be read is dropped whole
//! ([`SourceFailure`](PartialReason::SourceFailure)) and the rest still
//! count; cancellation is all-or-empty.

use std::collections::HashMap;
use std::sync::Arc;

use tokio_util::sync::CancellationToken;

use super::open::Opened;
use super::select::{
    Lowered, PROFILE_TYPE_FIELD, PROFILE_UNIT_FIELD, ProfilesRequestError, Selection,
};
use crate::traces::{PartialReason, QueryStatus};

/// The name of the one frame of a stack its file cannot resolve (the
/// flattener's name for a frame the sender could not describe).
pub const UNKNOWN_FRAME: &str = ng_flatten::UNKNOWN_FRAME;

/// The work budget of one operation: extracted rows and stream-batch rows
/// scanned (the span explorer's rows budget, as the view is polled the
/// same way), and dictionary bytes walked (the search's value).
pub const DEFAULT_LIMITS: sfst::ScanLimits = sfst::ScanLimits {
    rows: 4_000_000,
    dict_bytes: 512 << 20,
};

/// One frame of a call stack.
#[derive(Debug, Clone, PartialEq, Eq, Hash)]
pub struct Frame {
    /// The function name.
    pub name: Arc<str>,
    /// The frame's runtime (`native`, `kernel`, `jvm`, ...); may be empty.
    pub kind: Arc<str>,
}

/// What a selection holds of one profile type.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ProfileType {
    /// The `profile.type` value.
    pub name: String,
    /// The `profile.unit` its rows carry — the most frequent one when
    /// they disagree; empty when no row names one.
    pub unit: String,
    /// The selection's rows of this type.
    pub rows: u64,
    /// The sum of their values.
    pub total: i64,
}

/// The answer of [`profile_types`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct ProfileTypes {
    /// The types with at least one row, most rows first, then by name.
    pub types: Vec<ProfileType>,
    pub status: QueryStatus,
}

/// The answer of [`aggregate`]: one profile type's value over a selection.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Aggregate {
    /// The summed value per stack id.
    pub by_stack: HashMap<u64, i64>,
    /// The frames of every stack id in `by_stack`, leaf first.
    pub stacks: HashMap<u64, Arc<[Frame]>>,
    /// The sum of every counted row's value.
    pub total: i64,
    /// The counted rows.
    pub rows: u64,
    /// The summed value per grid bucket, in time order; `None` without a
    /// grid.
    pub timeline: Option<Vec<i64>>,
    pub status: QueryStatus,
}

/// The profile types the selection holds, each with its rows, value sum
/// and unit. See the module docs for the pinned semantics.
pub fn profile_types(
    opened: &Opened,
    selection: &Selection,
    limits: sfst::ScanLimits,
    cancel: &CancellationToken,
) -> Result<ProfileTypes, ProfilesRequestError> {
    let lowered = Lowered::new(&selection.conditions, None)?;
    let mut status = opened.status();
    let mut work = sfst::ScanWork::default();
    let mut types: HashMap<String, TypeSum> = HashMap::new();
    if !opened.cancelled() {
        for source in &opened.sources {
            if cancel.is_cancelled() {
                status.add(PartialReason::Cancelled);
                types.clear();
                break;
            }
            let range = selection.window.range_ns();
            match source_types(source.mapped.bytes(), &lowered, range, limits, &mut work) {
                Ok(Some(found)) => {
                    for (name, sum) in found {
                        types.entry(name).or_default().merge(sum);
                    }
                }
                Ok(None) => {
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
    let mut types: Vec<ProfileType> = types
        .into_iter()
        .map(|(name, sum)| ProfileType {
            unit: sum.unit(),
            name,
            rows: sum.rows,
            total: sum.total,
        })
        .collect();
    types.sort_unstable_by(|a, b| b.rows.cmp(&a.rows).then_with(|| a.name.cmp(&b.name)));
    Ok(ProfileTypes {
        types,
        status: status.finish(),
    })
}

/// One profile type's numbers, in one source or folded over several.
#[derive(Default)]
struct TypeSum {
    rows: u64,
    total: i64,
    /// Rows per `profile.unit` value.
    units: HashMap<String, u64>,
}

impl TypeSum {
    fn merge(&mut self, other: TypeSum) {
        self.rows += other.rows;
        self.total = self.total.saturating_add(other.total);
        for (unit, rows) in other.units {
            *self.units.entry(unit).or_default() += rows;
        }
    }

    /// The unit most rows carry; ties go to the lesser name.
    fn unit(&self) -> String {
        self.units
            .iter()
            .max_by(|a, b| a.1.cmp(b.1).then_with(|| b.0.cmp(a.0)))
            .map(|(unit, _)| unit.clone())
            .unwrap_or_default()
    }
}

/// The types of one source with rows in the selection. `Ok(None)`: the
/// request's budget ran out. Any error drops the whole source.
fn source_types(
    bytes: &[u8],
    lowered: &Lowered,
    range: std::ops::Range<i64>,
    limits: sfst::ScanLimits,
    work: &mut sfst::ScanWork,
) -> Result<Option<Vec<(String, TypeSum)>>, sfst::Error> {
    let reader = sfst::IndexReader::open(bytes)?;
    let (lo, hi) = reader.load_timestamps()?.window(range);
    let fields = reader.field_table();
    if lo >= hi || !fields.contains(PROFILE_TYPE_FIELD) {
        return Ok(Some(Vec::new()));
    }
    let Some(selected) = lowered.compile(&reader, (lo, hi), limits, work)? else {
        return Ok(None);
    };
    if selected.count_in_range(lo, hi) == 0 {
        return Ok(Some(Vec::new()));
    }
    let names = reader.field_values(PROFILE_TYPE_FIELD)?;
    let units = if fields.contains(PROFILE_UNIT_FIELD) {
        reader.field_values(PROFILE_UNIT_FIELD)?
    } else {
        Vec::new()
    };
    let exactly = |field: &str, value: &str| {
        sfst::PlanTerm::tokens(field, vec![value.to_string()], Vec::new())
    };
    // One plan per type; and, only when the file holds several units, one
    // per (type, unit) pair to say which unit a type's rows carry. All
    // are dictionary lookups compiled in one call.
    let several_units = units.len() > 1;
    let mut plans = Vec::new();
    for name in &names {
        plans.push(sfst::TracePlan {
            terms: vec![exactly(PROFILE_TYPE_FIELD, name)],
        });
        if several_units {
            plans.extend(units.iter().map(|unit| sfst::TracePlan {
                terms: vec![
                    exactly(PROFILE_TYPE_FIELD, name),
                    exactly(PROFILE_UNIT_FIELD, unit),
                ],
            }));
        }
    }
    let Some(compiled) = reader.compile_trace_plans(&plans, (lo, hi), limits, work)? else {
        return Ok(None);
    };
    let values = values_column(&reader, hi)?;
    let mut compiled = compiled.into_iter();
    let mut found = Vec::new();
    for name in names {
        let mut of_type = compiled.next().expect("one compiled plan per plan");
        of_type.and_assign(&selected);
        let mut sum = TypeSum {
            rows: of_type.count_in_range(lo, hi),
            ..TypeSum::default()
        };
        if several_units {
            for unit in &units {
                let mut pair = compiled.next().expect("one compiled plan per plan");
                pair.and_assign(&selected);
                let rows = pair.count_in_range(lo, hi);
                if rows > 0 {
                    sum.units.insert(unit.clone(), rows);
                }
            }
        } else if let Some(unit) = units.first() {
            sum.units.insert(unit.clone(), sum.rows);
        }
        if sum.rows == 0 {
            continue;
        }
        if work.rows_visited.saturating_add(sum.rows) > limits.rows {
            return Ok(None);
        }
        for position in of_type.matched_in_range(lo, hi, work) {
            sum.total = sum.total.saturating_add(values[position as usize]);
        }
        found.push((name, sum));
    }
    Ok(Some(found))
}

/// The value column, checked to hold a value for every position below
/// `hi`, so indexing it by a matched position cannot go out of bounds on
/// a damaged file.
fn values_column(reader: &sfst::IndexReader<'_>, hi: u32) -> Result<Vec<i64>, sfst::Error> {
    let values = reader.values()?.0;
    if values.len() < hi as usize {
        return Err(sfst::Error::CorruptIndex(format!(
            "value column holds {} rows, the timestamps at least {hi}",
            values.len()
        )));
    }
    Ok(values)
}

/// One profile type's value over the selection: by stack id, in total,
/// and per bucket of `grid` when given, with every stack id resolved to
/// its frames. See the module docs for the pinned semantics.
pub fn aggregate(
    opened: &Opened,
    selection: &Selection,
    profile_type: &str,
    grid: Option<sfst::Grid>,
    limits: sfst::ScanLimits,
    cancel: &CancellationToken,
) -> Result<Aggregate, ProfilesRequestError> {
    if profile_type.is_empty() {
        return Err(ProfilesRequestError::EmptyProfileType);
    }
    if let Some(grid) = grid {
        if grid.num_buckets == 0 || grid.bucket_width_ns <= 0 {
            return Err(ProfilesRequestError::EmptyGrid);
        }
        grid.bucket_width_ns
            .checked_mul(grid.num_buckets as i64)
            .and_then(|span| grid.bucket_start_ns.checked_add(span))
            .ok_or(ProfilesRequestError::GridOverflow)?;
    }
    let lowered = Lowered::new(
        &selection.conditions,
        Some((PROFILE_TYPE_FIELD, profile_type)),
    )?;
    let request = Request {
        lowered: &lowered,
        range: selection.window.range_ns(),
        grid,
        limits,
    };
    let mut status = opened.status();
    let mut work = sfst::ScanWork::default();
    let mut fold = Fold::new(grid);
    if !opened.cancelled() {
        for source in &opened.sources {
            if cancel.is_cancelled() {
                status.add(PartialReason::Cancelled);
                fold = Fold::new(grid);
                break;
            }
            match evaluate(source.mapped.bytes(), &request, &fold.stacks, &mut work) {
                Ok(Some(shard)) => fold.add(shard),
                Ok(None) => {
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
    Ok(Aggregate {
        by_stack: fold.by_stack,
        stacks: fold.stacks,
        total: fold.total,
        rows: fold.rows,
        timeline: fold.timeline,
        status: status.finish(),
    })
}

/// What every source of an aggregation is evaluated against.
struct Request<'a> {
    lowered: &'a Lowered,
    /// The selection's window, `[start, end)` nanoseconds.
    range: std::ops::Range<i64>,
    grid: Option<sfst::Grid>,
    limits: sfst::ScanLimits,
}

/// One source's numbers for an aggregation.
#[derive(Default)]
struct Shard {
    rows: u64,
    total: i64,
    by_stack: HashMap<u64, i64>,
    /// Per grid bucket; empty without a grid or without rows.
    timeline: Vec<i64>,
    /// The frames, leaf first, of the stack ids the fold has not resolved
    /// yet.
    resolved: Vec<(u64, Vec<(String, String)>)>,
}

/// Evaluate one source; `known` are the stack ids already resolved, which
/// are not looked up again. Any error drops the whole source; the caller
/// reports it. `Ok(None)`: the request's budget ran out.
fn evaluate(
    bytes: &[u8],
    request: &Request<'_>,
    known: &HashMap<u64, Arc<[Frame]>>,
    work: &mut sfst::ScanWork,
) -> Result<Option<Shard>, sfst::Error> {
    let limits = request.limits;
    let reader = sfst::IndexReader::open(bytes)?;
    let timestamps = reader.load_timestamps()?;
    let (lo, hi) = timestamps.window(request.range.clone());
    let mut shard = Shard::default();
    if lo >= hi {
        return Ok(Some(shard));
    }
    let Some(set) = request.lowered.compile(&reader, (lo, hi), limits, work)? else {
        return Ok(None);
    };
    shard.rows = set.count_in_range(lo, hi);
    if shard.rows == 0 {
        return Ok(Some(shard));
    }
    if work.rows_visited.saturating_add(shard.rows) > limits.rows {
        return Ok(None);
    }
    let positions = set.matched_in_range(lo, hi, work);
    let values = values_column(&reader, hi)?;
    let stack_ids = reader.stack_ids()?;
    if stack_ids.len() < hi as usize {
        return Err(sfst::Error::CorruptIndex(format!(
            "stack id column holds {} rows, the timestamps at least {hi}",
            stack_ids.len()
        )));
    }
    for &position in &positions {
        let value = values[position as usize];
        shard.total = shard.total.saturating_add(value);
        let sum = shard
            .by_stack
            .entry(stack_ids.get(position as usize).as_u64())
            .or_default();
        *sum = sum.saturating_add(value);
    }

    if let Some(grid) = request.grid {
        shard.timeline = vec![0; grid.num_buckets];
        // Positions are in time order, as the bucket ranges are.
        let mut next = 0;
        for (bucket, (bucket_lo, bucket_hi)) in
            timestamps.bucket_ranges(grid).into_iter().enumerate()
        {
            while next < positions.len() && positions[next] < bucket_lo {
                next += 1;
            }
            while next < positions.len() && positions[next] < bucket_hi {
                let value = values[positions[next] as usize];
                shard.timeline[bucket] = shard.timeline[bucket].saturating_add(value);
                next += 1;
            }
        }
    }

    // A file with no dictionary chunk resolves nothing.
    let dictionary = if reader.has_stack_dictionary() {
        Some(reader.stack_dictionary()?)
    } else {
        None
    };
    for &id in shard.by_stack.keys() {
        let known = known.get(&id);
        if known.is_some_and(|frames| !is_unresolved(frames)) {
            continue;
        }
        match dictionary.as_ref().and_then(|d| d.frames(id)) {
            Some(frames) => shard.resolved.push((
                id,
                frames
                    .map(|(name, kind)| (name.to_string(), kind.to_string()))
                    .collect(),
            )),
            // Unresolved here too: say so once.
            None if known.is_none() => shard
                .resolved
                .push((id, vec![(UNKNOWN_FRAME.to_string(), String::new())])),
            None => {}
        }
    }
    Ok(Some(shard))
}

/// Whether `frames` is the stand-in of a stack no file resolved so far.
fn is_unresolved(frames: &[Frame]) -> bool {
    matches!(frames, [frame] if &*frame.name == UNKNOWN_FRAME && frame.kind.is_empty())
}

/// The aggregate folded over the evaluated sources.
struct Fold {
    rows: u64,
    total: i64,
    by_stack: HashMap<u64, i64>,
    stacks: HashMap<u64, Arc<[Frame]>>,
    timeline: Option<Vec<i64>>,
    /// Every frame name and kind, shared by the stacks that use it.
    strings: std::collections::HashSet<Arc<str>>,
}

impl Fold {
    fn new(grid: Option<sfst::Grid>) -> Self {
        Self {
            rows: 0,
            total: 0,
            by_stack: HashMap::new(),
            stacks: HashMap::new(),
            timeline: grid.map(|grid| vec![0; grid.num_buckets]),
            strings: std::collections::HashSet::new(),
        }
    }

    fn intern(&mut self, s: String) -> Arc<str> {
        if let Some(shared) = self.strings.get(s.as_str()) {
            return Arc::clone(shared);
        }
        let shared: Arc<str> = s.into();
        self.strings.insert(Arc::clone(&shared));
        shared
    }

    fn add(&mut self, shard: Shard) {
        self.rows += shard.rows;
        self.total = self.total.saturating_add(shard.total);
        for (id, value) in shard.by_stack {
            let sum = self.by_stack.entry(id).or_default();
            *sum = sum.saturating_add(value);
        }
        if let Some(timeline) = &mut self.timeline {
            for (sum, value) in timeline.iter_mut().zip(shard.timeline) {
                *sum = sum.saturating_add(value);
            }
        }
        for (id, frames) in shard.resolved {
            let frames: Arc<[Frame]> = frames
                .into_iter()
                .map(|(name, kind)| Frame {
                    name: self.intern(name),
                    kind: self.intern(kind),
                })
                .collect();
            // Replaces the `[unknown]` stand-in of a stack an earlier
            // file could not resolve.
            self.stacks.insert(id, frames);
        }
    }
}
