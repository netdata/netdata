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
//! - **Frames**: a frame is a function, `(name, kind, source file)`; the
//!   file is empty when unknown, which is every frame of a file stored
//!   before source files were. Frames of old and new files therefore meet
//!   in one frame table, and a function whose file is known in one file
//!   and not in another is two frames.
//! - **Timeline**: with a grid, the value per bucket of the rows the
//!   grid's range holds. A grid covering the window makes the buckets sum
//!   to the total; rows of the window outside the grid count in the total
//!   only.
//! - **Groups**: with a grouping field ([`view_by`], [`aggregate_by`]),
//!   the rows of the type read are also summed per value of that storage
//!   field: value, rows and, with a grid, value per bucket
//!   ([`Aggregate::groups`]). Every row is in exactly one group: a row
//!   without the field is in the group of the empty string, a row
//!   carrying several values of it in the group of the first. The groups
//!   therefore sum to the total, and per bucket to the timeline. At most
//!   [`GROUP_VALUES_MAX`] distinct values are held; the rows of any
//!   further value are summed together ([`Groups::untracked`]) and
//!   [`Groups::truncated`] is set. The group read visits each row of the
//!   type once more, which counts into the budget.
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
//! once, for its value and, for the type read, its stack id; a grouping
//! field is one more column read at the same positions. Frames are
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

/// The most distinct values of a grouping field one aggregate holds; see
/// the module docs.
pub const GROUP_VALUES_MAX: usize = 10_000;

/// One frame of a call stack: a function. The three fields together are
/// its identity.
#[derive(Debug, Clone, PartialEq, Eq, Hash)]
pub struct Frame {
    /// The function name.
    pub name: Arc<str>,
    /// The frame's runtime (`native`, `kernel`, `jvm`, ...); may be empty.
    pub kind: Arc<str>,
    /// The source file that defines the function; empty when unknown (the
    /// sender named none, or the file was stored before source files were).
    pub file: Arc<str>,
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

/// The numbers of one group of rows.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct GroupSum {
    /// The sum of the rows' values.
    pub total: i64,
    /// The rows.
    pub rows: u64,
    /// The summed value per grid bucket, in time order; empty without a
    /// grid.
    pub timeline: Vec<i64>,
}

impl GroupSum {
    /// Add `other`'s numbers.
    pub fn add(&mut self, other: &GroupSum) {
        self.total = self.total.saturating_add(other.total);
        self.rows += other.rows;
        if self.timeline.is_empty() {
            self.timeline.clone_from(&other.timeline);
        } else {
            for (sum, value) in self.timeline.iter_mut().zip(&other.timeline) {
                *sum = sum.saturating_add(*value);
            }
        }
    }

    fn row(&mut self, value: i64, bucket: Option<usize>, buckets: usize) {
        self.total = self.total.saturating_add(value);
        self.rows += 1;
        if let Some(bucket) = bucket {
            if self.timeline.is_empty() {
                self.timeline = vec![0; buckets];
            }
            self.timeline[bucket] = self.timeline[bucket].saturating_add(value);
        }
    }
}

/// One profile type's value per value of a grouping field. See the
/// module docs.
#[derive(Debug, Clone, Default, PartialEq, Eq)]
pub struct Groups {
    /// Per value of the field (the empty string: rows without it).
    pub by_value: HashMap<String, GroupSum>,
    /// The rows of the values beyond [`GROUP_VALUES_MAX`], together.
    pub untracked: GroupSum,
    /// More distinct values existed than `by_value` holds.
    pub truncated: bool,
}

impl Groups {
    /// The sum of `value`'s group, new or known; the untracked sum for a
    /// new value beyond the bound.
    fn of(&mut self, value: &str) -> &mut GroupSum {
        if !self.by_value.contains_key(value) {
            if self.by_value.len() >= GROUP_VALUES_MAX {
                self.truncated = true;
                return &mut self.untracked;
            }
            self.by_value.insert(value.to_string(), GroupSum::default());
        }
        self.by_value.get_mut(value).expect("present or inserted")
    }

    fn merge(&mut self, other: Groups) {
        self.truncated |= other.truncated;
        self.untracked.add(&other.untracked);
        if self.by_value.is_empty() {
            self.by_value = other.by_value;
            return;
        }
        for (value, sum) in other.by_value {
            self.of(&value).add(&sum);
        }
    }
}

/// One profile type's value over a selection.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct Aggregate {
    /// The summed value per stack id.
    pub by_stack: HashMap<u64, i64>,
    /// The frame table of `stacks`: each distinct `(name, kind, file)`
    /// once.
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
    /// The value per value of the grouping field; `None` when the
    /// aggregation was not asked to group.
    pub groups: Option<Groups>,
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
            groups: None,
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
    view_by(opened, selection, profile_type, None, grid, limits, cancel)
}

/// [`view`], with the type read also summed per value of the storage
/// field `group_by` when given ([`Aggregate::groups`]), in the same pass.
pub fn view_by(
    opened: &Opened,
    selection: &Selection,
    profile_type: Option<&str>,
    group_by: Option<&str>,
    grid: Option<sfst::Grid>,
    limits: sfst::ScanLimits,
    cancel: &CancellationToken,
) -> Result<View, ProfilesRequestError> {
    if profile_type == Some("") {
        return Err(ProfilesRequestError::EmptyProfileType);
    }
    if group_by == Some("") {
        return Err(ProfilesRequestError::EmptyKey);
    }
    check_grid(grid)?;
    let lowered = Lowered::new(selection, None)?;
    let read = Read::EveryType {
        detailed: profile_type,
    };
    let request = Request {
        lowered: &lowered,
        range: selection.window.range_ns(),
        read,
        group_by,
        grid,
        limits,
    };
    let (mut fold, status) = pass(opened, &request, cancel);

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
        aggregate: fold.finish(read, &request, status),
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
    aggregate_by(opened, selection, profile_type, None, grid, limits, cancel)
}

/// [`aggregate`], also summed per value of the storage field `group_by`
/// when given ([`Aggregate::groups`]), in the same pass.
pub fn aggregate_by(
    opened: &Opened,
    selection: &Selection,
    profile_type: &str,
    group_by: Option<&str>,
    grid: Option<sfst::Grid>,
    limits: sfst::ScanLimits,
    cancel: &CancellationToken,
) -> Result<Aggregate, ProfilesRequestError> {
    if profile_type.is_empty() {
        return Err(ProfilesRequestError::EmptyProfileType);
    }
    if group_by == Some("") {
        return Err(ProfilesRequestError::EmptyKey);
    }
    check_grid(grid)?;
    let lowered = Lowered::new(selection, Some((PROFILE_TYPE_FIELD, profile_type)))?;
    let request = Request {
        lowered: &lowered,
        range: selection.window.range_ns(),
        read: Read::OneType(profile_type),
        group_by,
        grid,
        limits,
    };
    let (mut fold, status) = pass(opened, &request, cancel);
    let read = fold.types.remove(profile_type);
    Ok(fold.finish(read, &request, status))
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
    /// The storage field the rows read in detail are also summed by.
    group_by: Option<&'a str>,
    grid: Option<sfst::Grid>,
    limits: sfst::ScanLimits,
}

/// Fold every source of `opened`, newest first, until the budget runs
/// out. A cancelled pass folds nothing.
fn pass(opened: &Opened, request: &Request<'_>, cancel: &CancellationToken) -> (Fold, QueryStatus) {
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
            match evaluate(source.mapped.bytes(), request, &mut fold, &mut work) {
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
    /// The value per value of the grouping field; filled for a type read
    /// in detail of a request that groups.
    groups: Groups,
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
        self.groups.merge(other.groups);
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
    // The group read visits the rows read in detail once more.
    let visits: u64 = types
        .iter()
        .map(|t| match request.group_by {
            Some(_) if request.read.detailed(&t.name) => t.sum.rows.saturating_mul(2),
            _ => t.sum.rows,
        })
        .sum();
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

    // The grouping field's column, only where the file holds the field:
    // elsewhere every row is in the group of the empty string.
    let group_by = request
        .group_by
        .map(|field| (field, reader.field_table().contains(field)));

    // The fold is not touched before the last step that can fail (the
    // group column read): its frames stay whole.
    for TypeRows { name, set, mut sum } in types {
        let positions = set.matched_in_range(lo, hi, work);
        match &stack_ids {
            Some(stack_ids) if request.read.detailed(&name) => {
                if let Some((field, held)) = group_by {
                    let column = match held {
                        true => Some(reader.materialize_field(field, &positions)?),
                        false => None,
                    };
                    work.rows_visited = work.rows_visited.saturating_add(positions.len() as u64);
                    sum.groups = group_rows(column.as_deref(), &positions, &values, &buckets);
                }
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
                                let file = dictionary.frame_file(local);
                                *slot = fold.frames.intern(name, kind, file);
                            }
                            *slot
                        })
                        .collect();
                    shard.resolved.push((id, stack));
                }
                // Unresolved here too: say so once.
                None if !known => {
                    let unknown = fold.frames.intern(UNKNOWN_FRAME, "", "");
                    shard.resolved.push((id, Box::new([unknown])));
                }
                None => {}
            }
        }
    }
    Ok(Some(shard))
}

/// The rows at `positions` (in time order) summed per group: `column`
/// holds each row's values of the grouping field (`None`: the file does
/// not hold the field), `buckets` the grid's position ranges.
fn group_rows(
    column: Option<&[Vec<String>]>,
    positions: &[u32],
    values: &[i64],
    buckets: &[(u32, u32)],
) -> Groups {
    // The file's values numbered as met, so a row costs one probe of a
    // borrowed key.
    let mut index: FastMap<&str, usize> = FastMap::new();
    let mut sums: Vec<(&str, GroupSum)> = Vec::new();
    let mut groups = Groups::default();
    let mut bucket = 0;
    for (row, &position) in positions.iter().enumerate() {
        while bucket < buckets.len() && position >= buckets[bucket].1 {
            bucket += 1;
        }
        let in_bucket = (bucket < buckets.len() && position >= buckets[bucket].0).then_some(bucket);
        let value = column
            .and_then(|column| column[row].first())
            .map_or("", String::as_str);
        let sum = match index.get(value) {
            Some(&at) => &mut sums[at].1,
            None if sums.len() < GROUP_VALUES_MAX => {
                index.insert(value, sums.len());
                sums.push((value, GroupSum::default()));
                &mut sums.last_mut().expect("just pushed").1
            }
            None => {
                groups.truncated = true;
                &mut groups.untracked
            }
        };
        sum.row(values[position as usize], in_bucket, buckets.len());
    }
    groups.by_value = sums
        .into_iter()
        .map(|(value, sum)| (value.to_string(), sum))
        .collect();
    groups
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

/// The distinct frames of a fold, each `(name, kind, file)` held once.
#[derive(Default)]
struct FrameTable {
    frames: Vec<Frame>,
    /// Every name, kind and file, shared by the frames that use it.
    strings: FastMap<Arc<str>, u32>,
    index: FastMap<(u32, u32, u32), u32>,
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

    fn intern(&mut self, name: &str, kind: &str, file: &str) -> u32 {
        let (name_id, name) = self.string(name);
        let (kind_id, kind) = self.string(kind);
        let (file_id, file) = self.string(file);
        let key = (name_id, kind_id, file_id);
        if let Some(&frame) = self.index.get(&key) {
            return frame;
        }
        let frame = self.frames.len() as u32;
        if &*name == UNKNOWN_FRAME && kind.is_empty() && file.is_empty() {
            self.unknown = Some(frame);
        }
        self.frames.push(Frame { name, kind, file });
        self.index.insert(key, frame);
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
        request: &Request<'_>,
        status: QueryStatus,
    ) -> Aggregate {
        let mut out = Aggregate::empty(request.grid);
        out.status = status;
        out.groups = request.group_by.map(|_| Groups::default());
        let Some(mut read) = read else {
            return out;
        };
        if let Some(groups) = &mut out.groups {
            *groups = std::mem::take(&mut read.groups);
            // A group with no row inside the grid holds no series yet.
            let buckets = request.grid.map_or(0, |grid| grid.num_buckets);
            let sums = groups.by_value.values_mut();
            for sum in sums.chain([&mut groups.untracked]) {
                sum.timeline.resize(buckets, 0);
            }
        }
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

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn rows_group_by_their_first_value_and_bucket() {
        let column: Vec<Vec<String>> = vec![
            vec!["a".into()],
            vec![],
            vec!["b".into(), "a".into()],
            vec!["a".into()],
            vec!["".into()],
        ];
        // Positions 1, 2, 4, 6, 9 of a file; buckets [2, 5) and [5, 8).
        let positions = [1, 2, 4, 6, 9];
        let values = [0, 10, 20, 0, 30, 0, 40, 0, 0, 50];
        let groups = group_rows(Some(&column), &positions, &values, &[(2, 5), (5, 8)]);
        let sum = |total, rows, timeline: &[i64]| GroupSum {
            total,
            rows,
            timeline: timeline.to_vec(),
        };
        assert_eq!(
            groups.by_value,
            HashMap::from([
                // Its first row lies before the first bucket: in the
                // total only.
                ("a".to_string(), sum(50, 2, &[0, 40])),
                // A row without the field and a row with the empty value.
                ("".to_string(), sum(70, 2, &[20, 0])),
                // Two values: the first one's group.
                ("b".to_string(), sum(30, 1, &[30, 0])),
            ])
        );
        assert!(!groups.truncated);

        // No column (the file does not hold the field), no grid.
        let groups = group_rows(None, &positions, &values, &[]);
        assert_eq!(
            groups.by_value,
            HashMap::from([("".to_string(), sum(150, 5, &[]))])
        );
    }

    #[test]
    fn values_beyond_the_bound_are_summed_untracked() {
        // One file with more distinct values than are tracked.
        let rows = GROUP_VALUES_MAX + 5;
        let column: Vec<Vec<String>> = (0..rows).map(|i| vec![format!("v{i}")]).collect();
        let positions: Vec<u32> = (0..rows as u32).collect();
        let values = vec![1; rows];
        let groups = group_rows(Some(&column), &positions, &values, &[(0, rows as u32)]);
        assert_eq!(groups.by_value.len(), GROUP_VALUES_MAX);
        assert!(groups.truncated);
        assert_eq!(
            groups.untracked,
            GroupSum {
                total: 5,
                rows: 5,
                timeline: vec![5],
            }
        );
        // A known value past the bound still finds its group.
        let again = group_rows(
            Some(&[vec!["v0".to_string()], vec!["new".to_string()]]),
            &[0, 1],
            &[7, 9],
            &[(0, 2)],
        );
        let mut folded = groups.clone();
        folded.merge(again);
        assert_eq!(folded.by_value.len(), GROUP_VALUES_MAX);
        assert_eq!(folded.by_value["v0"].total, 8);
        assert_eq!(folded.untracked.total, 14);
        assert_eq!(folded.untracked.timeline, vec![14]);
        let total: i64 = folded.by_value.values().map(|g| g.total).sum();
        assert_eq!(total + folded.untracked.total, rows as i64 + 16);

        // Folding into an empty side keeps the other whole.
        let mut empty = Groups::default();
        empty.merge(groups.clone());
        assert_eq!(empty, groups);
    }
}
