//! The aggregation over a selection: what it holds per profile type, and
//! one type's value by call stack and by time bucket with its stacks
//! resolved to frames. [`view`] answers both from one pass over the
//! selected rows; [`aggregate`] reads one type only (a comparison's
//! baseline).
//!
//! Pinned semantics:
//!
//! - **Rows**: one stored sample is one row; a resent sample counts each
//!   time it is stored. A row counts when its timestamp is inside the
//!   selection's window and it satisfies every condition.
//! - **One type per sum**: values of different profile types have
//!   different units, so every sum is of the rows of one `profile.type`.
//! - **The type read**: [`view`] reads the asked type, or without one the
//!   type with the most rows in the selection (ties go to the lesser
//!   name). An asked type the selection does not hold reads as nothing.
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
//!
//! How one source is read: the selection compiles to one position set,
//! and one index lookup per `profile.type` value of the file splits it by
//! type (bitmap work, no row visit). Each selected row is then visited
//! once, for its value and, for the type read, its stack id. Frames are
//! held once per aggregate ([`Aggregate::frames`]) and the stacks index
//! them, so a frame name is hashed once per file, not once per stack.

use std::collections::HashMap;
use std::sync::Arc;

// The maps the pass probes once per row, stack or frame.
use hashbrown::HashMap as FastMap;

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

/// One profile type's value over a selection.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Aggregate {
    /// The summed value per stack id.
    pub by_stack: HashMap<u64, i64>,
    /// The frame table of `stacks`: each distinct `(name, kind)` once.
    pub frames: Vec<Frame>,
    /// Per stack id in `by_stack`: its frames, leaf first, as indexes
    /// into `frames`.
    pub stacks: HashMap<u64, Box<[u32]>>,
    /// The sum of every counted row's value.
    pub total: i64,
    /// The counted rows.
    pub rows: u64,
    /// The summed value per grid bucket, in time order; `None` without a
    /// grid.
    pub timeline: Option<Vec<i64>>,
    pub status: QueryStatus,
}

impl Aggregate {
    /// The aggregate of no rows, with a zero timeline when `grid` is
    /// given.
    pub fn empty(grid: Option<sfst::Grid>) -> Self {
        Self {
            by_stack: HashMap::new(),
            frames: Vec::new(),
            stacks: HashMap::new(),
            total: 0,
            rows: 0,
            timeline: grid.map(|grid| vec![0; grid.num_buckets]),
            status: QueryStatus::Complete,
        }
    }

    /// The frames of stack `id`, leaf first; `None` for an id the
    /// aggregate does not hold.
    pub fn frames_of(&self, id: u64) -> Option<impl Iterator<Item = &Frame> + '_> {
        let stack = self.stacks.get(&id)?;
        Some(stack.iter().map(|&frame| &self.frames[frame as usize]))
    }
}

/// The answer of [`view`]: the selection per profile type, and the
/// aggregate of the type read.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct View {
    /// The types with at least one row, most rows first, then by name.
    pub types: Vec<ProfileType>,
    /// The type `aggregate` reads; `None` when none was asked for and the
    /// selection holds no row.
    pub profile_type: Option<String>,
    /// That type's value; its status is the status of the whole pass.
    pub aggregate: Aggregate,
}

/// The profile types the selection holds and the aggregate of one of
/// them — `profile_type`, or the one with the most rows — from one pass
/// over the selected rows. See the module docs for the pinned semantics.
pub fn view(
    opened: &Opened,
    selection: &Selection,
    profile_type: Option<&str>,
    grid: Option<sfst::Grid>,
    limits: sfst::ScanLimits,
    cancel: &CancellationToken,
) -> Result<View, ProfilesRequestError> {
    if profile_type == Some("") {
        return Err(ProfilesRequestError::EmptyProfileType);
    }
    check_grid(grid)?;
    let lowered = Lowered::new(selection, None)?;
    let read = Read::EveryType {
        detailed: profile_type,
    };
    let (mut fold, status) = pass(opened, selection, &lowered, read, grid, limits, cancel);

    let mut types: Vec<ProfileType> = fold
        .types
        .iter()
        .map(|(name, sum)| ProfileType {
            name: name.clone(),
            unit: sum.unit(),
            rows: sum.rows,
            total: sum.total,
        })
        .collect();
    types.sort_unstable_by(|a, b| b.rows.cmp(&a.rows).then_with(|| a.name.cmp(&b.name)));
    let profile_type = profile_type
        .map(str::to_string)
        .or_else(|| types.first().map(|t| t.name.clone()));
    let read = profile_type
        .as_deref()
        .and_then(|name| fold.types.remove(name));
    Ok(View {
        types,
        profile_type,
        aggregate: fold.finish(read, grid, status),
    })
}

/// One profile type's value over the selection: by stack id, in total,
/// and per bucket of `grid` when given, with every stack id resolved to
/// its frames. Reads the rows of that type only. See the module docs for
/// the pinned semantics.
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
    check_grid(grid)?;
    let lowered = Lowered::new(selection, Some((PROFILE_TYPE_FIELD, profile_type)))?;
    let read = Read::OneType(profile_type);
    let (mut fold, status) = pass(opened, selection, &lowered, read, grid, limits, cancel);
    let read = fold.types.remove(profile_type);
    Ok(fold.finish(read, grid, status))
}

/// A profile type the opened sources hold.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct StoredType {
    /// The `profile.type` value.
    pub name: String,
    /// The `profile.unit` most of its rows carry; empty when none names
    /// one.
    pub unit: String,
    /// Its rows in the opened sources.
    pub rows: u64,
}

/// The answer of [`stored_types`].
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct StoredTypes {
    /// Most rows first, then by name.
    pub types: Vec<StoredType>,
    pub status: QueryStatus,
}

/// The profile types the opened sources hold, whole files (not clipped
/// to a window), counted from each file's index: no row is visited.
/// Source failures and cancellation as in the aggregations.
pub fn stored_types(opened: &Opened, cancel: &CancellationToken) -> StoredTypes {
    let mut status = opened.status();
    let mut work = sfst::ScanWork::default();
    let mut fold = Fold::default();
    if !opened.cancelled() {
        for source in &opened.sources {
            if cancel.is_cancelled() {
                status.add(PartialReason::Cancelled);
                fold = Fold::default();
                break;
            }
            match source_stored_types(source.mapped.bytes(), &mut work) {
                Ok(Some(types)) => fold.add(Shard {
                    types: types.into_iter().map(|t| (t.name, t.sum)).collect(),
                    resolved: Vec::new(),
                }),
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
    let mut types: Vec<StoredType> = fold
        .types
        .iter()
        .map(|(name, sum)| StoredType {
            name: name.clone(),
            unit: sum.unit(),
            rows: sum.rows,
        })
        .collect();
    types.sort_unstable_by(|a, b| b.rows.cmp(&a.rows).then_with(|| a.name.cmp(&b.name)));
    StoredTypes {
        types,
        status: status.finish(),
    }
}

/// The types of one whole source. `Ok(None)`: the budget ran out.
fn source_stored_types(
    bytes: &[u8],
    work: &mut sfst::ScanWork,
) -> Result<Option<Vec<TypeRows>>, sfst::Error> {
    let reader = sfst::IndexReader::open(bytes)?;
    let range = (0, reader.summary().record_count);
    if range.1 == 0 || !reader.field_table().contains(PROFILE_TYPE_FIELD) {
        return Ok(Some(Vec::new()));
    }
    let every_row = sfst::TracePlan::default();
    let Some(selected) = reader.compile_trace_plan(&every_row, range, DEFAULT_LIMITS, work)? else {
        return Ok(None);
    };
    split_by_type(&reader, selected, range, DEFAULT_LIMITS, work)
}

fn check_grid(grid: Option<sfst::Grid>) -> Result<(), ProfilesRequestError> {
    let Some(grid) = grid else {
        return Ok(());
    };
    if grid.num_buckets == 0 || grid.bucket_width_ns <= 0 {
        return Err(ProfilesRequestError::EmptyGrid);
    }
    grid.bucket_width_ns
        .checked_mul(grid.num_buckets as i64)
        .and_then(|span| grid.bucket_start_ns.checked_add(span))
        .ok_or(ProfilesRequestError::GridOverflow)?;
    Ok(())
}

/// Which rows of the selection a pass reads, and how.
#[derive(Clone, Copy)]
enum Read<'a> {
    /// The rows of this type only (the selection's plan holds the type),
    /// by stack and by bucket.
    OneType(&'a str),
    /// Every row, summed per type; by stack and by bucket for `detailed`,
    /// or for every type when the type to read is not known yet.
    EveryType { detailed: Option<&'a str> },
}

impl Read<'_> {
    fn detailed(&self, profile_type: &str) -> bool {
        match *self {
            Read::OneType(_) | Read::EveryType { detailed: None } => true,
            Read::EveryType {
                detailed: Some(asked),
            } => asked == profile_type,
        }
    }
}

/// What every source of a pass is evaluated against.
struct Request<'a> {
    lowered: &'a Lowered,
    /// The selection's window, `[start, end)` nanoseconds.
    range: std::ops::Range<i64>,
    read: Read<'a>,
    grid: Option<sfst::Grid>,
    limits: sfst::ScanLimits,
}

/// Fold every source of `opened`, newest first, until the budget runs
/// out. A cancelled pass folds nothing.
fn pass(
    opened: &Opened,
    selection: &Selection,
    lowered: &Lowered,
    read: Read<'_>,
    grid: Option<sfst::Grid>,
    limits: sfst::ScanLimits,
    cancel: &CancellationToken,
) -> (Fold, QueryStatus) {
    let request = Request {
        lowered,
        range: selection.window.range_ns(),
        read,
        grid,
        limits,
    };
    let mut status = opened.status();
    let mut work = sfst::ScanWork::default();
    let mut fold = Fold::default();
    if !opened.cancelled() {
        for source in &opened.sources {
            if cancel.is_cancelled() {
                status.add(PartialReason::Cancelled);
                fold = Fold::default();
                break;
            }
            match evaluate(source.mapped.bytes(), &request, &mut fold, &mut work) {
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
    (fold, status.finish())
}

/// One profile type's numbers, in one source or folded over several.
#[derive(Default)]
struct TypeSum {
    rows: u64,
    total: i64,
    /// Rows per `profile.unit` value.
    units: HashMap<String, u64>,
    /// The value per stack id; filled for a type read in detail.
    by_stack: FastMap<u64, i64>,
    /// The value per grid bucket; empty without a grid, without rows, or
    /// for a type not read in detail.
    timeline: Vec<i64>,
}

impl TypeSum {
    fn merge(&mut self, other: TypeSum) {
        self.rows += other.rows;
        self.total = self.total.saturating_add(other.total);
        for (unit, rows) in other.units {
            *self.units.entry(unit).or_default() += rows;
        }
        if self.by_stack.is_empty() {
            self.by_stack = other.by_stack;
        } else {
            for (id, value) in other.by_stack {
                let sum = self.by_stack.entry(id).or_default();
                *sum = sum.saturating_add(value);
            }
        }
        if self.timeline.is_empty() {
            self.timeline = other.timeline;
        } else {
            for (sum, value) in self.timeline.iter_mut().zip(other.timeline) {
                *sum = sum.saturating_add(value);
            }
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

/// One source's numbers: per type with rows, and the stacks the fold had
/// not resolved, already in the fold's frame indexes.
#[derive(Default)]
struct Shard {
    types: Vec<(String, TypeSum)>,
    resolved: Vec<(u64, Box<[u32]>)>,
}

/// One type of one source: its rows of the selection.
struct TypeRows {
    name: String,
    set: sfst::CompiledTracePlan,
    sum: TypeSum,
}

/// Evaluate one source. Any error drops the whole source; the caller
/// reports it. `Ok(None)`: the request's budget ran out. `fold` is read
/// for the stacks already resolved, and gains the frames of the new ones
/// (after the last step that can fail).
fn evaluate(
    bytes: &[u8],
    request: &Request<'_>,
    fold: &mut Fold,
    work: &mut sfst::ScanWork,
) -> Result<Option<Shard>, sfst::Error> {
    let limits = request.limits;
    let reader = sfst::IndexReader::open(bytes)?;
    let timestamps = reader.load_timestamps()?;
    let (lo, hi) = timestamps.window(request.range.clone());
    let mut shard = Shard::default();
    if lo >= hi
        || !reader.field_table().contains(PROFILE_TYPE_FIELD)
        || request.lowered.links_absent(&reader)
    {
        return Ok(Some(shard));
    }
    let Some(selected) = request.lowered.compile(&reader, (lo, hi), limits, work)? else {
        return Ok(None);
    };
    let rows = selected.count_in_range(lo, hi);
    if rows == 0 {
        return Ok(Some(shard));
    }
    let types = match request.read {
        Read::OneType(name) => vec![TypeRows {
            name: name.to_string(),
            set: selected,
            sum: TypeSum {
                rows,
                ..TypeSum::default()
            },
        }],
        Read::EveryType { .. } => {
            let Some(types) = split_by_type(&reader, selected, (lo, hi), limits, work)? else {
                return Ok(None);
            };
            types
        }
    };
    let visits: u64 = types.iter().map(|t| t.sum.rows).sum();
    if work.rows_visited.saturating_add(visits) > limits.rows {
        return Ok(None);
    }

    let values = values_column(&reader, hi)?;
    let detailed = types.iter().any(|t| request.read.detailed(&t.name));
    let stack_ids = if detailed {
        let stack_ids = reader.stack_ids()?;
        if stack_ids.len() < hi as usize {
            return Err(sfst::Error::CorruptIndex(format!(
                "stack id column holds {} rows, the timestamps at least {hi}",
                stack_ids.len()
            )));
        }
        Some(stack_ids)
    } else {
        None
    };
    let buckets = match request.grid {
        Some(grid) if detailed => timestamps.bucket_ranges(grid),
        _ => Vec::new(),
    };
    // A file with no dictionary chunk resolves nothing.
    let dictionary = if detailed && reader.has_stack_dictionary() {
        Some(reader.stack_dictionary()?)
    } else {
        None
    };

    // Nothing below fails: the sums and the fold's frames stay whole.
    for TypeRows { name, set, mut sum } in types {
        let positions = set.matched_in_range(lo, hi, work);
        match &stack_ids {
            Some(stack_ids) if request.read.detailed(&name) => {
                for &position in &positions {
                    let value = values[position as usize];
                    sum.total = sum.total.saturating_add(value);
                    let of_stack = sum
                        .by_stack
                        .entry(stack_ids.get(position as usize).as_u64())
                        .or_default();
                    *of_stack = of_stack.saturating_add(value);
                }
                if !buckets.is_empty() {
                    sum.timeline = vec![0; buckets.len()];
                    // Positions are in time order, as the bucket ranges are.
                    let mut next = 0;
                    for (bucket, &(bucket_lo, bucket_hi)) in buckets.iter().enumerate() {
                        while next < positions.len() && positions[next] < bucket_lo {
                            next += 1;
                        }
                        while next < positions.len() && positions[next] < bucket_hi {
                            let value = values[positions[next] as usize];
                            sum.timeline[bucket] = sum.timeline[bucket].saturating_add(value);
                            next += 1;
                        }
                    }
                }
            }
            _ => {
                for &position in &positions {
                    sum.total = sum.total.saturating_add(values[position as usize]);
                }
            }
        }
        shard.types.push((name, sum));
    }

    // This file's frame indexes as the fold's, each resolved once.
    const UNMAPPED: u32 = u32::MAX;
    let mut frame_map = vec![UNMAPPED; dictionary.as_ref().map_or(0, |d| d.frame_count())];
    // Two types of one file can share a stack.
    let several = shard
        .types
        .iter()
        .filter(|(_, sum)| !sum.by_stack.is_empty());
    let mut seen = (several.count() > 1).then(hashbrown::HashSet::new);
    for (_, sum) in &shard.types {
        for &id in sum.by_stack.keys() {
            let known = fold.stacks.get(&id);
            if known.is_some_and(|stack| !fold.frames.is_unresolved(stack))
                || seen.as_mut().is_some_and(|seen| !seen.insert(id))
            {
                continue;
            }
            let known = known.is_some();
            let indexes = dictionary
                .as_ref()
                .and_then(|d| Some((d, d.frame_indexes(id)?)));
            match indexes {
                Some((dictionary, indexes)) => {
                    let stack = indexes
                        .iter()
                        .map(|&local| {
                            let slot = &mut frame_map[local as usize];
                            if *slot == UNMAPPED {
                                // In range: the reader accepts only a
                                // well-formed dictionary.
                                let (name, kind) =
                                    dictionary.frame(local).unwrap_or((UNKNOWN_FRAME, ""));
                                *slot = fold.frames.intern(name, kind);
                            }
                            *slot
                        })
                        .collect();
                    shard.resolved.push((id, stack));
                }
                // Unresolved here too: say so once.
                None if !known => {
                    let unknown = fold.frames.intern(UNKNOWN_FRAME, "");
                    shard.resolved.push((id, Box::new([unknown])));
                }
                None => {}
            }
        }
    }
    Ok(Some(shard))
}

/// The selected rows of one source split by profile type, each type with
/// its row count and the rows per unit: one index lookup per type — and,
/// only when the file holds several units, one per (type, unit) pair —
/// compiled in one call. No row is visited. `Ok(None)`: the request's
/// budget ran out.
fn split_by_type(
    reader: &sfst::IndexReader<'_>,
    selected: sfst::CompiledTracePlan,
    (lo, hi): (u32, u32),
    limits: sfst::ScanLimits,
    work: &mut sfst::ScanWork,
) -> Result<Option<Vec<TypeRows>>, sfst::Error> {
    let names = reader.field_values(PROFILE_TYPE_FIELD)?;
    let units = if reader.field_table().contains(PROFILE_UNIT_FIELD) {
        reader.field_values(PROFILE_UNIT_FIELD)?
    } else {
        Vec::new()
    };
    let exactly = |field: &str, value: &str| {
        sfst::PlanTerm::tokens(field, vec![value.to_string()], Vec::new())
    };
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
        if sum.rows > 0 {
            found.push(TypeRows {
                name,
                set: of_type,
                sum,
            });
        }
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

/// The distinct frames of a fold, each `(name, kind)` held once.
#[derive(Default)]
struct FrameTable {
    frames: Vec<Frame>,
    /// Every name and kind, shared by the frames that use it.
    strings: FastMap<Arc<str>, u32>,
    index: FastMap<(u32, u32), u32>,
    /// The index of the [`UNKNOWN_FRAME`] stand-in, once interned.
    unknown: Option<u32>,
}

impl FrameTable {
    fn string(&mut self, s: &str) -> (u32, Arc<str>) {
        if let Some((shared, &id)) = self.strings.get_key_value(s) {
            return (id, Arc::clone(shared));
        }
        let id = self.strings.len() as u32;
        let shared: Arc<str> = s.into();
        self.strings.insert(Arc::clone(&shared), id);
        (id, shared)
    }

    fn intern(&mut self, name: &str, kind: &str) -> u32 {
        let (name_id, name) = self.string(name);
        let (kind_id, kind) = self.string(kind);
        if let Some(&frame) = self.index.get(&(name_id, kind_id)) {
            return frame;
        }
        let frame = self.frames.len() as u32;
        if &*name == UNKNOWN_FRAME && kind.is_empty() {
            self.unknown = Some(frame);
        }
        self.frames.push(Frame { name, kind });
        self.index.insert((name_id, kind_id), frame);
        frame
    }

    /// Whether `stack` is the stand-in of a stack no file resolved so far.
    fn is_unresolved(&self, stack: &[u32]) -> bool {
        matches!(stack, [frame] if Some(*frame) == self.unknown)
    }
}

/// The pass folded over the evaluated sources.
#[derive(Default)]
struct Fold {
    types: HashMap<String, TypeSum>,
    frames: FrameTable,
    /// The frames of every stack id summed so far, of whatever type.
    stacks: FastMap<u64, Box<[u32]>>,
}

impl Fold {
    fn add(&mut self, shard: Shard) {
        for (name, sum) in shard.types {
            match self.types.get_mut(&name) {
                Some(folded) => folded.merge(sum),
                None => {
                    self.types.insert(name, sum);
                }
            }
        }
        // Replaces the `[unknown]` stand-in of a stack an earlier file
        // could not resolve.
        self.stacks.extend(shard.resolved);
    }

    /// The aggregate of the type read, `read` being its sums (`None`: the
    /// selection holds no row of it).
    fn finish(
        mut self,
        read: Option<TypeSum>,
        grid: Option<sfst::Grid>,
        status: QueryStatus,
    ) -> Aggregate {
        let mut out = Aggregate::empty(grid);
        out.status = status;
        let Some(read) = read else {
            return out;
        };
        // Only the stacks of the type read (a pass over every type
        // resolved the others' too).
        if self.stacks.len() != read.by_stack.len() {
            self.stacks.retain(|id, _| read.by_stack.contains_key(id));
        }
        out.rows = read.rows;
        out.total = read.total;
        out.by_stack = read.by_stack.into_iter().collect();
        out.stacks = self.stacks.into_iter().collect();
        out.frames = self.frames.frames;
        if let Some(timeline) = &mut out.timeline
            && !read.timeline.is_empty()
        {
            *timeline = read.timeline;
        }
        out
    }
}
