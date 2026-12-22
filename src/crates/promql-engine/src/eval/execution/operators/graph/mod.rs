// SPDX-License-Identifier: GPL-3.0-or-later
//! Composable per-tick operators with ordinal-owned labels and no time-indexed storage.
use super::*;
pub(super) mod graph_run;
mod info;
use crate::{
    base::statistics::ValueParts,
    eval::instant_select::ResumePoint,
    eval::series::{
        Row,
        selector::{SelectorPoint, SelectorValue},
    },
    frontend::ast::VectorMatching,
    model::result::{OwnedLabels, OwnedValue},
    storage::LabelRef,
};

/// A stored row is already ordered by label name and can be compared on the provider handle.
struct ProjectedLabels<'a, S>(&'a S, LabelProjection);

impl<S: Series> crate::model::result::LabelSet for ProjectedLabels<'_, S> {
    fn label_count(&self) -> usize {
        self.0.label_count()
    }
    fn label_at(&self, index: usize) -> LabelRef<'_> {
        self.0.label(index)
    }
    fn keeps_label(&self, name: &[u8]) -> bool {
        self.1.keeps(name)
    }
}

pub(super) enum TickValue {
    // A label-producing node can change the output ID before the selector needs its seed back.
    Selected {
        source: usize,
        point: Option<ResumePoint<ValueParts>>,
    },
    Computed {
        parts: ValueParts,
        start_ms: i64,
    },
}

impl TickValue {
    pub(super) fn owned(&self) -> &OwnedValue {
        match self {
            Self::Selected { point, .. } => {
                &point.as_ref().expect("selected tick value").parts().2.value
            }
            Self::Computed { parts, .. } => &parts.value,
        }
    }

    pub(super) fn start_ms(&self) -> i64 {
        match self {
            Self::Selected { .. } => 0,
            Self::Computed { start_ms, .. } => *start_ms,
        }
    }

    pub(super) fn set_start(&mut self, time: i64) {
        if let Self::Computed { start_ms, .. } = self {
            *start_ms = time;
        } else {
            debug_assert_eq!(time, 0);
        }
    }

    pub(super) fn take_resume(&mut self) -> Option<(usize, ResumePoint<ValueParts>)> {
        match self {
            Self::Selected { source, point } => point.take().map(|point| (*source, point)),
            Self::Computed { .. } => None,
        }
    }

    pub(super) fn as_ref(&self) -> SampleValueRef<'_> {
        self.owned().as_ref()
    }
}

pub(super) struct TickSample {
    pub(super) ordinal: usize,
    pub(super) value: TickValue,
    pub(super) source_time_ms: i64,
    pub(super) drop_name: bool,
}

impl TickSample {
    pub(super) fn selected(ordinal: usize, point: ResumePoint<ValueParts>) -> Self {
        let (source_time_ms, _, _) = point.parts();
        Self {
            ordinal,
            value: TickValue::Selected {
                source: ordinal,
                point: Some(point),
            },
            source_time_ms,
            drop_name: false,
        }
    }

    pub(super) fn synthetic_float(ordinal: usize, value: f64, time_ms: i64) -> Self {
        Self {
            ordinal,
            value: TickValue::Computed {
                parts: ValueParts {
                    value: OwnedValue::Float(value),
                    float_samples: None,
                },
                start_ms: 0,
            },
            source_time_ms: time_ms,
            drop_name: false,
        }
    }

    pub(super) fn computed_value(ordinal: usize, value: ValueParts, time_ms: i64) -> Self {
        Self {
            ordinal,
            value: TickValue::Computed {
                parts: value,
                start_ms: 0,
            },
            source_time_ms: time_ms,
            drop_name: false,
        }
    }

    pub(super) fn computed(sample: crate::plan::rules::EvaluatedSample<'_>) -> Self {
        Self {
            ordinal: sample.ordinal,
            value: TickValue::Computed {
                parts: ValueParts {
                    value: sample.value,
                    float_samples: sample.float_samples,
                },
                start_ms: sample.source_start_time_ms,
            },
            source_time_ms: sample.source_time_ms,
            drop_name: sample.drop_name,
        }
    }
}

pub(super) struct TickVector {
    pub(super) time_ms: i64,
    pub(super) samples: AccountedVec<TickSample>,
}

impl TickVector {
    pub(super) fn with_capacity(time_ms: i64, capacity: usize, account: &QueryAccounting) -> Self {
        let workspace = AllocationContext::new(account, MemoryKind::Workspace);
        Self {
            time_ms,
            samples: AccountedVec::with_capacity_in(capacity, Some(&workspace)),
        }
    }

    pub(super) fn copy_checked(
        input: &Self,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Self, ExecutionError> {
        let mut output = Self::with_capacity(input.time_ms, input.samples.len(), account);
        for sample in &input.samples {
            let source = match &sample.value {
                TickValue::Selected { source, point } => {
                    let Some(point) = point else {
                        output.samples.push(TickSample {
                            ordinal: sample.ordinal,
                            value: TickValue::Selected {
                                source: *source,
                                point: None,
                            },
                            source_time_ms: sample.source_time_ms,
                            drop_name: sample.drop_name,
                        });
                        continue;
                    };
                    point.parts().2.value.as_ref()
                }
                TickValue::Computed { parts, .. } => parts.value.as_ref(),
            };
            // The copy stands for the same histogram that Go shares between the two vectors, so it
            // keeps every field, also those that Go's own `Copy` drops for custom buckets.
            let value =
                OwnedValue::from_sample_checked(source, control, account, MemoryKind::Workspace)?;
            output.samples.push(TickSample {
                ordinal: sample.ordinal,
                value: TickValue::Computed {
                    parts: ValueParts::new(value, account),
                    start_ms: sample.value.start_ms(),
                },
                source_time_ms: sample.source_time_ms,
                drop_name: sample.drop_name,
            });
        }
        Ok(output)
    }

    pub(super) fn set_request_time(&mut self, time_ms: i64) {
        self.time_ms = time_ms;
    }

    pub(super) fn set_computed_time(&mut self, time_ms: i64) {
        self.time_ms = time_ms;
        for sample in &mut self.samples {
            sample.source_time_ms = time_ms;
        }
    }
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum NamePolicy {
    Keep,
    Drop,
    PerSeries,
    LastProductive,
}

impl NamePolicy {
    fn choice(self, other: Self) -> Self {
        if self == other {
            self
        } else if self == Self::LastProductive || other == Self::LastProductive {
            Self::LastProductive
        } else {
            Self::PerSeries
        }
    }

    fn grouped(self) -> Self {
        match self {
            Self::PerSeries => Self::LastProductive,
            value => value,
        }
    }
}

// A grouped matrix takes its mark from its last emitted tick. A parent can filter
// that tick out. Retain only the mark, and, for a changing child, its contributors.
struct GroupMarks {
    flags: AccountedVec<u8>,
    members: AccountedVec<u8>,
}

impl GroupMarks {
    const DROP: u8 = 1;
    const EMITTED: u8 = 2;
    const SEEN: u8 = 4;

    fn new(account: &QueryAccounting) -> Self {
        Self {
            flags: AccountedVec::new(account, MemoryKind::Workspace),
            members: AccountedVec::new(account, MemoryKind::Workspace),
        }
    }

    fn observe<'a>(
        &mut self,
        output: &TickVector,
        input: impl Iterator<Item = &'a TickSample>,
        reactive: bool,
        floats_first: bool,
        group_of: impl Fn(usize) -> usize,
        control: &Control,
    ) -> Result<(), Interrupted> {
        for flags in &mut self.flags {
            control.check()?;
            *flags &= Self::DROP;
        }
        for row in &output.samples {
            control.check()?;
            if self.flags.len() <= row.ordinal {
                self.flags.resize(row.ordinal + 1, 0);
            }
            self.flags[row.ordinal] = Self::EMITTED | u8::from(row.drop_name);
        }
        if !reactive || output.samples.is_empty() {
            return Ok(());
        }
        for (ordinal, member) in self.members.iter_mut().enumerate() {
            control.check()?;
            if *member != 0 && self.flags[group_of(ordinal)] & Self::EMITTED != 0 {
                *member = 0;
            }
        }
        for row in input {
            control.check()?;
            let Some(flags) = self.flags.get_mut(group_of(row.ordinal)) else {
                continue;
            };
            if *flags & Self::EMITTED == 0 {
                continue;
            }
            if floats_first
                && *flags & Self::SEEN == 0
                && !matches!(row.value.as_ref(), SampleValueRef::Float(_))
            {
                continue;
            }
            *flags |= Self::SEEN;
            if self.members.len() <= row.ordinal {
                self.members.resize(row.ordinal + 1, 0);
            }
            self.members[row.ordinal] = 1 + u8::from(row.drop_name);
        }
        Ok(())
    }

    fn finish(
        &mut self,
        group_of: impl Fn(usize) -> usize,
        child: impl Fn(usize, bool) -> bool,
        control: &Control,
    ) -> Result<(), Interrupted> {
        if !self.members.is_empty() {
            self.flags.fill(0);
            for (ordinal, member) in self.members.iter().copied().enumerate() {
                control.check()?;
                if member != 0 && child(ordinal, member == 2) {
                    self.flags[group_of(ordinal)] = Self::DROP;
                }
            }
        }
        Ok(())
    }

    fn dropped(&self, ordinal: usize) -> bool {
        self.flags.get(ordinal).is_some_and(|f| f & Self::DROP != 0)
    }
}

type GroupMarkSlot = Option<AccountedBox<GroupMarks>>;

/// Ordinals enter a rangeEval matrix on their first productive tick.
struct FirstSeen {
    count: usize,
    ranks: AccountedVec<usize>,
}

impl FirstSeen {
    /// `first`: the first of the ordinals that are one row with `ordinal`. They share its rank.
    fn rank(&mut self, ordinal: usize, first: usize) -> usize {
        let shared = (first != ordinal).then(|| self.rank(first, first));
        if self.ranks.is_empty() {
            if shared.is_none() && ordinal < self.count {
                return ordinal;
            }
            if shared.is_none() && ordinal == self.count {
                self.count += 1;
                return ordinal;
            }
            // Dense provider order needs no per-series allocation.
            for index in 0..self.count {
                self.ranks.push(index);
            }
        }
        if ordinal >= self.ranks.len() {
            self.ranks.resize(ordinal + 1, usize::MAX);
        }
        if self.ranks[ordinal] == usize::MAX {
            self.ranks[ordinal] = shared.unwrap_or(self.count);
            self.count += usize::from(shared.is_none());
        }
        self.ranks[ordinal]
    }

    fn arrange(
        &mut self,
        row: &mut TickVector,
        first: impl Fn(usize) -> usize,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), Interrupted> {
        let mut previous = None;
        let mut sorted = true;
        for sample in &row.samples {
            control.check()?;
            let rank = self.rank(sample.ordinal, first(sample.ordinal));
            sorted &= previous.is_none_or(|last| last <= rank);
            previous = Some(rank);
        }
        if !sorted {
            crate::support::heap_sort::sort(&mut row.samples, control, account, |a, b| {
                if self.ranks.is_empty() {
                    a.ordinal.cmp(&b.ordinal)
                } else {
                    let rank = |sample: &TickSample| (self.ranks[sample.ordinal], sample.ordinal);
                    rank(a).cmp(&rank(b))
                }
            })?;
        }
        Ok(())
    }
}

/// The least place in the input matrix of a member that has reached each group so far.
pub(super) struct FirstMembers {
    places: Option<AccountedVec<usize>>,
    /// The group of each member that has had a point (`usize::MAX`: none yet), kept only where a
    /// member's place can still fall: the member is a group itself, or a row of a subquery.
    members: Option<AccountedVec<usize>>,
}

impl FirstMembers {
    fn new(nodes: &[Node<'_>], node: &Node<'_>, account: &QueryAccounting) -> Self {
        let tracked =
            matches!(&node.order, MatrixOrder::Groups(order) if *order != GroupOrder::Descriptors);
        let moving = tracked
            && matches!(
                nodes[Graph::order_source(nodes, node.children[0])].order,
                MatrixOrder::Groups(_) | MatrixOrder::Subquery
            );
        let list = || AccountedVec::new(account, MemoryKind::Workspace);
        Self {
            places: tracked.then(list),
            members: moving.then(list),
        }
    }

    pub(super) fn take(&mut self) -> Self {
        Self {
            places: self.places.take(),
            members: self.members.take(),
        }
    }

    /// `member` has a point; `key` gives its place.
    pub(super) fn reach(&mut self, group: usize, member: usize, key: impl FnOnce() -> usize) {
        if let Some(places) = &mut self.places {
            if places.len() <= group {
                places.resize(group + 1, usize::MAX);
            }
            places[group] = places[group].min(key());
        }
        if let Some(members) = &mut self.members {
            if members.len() <= member {
                members.resize(member + 1, usize::MAX);
            }
            members[member] = group;
        }
    }

    /// After the input of a step: a member's place can fall at a step where it has no point.
    pub(super) fn settle(
        &mut self,
        key: impl Fn(usize) -> usize,
        control: &Control,
    ) -> Result<(), Interrupted> {
        if let (Some(places), Some(members)) = (&mut self.places, &self.members) {
            for (member, &group) in members.iter().enumerate() {
                control.check()?;
                if group != usize::MAX {
                    places[group] = places[group].min(key(member));
                }
            }
        }
        Ok(())
    }

    fn key(&self, group: usize) -> usize {
        self.places
            .as_ref()
            .and_then(|first| first.get(group).copied())
            .unwrap_or(group)
    }
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum GroupOrder {
    /// The input's ordinals follow storage, and so do the descriptors.
    Descriptors,
    /// A subquery reads the place of each group's first member.
    Tracked,
    /// The input's ordinals follow the first points of a subquery's rows. The node's own vector
    /// is sorted by the first members.
    Sorted,
}

/// Where the rows of a node stand in the matrix that Go builds for its whole grid.
enum MatrixOrder {
    /// As the node emits them: its grid has one step, or nothing reads the order.
    Emitted,
    /// `rangeEval` and `aggregationK` collect rows in a map: first seen, first placed.
    FirstSeen(AccountedBox<std::cell::RefCell<FirstSeen>>),
    /// A rewrite in place keeps the rows of its input.
    Input,
    /// A selector and a range function walk the stored series. The ordinals follow them.
    Storage,
    /// A range function walks the rows of its subquery.
    Subquery,
    /// `rangeEvalAgg` numbers groups by their first member in the input matrix.
    Groups(GroupOrder),
}

struct Node<'q> {
    ast: NodeId,
    children: AccountedVec<usize>,
    metadata: Option<usize>,
    operation: Operation,
    name_policy: NamePolicy,
    order: MatrixOrder,
    projection: LabelProjection,
    fixed: bool,
    prepare_label: bool,
    label_operation: Option<AccountedBox<crate::functions::label_functions::LabelOperation<'q>>>,
    histogram: Option<HistogramSpec<'q>>,
    rule: Option<parameter_aggregates::Spec>,
    dynamic: bool,
    evaluation_time_ms: Option<i64>,
    // One tick can hold several rows of one label set. Go leaves them to its final cleanup when an
    // evaluator with one step made them.
    copies: bool,
}

pub(super) enum MapOperator {
    Value(Map),
    Sort(crate::functions::aggregate::vector_sort::Order),
    ToScalar,
    ToVector,
    HistogramCall(crate::histogram::call::Function),
    Info,
    Absence(NodeId),
}

impl MapOperator {
    pub(super) fn requires_vector_input(&self) -> bool {
        !matches!(self, Self::Value(_))
    }

    pub(super) fn parse(
        ast: NodeId,
        query: &CompiledQuery,
        prepared: &Prepared<'_>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Option<(Option<Self>, NodeId)>, ExecutionError> {
        if let Expr::Call {
            function: Some(function),
            arguments,
        } = &query.expression.arena[ast].expression
        {
            let operator = match function.name {
                "absent" => {
                    let (root, child) =
                        SeriesRoot::from_expression(query, prepared, ast, control, account)?;
                    return Ok(Some((root.absence().map(Self::Absence), child)));
                }
                "info" => Some(Self::Info),
                "scalar" => Some(Self::ToScalar),
                "vector" => Some(Self::ToVector),
                _ => crate::functions::aggregate::vector_sort::Order::prepare(
                    &query.expression,
                    prepared,
                    ast,
                    control,
                    account,
                )?
                .map(Self::Sort),
            };
            if let Some(operator) = operator {
                let child =
                    query
                        .expression
                        .arena
                        .unparenthesized(arguments[0], control, account)?;
                return Ok(Some((Some(operator), child)));
            }
            if let Some(histogram) = crate::histogram::call::Function::parse(function.name) {
                let child = query.expression.arena.unparenthesized(
                    arguments[histogram.vector_argument()],
                    control,
                    account,
                )?;
                return Ok(Some((Some(Self::HistogramCall(histogram)), child)));
            }
        }
        let mut owner = AccountedVec::new(account, MemoryKind::Workspace);
        let Some(child) = maps::map_child(query, prepared, ast, &mut owner, control, account)?
        else {
            return Ok(None);
        };
        let child = query
            .expression
            .arena
            .unparenthesized(child, control, account)?;
        Ok(Some((owner.first().copied().map(Self::Value), child)))
    }
}

fn child_nodes(indices: &[usize], account: &QueryAccounting) -> AccountedVec<usize> {
    let mut children = AccountedVec::new(account, MemoryKind::Workspace);
    children.extend_from_slice(indices);
    children
}

pub(super) struct SelectionLabels<'q> {
    pub(super) maps: AccountedVec<Map>,
    child: LabelProjection,
    nodes: AccountedVec<NodeId>,
    calls: AccountedVec<AccountedBox<crate::functions::label_functions::LabelOperation<'q>>>,
    delayed: bool,
    root_cleanup: bool,
    selector_clock: Option<SelectorLabelClock>,
    encoding_failures: Option<AccountedBox<AccountedVec<(usize, usize)>>>,
    pub(super) root: SeriesRoot,
}

struct SelectorLabelClock {
    fixed: bool,
    request_maps: usize,
    productive_collisions: bool,
    merge_output: bool,
}

impl<'q> SelectionLabels<'q> {
    fn depth(&self, ast: NodeId) -> Option<usize> {
        self.nodes.iter().position(|node| *node == ast)
    }

    fn preflight<Q: QueryProvider>(
        &mut self,
        prepared: &Prepared<'_>,
        catalog: &Catalog<'_, Q>,
        selector: NodeId,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        if !self.calls.is_empty() {
            let context = AllocationContext::new(account, MemoryKind::Workspace);
            let mut failed = None;
            let collision =
                catalog.with_roster(selector, |roster| -> Result<bool, ExecutionError> {
                    let mut hashes = AccountedVec::new(account, MemoryKind::Workspace);
                    for (ordinal, member) in roster.iter().enumerate() {
                        let mut label_depth = 0;
                        let mut check = 0;
                        let result = labels::rewrite_prepared(
                            &self.maps,
                            &self.calls,
                            self.child,
                            self.delayed,
                            self.root_cleanup,
                            &member.value,
                            |depth| label_depth = depth,
                            control,
                            account,
                            |row| {
                                if roster.len() > 1 {
                                    if hashes.len() == check {
                                        hashes.push(AccountedVec::with_capacity_in(
                                            roster.len(),
                                            Some(&context),
                                        ));
                                    }
                                    hashes[check].push(crate::model::label_hash::full(
                                        row, control, account,
                                    )?);
                                    check += 1;
                                }
                                Ok(())
                            },
                        );
                        match result {
                            Err(error) if crate::model::label_encoding::is_too_long(&error) => {
                                let rows = failed.get_or_insert_with(|| {
                                    AccountedBox::new(
                                        AccountedVec::new_in(Some(&context)),
                                        &context,
                                    )
                                });
                                rows.push((ordinal, label_depth));
                            }
                            other => {
                                other?;
                            }
                        }
                    }
                    for keys in hashes {
                        if !MergeGuard::new(keys, control, account)?.is_empty() {
                            return Ok(true);
                        }
                    }
                    Ok(false)
                })?;
            self.encoding_failures = failed;
            if let Some(clock) = &mut self.selector_clock {
                clock.productive_collisions = collision;
                clock.merge_output = collision && self.root.absence().is_none();
            }
            return Ok(());
        }
        let Some(clock) = &self.selector_clock else {
            return Ok(());
        };
        if self.maps.is_empty() {
            return Ok(());
        }
        let header = prepared.evaluator_header();
        let check_raw = (!clock.fixed || clock.request_maps != 0)
            && self.delayed
            && header.start_ms != header.end_ms;
        let projection = map_labels(&self.maps, LabelProjection::All, self.delayed);
        let keys = projection_collisions(
            &self.maps,
            LabelProjection::All,
            check_raw.then_some(LabelProjection::All),
            projection,
            self.delayed,
            |projection| {
                if !projected_keys_collide(catalog, selector, projection, control, account)? {
                    return Ok(false);
                }
                catalog.with_roster(selector, |roster| {
                    let labels =
                        |i: usize| projected_labels(&roster[i].value, projection, control, account);
                    let classes = CollisionState::new_with_growth(
                        roster.len(),
                        false,
                        |_| true,
                        |i| {
                            projected_hash(&roster[i].value, projection, control, account)
                                .map_err(Into::into)
                        },
                        |a, b| Ok(labels(a)?.1[..] == labels(b)?.1[..]),
                        control,
                        account,
                    )?;
                    Ok(classes.has_collisions())
                })
            },
        )?;
        let clock = self.selector_clock.as_mut().expect("direct selector");
        // Projected keys can coincide even when every member is filtered out.
        // Each map checks its surviving rows at the depth where the labels change.
        clock.productive_collisions = keys.intermediate || keys.output || keys.input;
        clock.merge_output = keys.output && self.root.absence().is_none();
        Ok(())
    }

    fn calls_from(
        &self,
        depth: usize,
    ) -> &[AccountedBox<crate::functions::label_functions::LabelOperation<'q>>] {
        let skip = self.maps[..depth]
            .iter()
            .filter(|map| matches!(map, Map::Labels(_)))
            .count();
        &self.calls[skip..]
    }

    fn rewrite(
        &self,
        depth: usize,
        finalize: bool,
        series: &impl Series,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(OwnedLabels, bool), ExecutionError> {
        labels::rewrite_prepared(
            &self.maps[depth..],
            self.calls_from(depth),
            self.child,
            self.delayed,
            finalize && depth == 0 && self.root_cleanup,
            series,
            |_| {},
            control,
            account,
            |_| Ok(()),
        )
        .map_err(Into::into)
    }
}

pub(super) struct SubquerySpec {
    pub(super) child: usize,
    pub(super) inner: Grid,
    pub(super) ring_capacity: Option<usize>,
    pub(super) forward_window: Option<subquery::ForwardWindow>,
    pub(super) outer_width_ms: i64,
    pub(super) clock: subquery::Clock,
    pub(super) windows: Option<subquery::OuterWindows>,
    pub(super) bare: bool,
}

pub(super) struct SelectorSpec {
    pub(super) plan: Plan,
    pub(super) direct: Option<DirectSpec>,
}

pub(super) struct DirectSpec {
    pub(super) schedule: crate::eval::series::selector::SelectorSchedule,
    pub(super) offset_ms: i64,
    pub(super) kind: DirectKind,
}

#[derive(Clone, Copy)]
pub(super) enum DirectKind {
    Values,
    Clock,
}

impl SelectorSpec {
    fn raw(plan: Plan, source_clock: bool) -> Self {
        // A direct timestamp consumes one lookup per member even below an aggregate.
        let direct = source_clock.then(|| {
            let ticks = plan.source_ticks();
            DirectSpec {
                schedule: crate::eval::series::selector::SelectorSchedule {
                    start_ms: ticks.start_ms,
                    end_ms: ticks.end_ms,
                    step_ms: plan.schedule.step_ms,
                    lookback_ms: plan.schedule.width,
                },
                offset_ms: -plan.source_shift_ms(),
                kind: DirectKind::Clock,
            }
        });
        Self { plan, direct }
    }
}

pub(super) struct WindowSpec {
    pub(super) plan: Plan,
    pub(super) smooth: Option<SmoothSpec>,
    pub(super) computed: bool,
    pub(super) operands: RangeOperands,
    pub(super) initial_matrix: Option<crate::eval::series::MatrixInterval>,
}

pub(super) struct StoredSpec {
    pub(super) plan: Plan,
    pub(super) window: StoredWindow,
    pub(super) operands: RangeOperands,
}

pub(super) struct SmoothSpec {
    pub(super) schedule: crate::eval::series::selector::SelectorSchedule,
    pub(super) offset_ms: i64,
    pub(super) lookback_ns: i64,
    pub(super) moving: Option<(MovingScan, crate::eval::series::MatrixInterval)>,
}

impl SmoothSpec {
    /// A smoothed instant selector over `schedule`, or `None` where a bound does not fit the clock.
    /// `moving` tells whether several steps share one read of each series.
    pub(super) fn new(
        schedule: crate::eval::series::selector::SelectorSchedule,
        offset_ms: i64,
        lookback_ns: i64,
        moving: bool,
        statistics_only: bool,
    ) -> Option<Self> {
        let lookback = schedule.lookback_ms;
        lookback_ns.checked_mul(2)?;
        let lower_ms = schedule.start_ms.checked_sub(lookback)?;
        let last = schedule.end_ms.checked_add(lookback)?;
        let moving = if moving {
            let width = lookback.checked_mul(2)?;
            let span = schedule.end_ms - schedule.start_ms;
            last.checked_add(schedule.step_ms)?;
            span.checked_add(width)?;
            let first = schedule.start_ms + lookback;
            Some((
                MovingScan {
                    ticks: TimeBounds {
                        start_ms: first,
                        end_ms: last,
                    },
                    schedule: WindowSchedule {
                        step_ms: schedule.step_ms,
                        width,
                        range_ns: lookback_ns,
                        max_windows: usize::try_from((width.max(1) - 1) / schedule.step_ms + 1)
                            .ok()?,
                    },
                    statistics_only,
                },
                crate::eval::series::MatrixInterval {
                    lower_ms,
                    end_ms: first,
                    seek_ms: lower_ms.checked_sub(span)?,
                },
            ))
        } else {
            None
        };
        Some(Self {
            schedule,
            offset_ms,
            lookback_ns,
            moving,
        })
    }

    /// Makes `plan` read the leaf's windows instead of plain lookups.
    pub(super) fn bind(&self, plan: &mut Plan) {
        plan.operator = Operator::Window(WindowOperator::SmoothedSelector);
        if let Some((scan, _)) = self.moving {
            plan.schedule = scan.schedule;
            plan.first = scan.ticks.start_ms;
            plan.last = scan.ticks.end_ms;
        }
    }
}

impl WindowSpec {
    fn member_operator(&self) -> WindowOperator {
        match self.plan.operator {
            Operator::Window(operator) => operator,
            Operator::Numeric(_) => WindowOperator::Present,
            _ => unreachable!("graph window leaf"),
        }
    }

    fn window(
        plan: Plan,
        query: &CompiledQuery,
        prepared: &Prepared<'_>,
        account: &QueryAccounting,
    ) -> Self {
        let initial_matrix = if plan.schedule.width == 0 {
            let tick = plan.source_ticks().start_ms;
            Some(crate::eval::series::MatrixInterval::new(tick, tick))
        } else if plan.aggregate.is_none() {
            match plan.operator {
                Operator::Window(WindowOperator::Rolling(RollingOperator::Extended {
                    smoothed,
                    ..
                })) => {
                    let tick = plan.schedule.extended_window(plan.first, smoothed).end_ms;
                    let matrix = stored_window::matrix_interval(
                        tick,
                        plan.schedule.range_ns,
                        prepared.lookback_ns(query.options.lookback_ms),
                        smoothed,
                    )
                    .expect("prepared extended matrix");
                    Some(matrix)
                }
                Operator::Window(window)
                    if plan.statistics_only
                        || matches!(window, WindowOperator::Transitions { anchored: true, .. }) =>
                {
                    Some(crate::eval::series::MatrixInterval::new(
                        plan.first - plan.schedule.width,
                        plan.first,
                    ))
                }
                _ => None,
            }
        } else {
            None
        };
        Self {
            plan,
            smooth: None,
            computed: false,
            operands: AccountedVec::new(account, MemoryKind::Workspace),
            initial_matrix,
        }
    }
}

pub(super) struct BinarySpec {
    ast: NodeId,
    left: usize,
    right: usize,
    operator: TokenKind,
    matching: VectorMatching,
    return_bool: bool,
}

impl BinarySpec {
    pub(super) fn new(
        ast: NodeId,
        left: usize,
        right: usize,
        operator: TokenKind,
        matching: VectorMatching,
        return_bool: bool,
    ) -> Self {
        Self {
            ast,
            left,
            right,
            operator,
            matching,
            return_bool,
        }
    }
}

enum Operation {
    Selector(SelectorSpec),
    Window(WindowSpec),
    Stored(StoredSpec),
    Aggregate,
    Rule,
    Map(MapOperator),
    Info,
    Binary,
    Subquery,
    Absence(NodeId),
    Scalar(scalar::OperandPlan),
    ToScalar,
    ToVector,
    /// The operand of a clock without a step. It is never evaluated.
    Empty,
}

impl Operation {
    // Go evaluates scalar arguments in AST order, except that it materializes a
    // subquery matrix before evaluating the parameters of its range function.
    fn parameters_first(&self) -> bool {
        match self {
            Self::Rule | Self::Stored(_) => true,
            // A parenthesized matrix is no matrix argument to Go: every argument is
            // evaluated in source order (engine.go 2184-2235). Only quantile_over_time
            // has its matrix last.
            Self::Window(spec) if matches!(spec.plan.matrix_call, MatrixCall::Generic(_)) => {
                spec.plan.matrix_call
                    == MatrixCall::Generic(RangeFunction::Numeric(NumericRangeFunction::Quantile))
            }
            Self::Window(spec) => !spec.computed,
            Self::Map(MapOperator::Value(Map::Scalar { scalar_left, .. })) => *scalar_left,
            Self::Map(MapOperator::HistogramCall(function)) => function.vector_argument() != 0,
            Self::Map(MapOperator::Value(Map::Histogram { .. })) => true,
            _ => false,
        }
    }

    fn storage_input(&self) -> Option<&Plan> {
        match self {
            Self::Selector(spec) => Some(&spec.plan),
            Self::Window(spec) if !spec.computed => Some(&spec.plan),
            Self::Stored(spec) => Some(&spec.plan),
            _ => None,
        }
    }

    /// Whether the leaf's series can enter the parent's groups without a complete vector first.
    fn has_members(&self) -> bool {
        match self {
            Self::Selector(_) => true,
            Self::Window(spec) => !spec.computed && spec.smooth.is_none(),
            _ => false,
        }
    }
}

pub(super) enum GraphInput {
    Storage,
    Number(scalar::OperandPlan),
    /// The operation, whether both operand chains have fixed leaves, and whether both operand
    /// roots repeat (the binary state then keeps its output).
    Binary(BinarySpec, bool, bool),
    Subquery(SubquerySpec),
    Empty,
}

pub(in crate::eval::execution) struct Graph<'q> {
    subtree_start: usize,
    nodes: AccountedVec<Node<'q>>,
    root: usize,
    map_grid: Grid,
    fixed: bool,
    root_plan: Plan,
    binary: Option<AccountedBox<BinarySpec>>,
    subquery: Option<AccountedBox<SubquerySpec>>,
    arguments: Option<AccountedBox<AccountedVec<ArgumentGraph>>>,
    selection_labels: Option<SelectionLabels<'q>>,
}

struct ArgumentGraph {
    owner: usize,
    node: NodeId,
    before_input: bool,
    evaluation_time: Option<i64>,
    graph: usize,
}

enum RuntimeState<'d, 'r, 'q, Q>
where
    Q: QueryProvider + 'q,
    crate::plan::catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    Selector(group::SelectorState<'r, 'q, Q>),
    AggregateSelector(group::SelectorState<'r, 'q, Q, group::FoldSeed>),
    Direct(group::DirectState<'r, 'q, Q>),
    Clock(group::ClockState<'r, 'q, Q>),
    Smooth(group::SmoothState<'r, 'q, Q>),
    Window(group::WindowState<'r, 'q, Q>),
    Stored(stored_window::StoredState<'r, 'q, Q>),
    Aggregate(group::AggregateState<'d, 'r>),
    ComputedAggregate(group::ComputedAggregateState),
    Rule(parameter_aggregates::State),
    Map(MapState),
    Info(info::State<<crate::plan::catalog::SelectedSeries<'q, Q> as Series>::Vector<'r>>),
    Binary(graph_run::BinaryState),
    Subquery(subquery::SubqueryState),
    ComputedWindow(subquery::ComputedWindowState),
    Absence(AbsenceState),
    Scalar(scalar::OperandPlan),
    Conversion(ConversionState),
    Histogram(HistogramState),
    Empty,
}

#[derive(Clone, Copy)]
pub(super) enum Produced {
    Blocked,
    Vector(usize),
    Scalar(f64),
}

impl<Q> RuntimeState<'_, '_, '_, Q>
where
    Q: QueryProvider,
{
    fn group_of(&self, ordinal: usize) -> usize {
        match self {
            Self::Aggregate(state) => state.group_of(ordinal),
            Self::ComputedAggregate(state) => state.group_of(ordinal),
            Self::Rule(state) => state.quantile_group(ordinal),
            _ => unreachable!("aggregate group binding"),
        }
    }

    /// The first ordinal that is one row with `ordinal` because their labels are equal here.
    fn first_equal(&self, ordinal: usize) -> usize {
        let classes = match self {
            Self::Map(state) => state.labels.as_ref().and_then(MapLabels::collision_classes),
            Self::Window(state) => state
                .label_checks
                .as_ref()
                .map(group::LabelChecks::output_classes),
            Self::Stored(state) => state
                .label_checks
                .as_ref()
                .map(group::LabelChecks::output_classes),
            Self::Histogram(state) => return state.cache.borrow().first_equal(ordinal),
            _ => None,
        };
        classes.map_or(ordinal, |classes| classes.first_of(ordinal))
    }

    /// The classes of the rows that a map joins because their labels are equal here. Equal rows of
    /// a window or of a stored input are an error instead.
    fn joined_rows(&mut self) -> Option<&mut CollisionState> {
        match self {
            Self::Map(state) => state
                .collisions()
                .filter(|classes| classes.has_collisions()),
            _ => None,
        }
    }

    /// The member that gives the row of `ordinal` its place.
    fn place_of(&self, ordinal: usize) -> usize {
        match self {
            Self::Map(state) => state
                .labels
                .as_ref()
                .and_then(MapLabels::collision_classes)
                .map_or(ordinal, |classes| classes.place_of(ordinal)),
            _ => ordinal,
        }
    }

    fn has_deferred_collisions(&self) -> bool {
        match self {
            Self::Stored(state) => state.has_deferred_collisions(),
            _ => false,
        }
    }

    fn sync_resources(&mut self) {
        match self {
            Self::Selector(state) => state.sync_resources(),
            Self::AggregateSelector(state) => state.sync_resources(),
            Self::Direct(state) => state.sync_resources(),
            Self::Clock(state) => state.sync_resources(),
            Self::Smooth(state) => state.sync_resources(),
            Self::Window(state) => state.sync_resources(),
            Self::Stored(state) => state.sync_resources(),
            Self::Info(state) => state.sync_resources(),

            Self::Subquery(state) => state.sync_resources(),
            _ => {}
        }
    }

    fn output(&self) -> &TickVector {
        match self {
            Self::Selector(state) => state.output.as_ref().expect("selector output"),
            Self::Direct(state) => state.output(),
            Self::Clock(state) => state.output(),
            Self::Smooth(state) => state.output(),
            Self::Window(state) => state.output.as_ref().expect("window output"),
            Self::Stored(state) => state.output.as_ref().expect("stored output"),
            Self::Aggregate(state) => state.output.as_ref().expect("aggregate output"),
            Self::ComputedAggregate(state) => {
                state.output.as_ref().expect("computed aggregate output")
            }
            Self::Rule(state) => state.output.as_ref().expect("rule output"),
            Self::Absence(state) => state.output.as_ref().expect("absence output"),
            Self::Conversion(state) => state.output.as_ref().expect("conversion output"),
            Self::Histogram(state) => state.output.as_ref().expect("histogram output"),
            Self::Map(state) => state.output.as_ref().expect("map output"),
            Self::Info(state) => state.output.as_ref().expect("info output"),
            Self::Binary(state) => state.output(),
            Self::Subquery(state) => state.output(),
            Self::ComputedWindow(state) => state.output(),
            Self::AggregateSelector(_) | Self::Scalar(_) | Self::Empty => {
                unreachable!("node has no separate vector output")
            }
        }
    }

    fn output_mut(&mut self) -> &mut TickVector {
        match self {
            Self::Selector(state) => state.output.as_mut().expect("selector output"),
            Self::Direct(state) => state.output_mut(),
            Self::Clock(state) => state.output_mut(),
            Self::Smooth(state) => state.output_mut(),
            Self::Window(state) => state.output.as_mut().expect("window output"),
            Self::Stored(state) => state.output.as_mut().expect("stored output"),
            Self::Aggregate(state) => state.output.as_mut().expect("aggregate output"),
            Self::ComputedAggregate(state) => {
                state.output.as_mut().expect("computed aggregate output")
            }
            Self::Rule(state) => state.output.as_mut().expect("rule output"),
            Self::Absence(state) => state.output.as_mut().expect("absence output"),
            Self::Conversion(state) => state.output.as_mut().expect("conversion output"),
            Self::Histogram(state) => state.output.as_mut().expect("histogram output"),
            Self::Map(state) => state.output.as_mut().expect("map output"),
            Self::Info(state) => state.output.as_mut().expect("info output"),
            Self::Binary(state) => state.output_mut(),
            Self::Subquery(state) => state.output_mut(),
            Self::ComputedWindow(state) => state.output_mut(),
            Self::AggregateSelector(_) | Self::Scalar(_) | Self::Empty => {
                unreachable!("node has no separate vector output")
            }
        }
    }

    fn resume(
        &mut self,
        ordinal: usize,
        point: ResumePoint<ValueParts>,
    ) -> Result<(), ExecutionError> {
        match self {
            Self::Selector(selector) => {
                selector.resume_mapped(ordinal, point);
                Ok(())
            }
            Self::Direct(selector) => selector.resume_mapped(ordinal, point),
            _ => Err(ExecutionError::Internal),
        }
    }

    fn take_output(&mut self) -> TickVector {
        match self {
            Self::Selector(state) => state.output.take().expect("produced selector vector"),
            Self::Direct(state) => state.take_output(),
            Self::Clock(state) => state.take_output(),
            Self::Smooth(state) => state.take_output(),
            Self::Window(state) => state.output.take().expect("produced window vector"),
            Self::Stored(state) => state.output.take().expect("produced stored vector"),
            Self::Aggregate(state) => state.output.take().expect("produced aggregate vector"),
            Self::ComputedAggregate(state) => state
                .output
                .take()
                .expect("produced computed aggregate vector"),
            Self::Rule(state) => state.output.take().expect("produced rule vector"),
            Self::Map(state) => state.output.take().expect("produced map vector"),
            Self::Info(state) => state.output.take().expect("produced info vector"),
            Self::Binary(state) => state.take_output(),
            Self::Subquery(state) => state.take_output(),
            Self::ComputedWindow(state) => state.take_output(),
            Self::Absence(state) => state.output.take().expect("produced absence vector"),
            Self::AggregateSelector(_) | Self::Scalar(_) | Self::Empty => {
                unreachable!("node has no separate vector output")
            }
            Self::Conversion(state) => state.output.take().expect("produced conversion vector"),
            Self::Histogram(state) => state.output.take().expect("produced histogram vector"),
        }
    }

    fn restore_output(&mut self, output: TickVector) {
        match self {
            Self::Selector(state) => state.output = Some(output),
            Self::Direct(state) => state.restore_output(output),
            Self::Clock(state) => state.restore_output(output),
            Self::Smooth(state) => state.restore_output(output),
            Self::Window(state) => state.output = Some(output),
            Self::Stored(state) => state.output = Some(output),
            Self::Aggregate(state) => state.output = Some(output),
            Self::ComputedAggregate(state) => state.output = Some(output),
            Self::Rule(state) => state.output = Some(output),
            Self::Map(state) => state.output = Some(output),
            Self::Info(state) => state.output = Some(output),
            Self::Binary(state) => state.restore_output(output),
            Self::Subquery(state) => state.restore_output(output),
            Self::ComputedWindow(state) => state.restore_output(output),
            Self::Absence(state) => state.output = Some(output),
            Self::AggregateSelector(_) | Self::Scalar(_) | Self::Empty => {
                unreachable!("node has no separate vector output")
            }
            Self::Conversion(state) => state.output = Some(output),
            Self::Histogram(state) => state.output = Some(output),
        }
    }
}

struct CollisionGrowth {
    hashes: AccountedVec<u64>,
    positions: crate::support::position_index::PositionIndex,
}

pub(super) struct CollisionState {
    by_ordinal: AccountedVec<usize>,
    /// The first ordinal of each class.
    first: AccountedVec<usize>,
    /// Of the members of each class that have had a point, the first in the order of the rows
    /// (`usize::MAX`: none yet). Kept only where a map in place joins rows.
    reached: AccountedVec<usize>,
    stamps: AccountedVec<u64>,
    generation: u64,
    growth: Option<AccountedBox<CollisionGrowth>>,
}

impl CollisionState {
    pub(super) fn empty(account: &QueryAccounting) -> Self {
        Self {
            by_ordinal: AccountedVec::new(account, MemoryKind::Workspace),
            first: AccountedVec::new(account, MemoryKind::Workspace),
            reached: AccountedVec::new(account, MemoryKind::Workspace),
            stamps: AccountedVec::new(account, MemoryKind::Workspace),
            generation: 0,
            growth: None,
        }
    }

    pub(super) fn new(
        count: usize,
        hash: impl FnMut(usize) -> Result<u64, ExecutionError>,
        mut same: impl FnMut(usize, usize) -> Result<bool, Interrupted>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Self, ExecutionError> {
        Self::new_with_growth(
            count,
            false,
            |_| true,
            hash,
            |a, b| same(a, b).map_err(Into::into),
            control,
            account,
        )
    }

    fn new_with_growth(
        count: usize,
        appendable: bool,
        available: impl Fn(usize) -> bool,
        mut hash: impl FnMut(usize) -> Result<u64, ExecutionError>,
        mut same: impl FnMut(usize, usize) -> Result<bool, ExecutionError>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Self, ExecutionError> {
        let workspace = AllocationContext::new(account, MemoryKind::Workspace);
        let mut hashes = AccountedVec::with_capacity_in(count, Some(&workspace));
        for ordinal in 0..count {
            hashes.push(if available(ordinal) {
                hash(ordinal)?
            } else {
                0
            });
        }
        let mut by_ordinal = AccountedVec::new(account, MemoryKind::Workspace);
        if appendable {
            by_ordinal.resize(count, usize::MAX);
        }
        let mut positions = crate::support::position_index::PositionIndex::new(account);
        let mut first = AccountedVec::new(account, MemoryKind::Workspace);
        for ordinal in 0..count {
            if !available(ordinal) {
                continue;
            }
            let hash = hashes[ordinal];
            if let Some(prior) = positions.try_find(
                hash,
                |prior| {
                    if hashes[prior] == hash {
                        same(ordinal, prior)
                    } else {
                        Ok(false)
                    }
                },
                control,
                account,
            )? {
                if by_ordinal.is_empty() {
                    by_ordinal.resize(count, usize::MAX);
                }
                let class = if by_ordinal[prior] == usize::MAX {
                    let class = first.len();
                    first.push(prior);
                    by_ordinal[prior] = class;
                    class
                } else {
                    by_ordinal[prior]
                };
                by_ordinal[ordinal] = class;
            } else {
                positions.insert_new(
                    hash,
                    ordinal,
                    |position| Ok(hashes[position]),
                    control,
                    account,
                )?;
            }
        }
        let mut stamps = AccountedVec::with_capacity_in(first.len(), Some(&workspace));
        let mut reached = AccountedVec::with_capacity_in(first.len(), Some(&workspace));
        for _ in 0..first.len() {
            stamps.push(0);
            reached.push(usize::MAX);
        }
        Ok(Self {
            by_ordinal,
            first,
            reached,
            stamps,
            generation: 0,
            growth: appendable.then(|| {
                AccountedBox::new(
                    CollisionGrowth { hashes, positions },
                    &AllocationContext::new(account, MemoryKind::Workspace),
                )
            }),
        })
    }

    fn append_available(
        &mut self,
        count: usize,
        available: impl Fn(usize) -> bool,
        mut hash: impl FnMut(usize) -> Result<u64, ExecutionError>,
        mut same: impl FnMut(usize, usize) -> Result<bool, Interrupted>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        let start = self.by_ordinal.len();
        if count < start {
            return Err(ExecutionError::Internal);
        }
        if count == start {
            return Ok(());
        }
        self.by_ordinal.resize(count, usize::MAX);
        let growth = self.growth.as_deref_mut().expect("appendable collisions");
        for ordinal in start..count {
            if !available(ordinal) {
                growth.hashes.push(0);
                continue;
            }
            let hash = hash(ordinal)?;
            growth.hashes.push(hash);
            if let Some(prior) =
                growth
                    .positions
                    .find(hash, |prior| same(ordinal, prior), control, account)?
            {
                let class = if self.by_ordinal[prior] == usize::MAX {
                    let class = self.stamps.len();
                    self.stamps.push(0);
                    self.first.push(prior);
                    // A roster grows by rows that have a point, so an earlier row had one.
                    self.reached
                        .push(if prior < start { prior } else { usize::MAX });
                    self.by_ordinal[prior] = class;
                    class
                } else {
                    self.by_ordinal[prior]
                };
                self.by_ordinal[ordinal] = class;
            } else {
                growth.positions.insert_new(
                    hash,
                    ordinal,
                    |position| Ok(growth.hashes[position]),
                    control,
                    account,
                )?;
            }
        }
        Ok(())
    }

    pub(super) fn has_collisions(&self) -> bool {
        !self.stamps.is_empty()
    }

    /// The class of `ordinal`, when another ordinal has the same labels.
    fn class_of(&self, ordinal: usize) -> Option<usize> {
        self.by_ordinal
            .get(ordinal)
            .copied()
            .filter(|_| self.has_collisions())
            .filter(|class| *class != usize::MAX)
    }

    /// The first ordinal with the labels of `ordinal`. Only it can have had a point before a
    /// growing roster showed the class, so it names the row for the whole query.
    fn first_of(&self, ordinal: usize) -> usize {
        self.class_of(ordinal)
            .map_or(ordinal, |class| self.first[class])
    }

    /// The member that gives the row its place (`reached`), or `ordinal` itself.
    fn place_of(&self, ordinal: usize) -> usize {
        self.class_of(ordinal)
            .map(|class| self.reached[class])
            .filter(|&reached| reached != usize::MAX)
            .unwrap_or(ordinal)
    }

    pub(super) fn begin(&mut self) {
        if self.stamps.is_empty() {
            return;
        }
        self.generation = match self.generation.checked_add(1) {
            Some(generation) => generation,
            None => {
                self.stamps.fill(0);
                1
            }
        };
    }

    pub(super) fn duplicate(
        &mut self,
        ordinal: usize,
        control: &Control,
    ) -> Result<bool, ExecutionError> {
        if self.stamps.is_empty() {
            return Ok(false);
        }
        let class = self.by_ordinal[ordinal];
        if class == usize::MAX {
            return Ok(false);
        }
        if self.stamps[class] == self.generation {
            // Match the evaluator's completed-comparison cancellation boundary.
            control.check()?;
            return Ok(true);
        }
        self.stamps[class] = self.generation;
        Ok(false)
    }

    pub(super) fn check(
        &mut self,
        vector: &TickVector,
        control: &Control,
    ) -> Result<(), ExecutionError> {
        self.check_ordinals(vector.samples.iter().map(|sample| sample.ordinal), control)
    }

    /// Raw matrix functions append one output series per productive input series.
    /// The same ordinal can contribute at many ticks, including disjoint windows.
    /// Go checks the function's matrix before any map above it can filter a value.
    pub(super) fn conflicting_series(
        &mut self,
        ordinal: usize,
        control: &Control,
    ) -> Result<bool, ExecutionError> {
        if self.has_collisions() {
            control.check()?;
            let class = self.by_ordinal[ordinal];
            if let Some(first) = self.stamps.get_mut(class) {
                let owner = ordinal as u64 + 1;
                if *first != 0 && *first != owner {
                    return Ok(true);
                }
                *first = owner;
            }
        }
        Ok(false)
    }

    pub(super) fn check_ordinals(
        &mut self,
        ordinals: impl IntoIterator<Item = usize>,
        control: &Control,
    ) -> Result<(), ExecutionError> {
        if !self.has_collisions() {
            return Ok(());
        }
        self.begin();
        for ordinal in ordinals {
            if self.duplicate(ordinal, control)? {
                return Err(
                    EvaluationError::Invalid(crate::histogram::call::DUPLICATE_LABELSET).into(),
                );
            }
        }
        Ok(())
    }
}

enum MapLabels {
    Forward,
    Selection {
        len: usize,
        labels: OwnedLabels,
        collisions: Option<CollisionState>,
    },
    Owned {
        labels: AccountedVec<OwnedLabels>,
        collisions: CollisionState,
    },
}

impl MapLabels {
    fn collision_classes(&self) -> Option<&CollisionState> {
        match self {
            Self::Owned { collisions, .. } => Some(collisions),
            Self::Selection { collisions, .. } => collisions.as_ref(),
            Self::Forward => None,
        }
    }

    fn collisions(&mut self) -> Option<&mut CollisionState> {
        match self {
            Self::Owned { collisions, .. } => Some(collisions),
            Self::Selection { collisions, .. } => collisions.as_mut(),
            Self::Forward => None,
        }
    }
}

#[derive(Clone, Copy, PartialEq)]
enum MatrixConsumer {
    Matrix,
    Vector,
    Invariant,
    RootInvariant,
}

impl MatrixConsumer {
    fn at(
        mut ast: NodeId,
        compiled: &CompiledQuery,
        prepared: &Prepared<'_>,
        control: &Control,
    ) -> Result<Self, Interrupted> {
        let mut invariant = false;
        let mut root_owns_merge = true;
        // Transparent syntax can own Go's invariant wrapper even when it has no graph node.
        for (index, parent) in compiled
            .expression
            .arena
            .nodes
            .iter()
            .enumerate()
            .skip(ast.0 + 1)
        {
            control.check()?;
            if !parent.expression.children().any(|id| id == ast) {
                continue;
            }
            invariant |= prepared.flags().boundaries[ast.0];
            match &parent.expression {
                Expr::Paren(_)
                | Expr::Unary {
                    operator: TokenKind::ADD,
                    ..
                } => ast = NodeId(index),
                // Delayed negation mutates the merged matrix before it is gathered.
                Expr::Unary { .. } if compiled.options.delayed_name_removal => {
                    ast = NodeId(index);
                    root_owns_merge = false;
                }
                _ if invariant => return Ok(Self::Invariant),
                Expr::Unary { .. } | Expr::Subquery { .. } => return Ok(Self::Matrix),
                expr if label_functions::is_label_call(expr) => return Ok(Self::Matrix),
                _ => return Ok(Self::Vector),
            }
        }
        Ok(if invariant || prepared.flags().boundaries[ast.0] {
            if root_owns_merge {
                // Root publication accounts for the child before unwrapping it.
                Self::RootInvariant
            } else {
                Self::Invariant
            }
        } else {
            Self::Matrix
        })
    }
}

#[derive(Clone, Copy, Default)]
struct MatrixLaneClass {
    time: i64,
    kinds: u8,
    drop_name: bool,
    blocked_histogram: bool,
}

struct MatrixLanes {
    consumer: MatrixConsumer,
    invariant_mixed: bool,
    classes: AccountedVec<MatrixLaneClass>,
}

impl MatrixLanes {
    fn gather(
        &mut self,
        collisions: &CollisionState,
        input: &mut TickVector,
        control: &Control,
        resume: &mut impl FnMut(usize, ResumePoint<ValueParts>) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        self.classes
            .resize(collisions.stamps.len(), MatrixLaneClass::default());
        let mut mixed = false;
        for sample in &input.samples {
            let Some(class) = self.classes.get_mut(collisions.by_ordinal[sample.ordinal]) else {
                continue;
            };
            control.check()?;
            if class.time != input.time_ms {
                class.time = input.time_ms;
                class.kinds = 0;
            }
            let kind = sample.value.as_ref().kind_bit();
            if class.kinds & kind != 0 {
                return Err(
                    EvaluationError::Invalid(crate::histogram::call::DUPLICATE_LABELSET).into(),
                );
            }
            if class.kinds == 0 {
                class.drop_name = sample.drop_name;
            }
            class.kinds |= kind;
            if class.kinds == 3 {
                mixed = true;
                class.blocked_histogram = true;
            }
        }
        if mixed {
            // The merged series keeps the name removal of its first row.
            for sample in &mut input.samples {
                if let Some(class) = self.classes.get(collisions.by_ordinal[sample.ordinal])
                    && class.kinds == 3
                {
                    sample.drop_name = class.drop_name;
                }
            }
        }
        // The merge has completed. Go transfers its logical credits before
        // rejecting the two values at the invariant boundary.
        self.invariant_mixed |= mixed
            && matches!(
                self.consumer,
                MatrixConsumer::Invariant | MatrixConsumer::RootInvariant
            );
        if self.consumer == MatrixConsumer::Vector {
            // gatherVector takes the float first. The histogram left at that time
            // can never match a later evaluation timestamp.
            let mut retained = 0;
            for index in 0..input.samples.len() {
                let sample = &mut input.samples[index];
                let blocked = sample.value.as_ref().kind_bit() == 2
                    && self
                        .classes
                        .get(collisions.by_ordinal[sample.ordinal])
                        .is_some_and(|c| c.blocked_histogram);
                if blocked {
                    if let Some((source, point)) = sample.value.take_resume() {
                        resume(source, point)?;
                    }
                } else {
                    input.samples.swap(retained, index);
                    retained += 1;
                }
            }
            input.samples.truncate(retained);
        }
        Ok(())
    }
}

struct MapState {
    matrix_lanes: Option<AccountedBox<MatrixLanes>>,
    fixed: bool,
    fixed_complete: bool,
    duplicate: bool,
    encoding_failed: bool,
    may_have_unavailable: bool,
    unavailable: Option<AccountedBox<AccountedVec<usize>>>,
    // Rows with an empty first label name, which Go's label drop fails on.
    undroppable: Option<AccountedBox<AccountedVec<usize>>>,
    labels: Option<MapLabels>,
    scalar_values: AccountedVec<(NodeId, f64)>,
    input_names: AccountedVec<AccountedVec<u8>>,
    names: Option<AccountedBox<MapNames>>,
    track_representative: bool,
    output: Option<TickVector>,
}

// The label-call representative follows input matrix order, independently of
// which source produced the first point. Only colliding or growing maps need it.
struct MapNames {
    writes: AccountedVec<u64>,
    productive: AccountedVec<u8>,
    representatives: AccountedVec<usize>,
}

impl MapState {
    fn invariant_error(&self, consumer: MatrixConsumer) -> bool {
        self.matrix_lanes
            .as_ref()
            .is_some_and(|lanes| lanes.invariant_mixed && lanes.consumer == consumer)
    }

    fn new(fixed: bool, track_representative: bool, account: &QueryAccounting) -> Self {
        Self {
            matrix_lanes: None,
            fixed,
            fixed_complete: false,
            duplicate: false,
            encoding_failed: false,
            may_have_unavailable: false,
            unavailable: None,
            undroppable: None,
            labels: None,
            scalar_values: AccountedVec::new(account, MemoryKind::Workspace),
            input_names: AccountedVec::new(account, MemoryKind::Workspace),
            names: None,
            track_representative,
            output: None,
        }
    }

    fn exclude(&mut self, ordinal: usize, account: &QueryAccounting) {
        self.may_have_unavailable = true;
        Self::list(&mut self.unavailable, account).push(ordinal);
    }

    fn list<'a>(
        rows: &'a mut Option<AccountedBox<AccountedVec<usize>>>,
        account: &QueryAccounting,
    ) -> &'a mut AccountedVec<usize> {
        rows.get_or_insert_with(|| {
            let workspace = AllocationContext::new(account, MemoryKind::Workspace);
            AccountedBox::new(AccountedVec::new_in(Some(&workspace)), &workspace)
        })
    }

    fn excludes(&self, ordinal: usize) -> bool {
        self.unavailable
            .as_ref()
            .is_some_and(|rows| rows.binary_search(&ordinal).is_ok())
    }

    fn names(&mut self, account: &QueryAccounting) -> &mut MapNames {
        self.names.get_or_insert_with(|| {
            AccountedBox::new(
                MapNames {
                    writes: AccountedVec::new(account, MemoryKind::Workspace),
                    productive: AccountedVec::new(account, MemoryKind::Workspace),
                    representatives: AccountedVec::new(account, MemoryKind::Workspace),
                },
                &AllocationContext::new(account, MemoryKind::Workspace),
            )
        })
    }

    fn wrote_name(&self, ordinal: usize) -> bool {
        self.names
            .as_ref()
            .and_then(|names| names.writes.get(ordinal / 64))
            .is_some_and(|bits| bits & (1 << (ordinal % 64)) != 0)
    }

    fn record_name_write(&mut self, ordinal: usize, account: &QueryAccounting) {
        let bits = &mut self.names(account).writes;
        if bits.len() <= ordinal / 64 {
            bits.resize(ordinal / 64 + 1, 0);
        }
        bits[ordinal / 64] |= 1 << (ordinal % 64);
    }

    fn collisions(&mut self) -> Option<&mut CollisionState> {
        self.labels.as_mut()?.collisions()
    }

    fn may_choose_representative(&self) -> bool {
        self.track_representative
            && self.labels.as_ref().is_none_or(|labels| {
                labels
                    .collision_classes()
                    .is_some_and(|c| c.has_collisions() || c.growth.is_some())
            })
    }

    fn remember_productive(
        &mut self,
        input: &TickVector,
        account: &QueryAccounting,
        control: &Control,
    ) -> Result<(), Interrupted> {
        if !input.samples.is_empty() && self.may_choose_representative() {
            let productive = &mut self.names(account).productive;
            for sample in &input.samples {
                control.check()?;
                if productive.len() <= sample.ordinal {
                    productive.resize(sample.ordinal + 1, 0);
                }
                productive[sample.ordinal] = 1 + u8::from(sample.drop_name);
            }
        }
        Ok(())
    }

    fn finish_names(&mut self, control: &Control) -> Result<(), Interrupted> {
        let Some(names) = self.names.as_deref_mut() else {
            return Ok(());
        };
        if names.productive.is_empty() {
            return Ok(());
        }
        if let Some(c) = self.labels.as_mut().and_then(MapLabels::collisions) {
            names.representatives.resize(c.stamps.len(), usize::MAX);
            for (id, kind) in names.productive.iter().enumerate() {
                control.check()?;
                if *kind != 0
                    && let Some(&class) = c.by_ordinal.get(id)
                    && class != usize::MAX
                    && names.representatives[class] == usize::MAX
                {
                    names.representatives[class] = id;
                }
            }
        }
        Ok(())
    }

    fn name_source(&self, ordinal: usize, fallback: bool) -> (usize, bool) {
        let Some(names) = &self.names else {
            return (ordinal, fallback);
        };
        let collisions = self.labels.as_ref().and_then(MapLabels::collision_classes);
        let source = collisions
            .and_then(|c| c.by_ordinal.get(ordinal))
            .and_then(|&class| names.representatives.get(class))
            .copied()
            .filter(|&source| source != usize::MAX)
            .unwrap_or(ordinal);
        (
            source,
            names
                .productive
                .get(source)
                .filter(|&&kind| kind != 0)
                .map_or(fallback, |&kind| kind == 2),
        )
    }

    /// Go fails where it drops the reserved labels of a row whose first label has an empty name.
    fn check_label_drop(
        &self,
        input: &TickVector,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        let Some(rows) = &self.undroppable else {
            return Ok(());
        };
        for sample in &input.samples {
            control.check()?;
            if rows.binary_search(&sample.ordinal).is_ok() {
                return Err(crate::plan::rules::reserved_name_failure(account, control)?.into());
            }
        }
        Ok(())
    }

    fn evaluate(
        &mut self,
        operator: &MapOperator,
        input: &mut TickVector,
        time: i64,
        evaluation_time_ms: Option<i64>,
        defer_failure: bool,
        ast: NodeId,
        compiled: &CompiledQuery,
        prepared: &Prepared<'_>,
        effects: &mut MapEffects<'_>,
        control: &Control,
        account: &QueryAccounting,
        resume: &mut impl FnMut(usize, ResumePoint<ValueParts>) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        // Admission excludes dynamic operands, so fixed maps compute once and then repeat.
        if self.fixed && self.fixed_complete {
            input.set_computed_time(time);
            return Ok(());
        }
        if let MapOperator::Sort(crate::functions::aggregate::vector_sort::Order::Numeric(
            descending,
        )) = operator
        {
            let mut floats = 0;
            for index in 0..input.samples.len() {
                if matches!(
                    input.samples[index].value.as_ref(),
                    SampleValueRef::Float(_)
                ) {
                    if floats != index {
                        input.samples.swap(floats, index);
                    }
                    floats += 1;
                }
            }
            for sample in &mut input.samples[floats..] {
                if let Some((source, point)) = sample.value.take_resume() {
                    resume(source, point)?;
                }
            }
            input.samples.truncate(floats);
            crate::support::go_sort::try_sort_by_with(
                &mut input.samples,
                |left, right| {
                    let (SampleValueRef::Float(left), SampleValueRef::Float(right)) =
                        (left.value.as_ref(), right.value.as_ref())
                    else {
                        unreachable!("sort contains only floats")
                    };
                    Ok::<_, ExecutionError>(
                        if crate::functions::aggregate::vector_sort::numeric_less(
                            *descending,
                            left,
                            right,
                        ) {
                            std::cmp::Ordering::Less
                        } else {
                            std::cmp::Ordering::Greater
                        },
                    )
                },
                || {
                    control.check()?;
                    account.work(1);
                    Ok::<_, ExecutionError>(())
                },
            )?;
            input.set_computed_time(time);
            self.fixed_complete = self.fixed;
            return self.check_copies(input, defer_failure, control);
        }
        debug_assert!(matches!(operator, MapOperator::Value(_)));
        if matches!(
            operator,
            MapOperator::Value(Map::Function(
                crate::functions::pointwise::PointwiseFunction::StartTimestamp { .. }
            ))
        ) {
            // Go drops the labels of a row here before it finds that the row has no value.
            self.check_label_drop(input, control, account)?;
        }
        let mut retained = 0;
        for index in 0..input.samples.len() {
            let sample = &mut input.samples[index];
            let ordinal = sample.ordinal;
            let point = SelectorPoint {
                time_ms: evaluation_time_ms.unwrap_or(sample.source_time_ms),
                start_time_ms: sample.value.start_ms(),
                value: SelectorValue::Borrowed(sample.value.as_ref()),
            };
            let values = &self.scalar_values;
            let names = &self.input_names;
            let mapped = effects.apply_resolving(
                point,
                evaluation_time_ms.unwrap_or(time),
                ordinal,
                |_| {
                    Ok(Bytes::Borrowed(
                        names.get(ordinal).map_or(&[][..], |name| &name[..]),
                    ))
                },
                &mut |node, _| {
                    Ok(values
                        .iter()
                        .find(|(candidate, _)| *candidate == node)
                        .map(|(_, value)| *value))
                },
            )?;
            match mapped {
                Some(value) => {
                    if let SelectorValue::Owned(value) = value {
                        if let Some((source, point)) = sample.value.take_resume() {
                            resume(source, point)?;
                        }
                        sample.value = TickValue::Computed {
                            parts: value,
                            start_ms: 0,
                        };
                    }
                    sample.source_time_ms = time;
                    sample.value.set_start(0);
                    if let MapOperator::Value(map) = operator {
                        if matches!(map, Map::Labels(_)) {
                            if self.wrote_name(ordinal) {
                                sample.drop_name = false;
                            }
                        } else {
                            sample.drop_name |=
                                map.projects(LabelProjection::All) != LabelProjection::All;
                        }
                    }
                    if retained != index {
                        input.samples.swap(retained, index);
                    }
                    retained += 1;
                }
                None => {
                    if let Some((source, point)) = sample.value.take_resume() {
                        resume(source, point)?;
                    }
                }
            }
        }
        input.samples.truncate(retained);
        input.set_computed_time(time);
        self.check_label_drop(input, control, account)?;
        self.remember_productive(input, account, control)?;
        // Label calls and immediate negation merge a matrix, where each sample
        // kind has its own timestamp lane.
        let check = if matches!(operator, MapOperator::Value(Map::Labels(_)))
            || (matches!(operator, MapOperator::Value(Map::Negate))
                && !compiled.options.delayed_name_removal)
        {
            if let Some(collisions) = self
                .labels
                .as_ref()
                .and_then(MapLabels::collision_classes)
                .filter(|classes| classes.has_collisions())
            {
                if self.matrix_lanes.is_none() {
                    self.matrix_lanes = Some(AccountedBox::new(
                        MatrixLanes {
                            consumer: MatrixConsumer::at(ast, compiled, prepared, control)?,
                            invariant_mixed: false,
                            classes: AccountedVec::new(account, MemoryKind::Workspace),
                        },
                        &AllocationContext::new(account, MemoryKind::Workspace),
                    ));
                }
                self.matrix_lanes
                    .as_mut()
                    .expect("matrix collisions")
                    .gather(collisions, input, control, resume)
            } else {
                Ok(())
            }
        } else if let Some(collisions) = self.collisions() {
            collisions.check(input, control)
        } else {
            Ok(())
        };
        let duplicate = match check {
            Err(ExecutionError::Evaluation(EvaluationError::Invalid(
                crate::histogram::call::DUPLICATE_LABELSET,
            ))) if defer_failure => {
                // Go evaluates the entire child range before checking this vector.
                self.duplicate = true;
                true
            }
            result => {
                result?;
                false
            }
        };
        if duplicate || self.invariant_error(MatrixConsumer::Invariant) {
            for sample in &mut input.samples {
                if let Some((source, point)) = sample.value.take_resume() {
                    resume(source, point)?;
                }
            }
            input.samples.clear();
        }
        self.fixed_complete = self.fixed;
        Ok(())
    }

    /// A sort passes its input's rows on, so only equal label sets of the input can fail it.
    fn check_copies(
        &mut self,
        input: &mut TickVector,
        defer_failure: bool,
        control: &Control,
    ) -> Result<(), ExecutionError> {
        let Some(collisions) = self.collisions() else {
            return Ok(());
        };
        match collisions.check(input, control) {
            Err(ExecutionError::Evaluation(EvaluationError::Invalid(
                crate::histogram::call::DUPLICATE_LABELSET,
            ))) if defer_failure => {
                self.duplicate = true;
                input.samples.clear();
                Ok(())
            }
            result => result,
        }
    }
}

struct AbsenceState {
    labels: OwnedLabels,
    drop_name: bool,
    output: Option<TickVector>,
    fixed_complete: bool,
    _sample: crate::base::statistics::OwnedSamples,
}

impl AbsenceState {
    // Go marks the row of `absent_over_time` like any range function's, but not that of `absent`.
    fn drops_name(query: &CompiledQuery, call: NodeId) -> bool {
        matches!(&query.expression.arena[call].expression,
            Expr::Call { function: Some(function), .. } if function.name == "absent_over_time")
    }

    fn new(
        call: NodeId,
        argument: NodeId,
        compiled: &CompiledQuery,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Self, ExecutionError> {
        let labels =
            crate::functions::absence::labels(&compiled.expression, argument, account, control)?;
        Ok(Self {
            labels,
            drop_name: Self::drops_name(compiled, call),
            output: Some(TickVector::with_capacity(0, 1, account)),
            fixed_complete: false,
            _sample: crate::base::statistics::OwnedSamples::new(account, 1),
        })
    }

    fn evaluate(
        &mut self,
        input: &TickVector,
        time: i64,
        fixed: bool,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        let output = self.output.as_mut().expect("absence vector");
        // A fixed parent map rewrites this row in place on its first tick and then passes it
        // through, so a fixed absence keeps the rewritten row instead of writing a new one.
        if !self.fixed_complete {
            output.samples.clear();
            if input.samples.is_empty() {
                // Duplicate matchers may have removed a provisional label before this point.
                crate::model::label_encoding::finalized(&self.labels, control, account)?;
                let mut sample = TickSample::synthetic_float(0, 1.0, time);
                sample.drop_name = self.drop_name;
                output.samples.push(sample);
            }
            self.fixed_complete = fixed;
        }
        output.set_computed_time(time);
        Ok(())
    }
}

struct ConversionState {
    output: Option<TickVector>,
    _sample: crate::base::statistics::OwnedSamples,
}

impl ConversionState {
    fn new(account: &QueryAccounting) -> Self {
        Self {
            output: None,
            _sample: crate::base::statistics::OwnedSamples::new(account, 1),
        }
    }

    fn to_scalar(&mut self, input: &TickVector) -> f64 {
        let mut floats = input
            .samples
            .iter()
            .filter_map(|sample| match sample.value.as_ref() {
                SampleValueRef::Float(value) => Some(value),
                _ => None,
            });
        match (floats.next(), floats.next()) {
            (Some(value), None) => value,
            _ => f64::from_bits(0x7ff8_0000_0000_0001),
        }
    }

    fn to_vector(&mut self, value: f64, time: i64, fixed: bool, account: &QueryAccounting) {
        // An invariant parent map can filter or rewrite this row in place on its first tick.
        let repeat = fixed && self.output.is_some();
        let output = self
            .output
            .get_or_insert_with(|| TickVector::with_capacity(time, 1, account));
        if !repeat {
            output.samples.clear();
            output
                .samples
                .push(TickSample::synthetic_float(0, value, time));
        }
        output.set_computed_time(time);
    }
}

struct HistogramSpec<'q> {
    arguments: crate::histogram::call::Arguments<'q>,
    parameters: AccountedVec<NodeId>,
    literals: AccountedVec<Option<f64>>,
}

struct HistogramState {
    plan: Option<crate::histogram::call::Plan>,
    cache: std::cell::RefCell<crate::histogram::call::Cache>,
    output: Option<TickVector>,
    positions: AccountedVec<usize>,
    parameters: AccountedVec<NodeId>,
    scalars: AccountedVec<Option<f64>>,
    empty_labels: OwnedLabels,
    fixed: bool,
    clock: NodeClock,
    fixed_complete: bool,
    duplicate: bool,
}

impl HistogramState {
    fn new(
        spec: &HistogramSpec<'_>,
        members: usize,
        fixed: bool,
        clock: NodeClock,
        account: &QueryAccounting,
    ) -> Self {
        let workspace = AllocationContext::new(account, MemoryKind::Workspace);
        let mut positions = AccountedVec::with_capacity_in(members, Some(&workspace));
        for _ in 0..members {
            positions.push(usize::MAX);
        }
        let mut scalars = AccountedVec::with_capacity_in(spec.literals.len(), Some(&workspace));
        scalars.extend_from_slice(&spec.literals);
        let mut parameters = AccountedVec::new(account, MemoryKind::Workspace);
        parameters.extend_from_slice(&spec.parameters);
        Self {
            plan: None,
            cache: std::cell::RefCell::new(crate::histogram::call::Cache::with_callbacks(
                crate::model::annotations::CallbackAnnotations::deferred(account),
                account,
            )),
            output: Some(TickVector::with_capacity(0, 0, account)),
            positions,
            parameters,
            scalars,
            empty_labels: OwnedLabels::new(account, MemoryKind::Workspace),
            fixed,
            clock,
            fixed_complete: false,
            duplicate: false,
        }
    }

    fn rebind(
        &mut self,
        rows: AccountedVec<crate::plan::descriptors::Descriptor>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        self.positions
            .resize(self.positions.len() + rows.len(), usize::MAX);
        if let Some(plan) = &mut self.plan {
            plan.append_rows(rows, control, account)?;
        } else {
            self.plan = Some(crate::histogram::call::Plan::new(rows, control, account)?);
        }
        self.fixed_complete = false;
        Ok(())
    }

    fn set_scalar(&mut self, parameter: NodeId, value: f64) {
        for (index, candidate) in self.parameters().iter().enumerate() {
            if *candidate == parameter {
                self.scalars[index] = Some(value);
                return;
            }
        }
        unreachable!("histogram scalar child is not prepared")
    }

    fn parameters(&self) -> &[NodeId] {
        &self.parameters
    }

    fn evaluate(
        &mut self,
        spec: &HistogramSpec<'_>,
        input: &TickVector,
        time: i64,
        compiled: &CompiledQuery,
        run: &mut FoldRun<'_>,
    ) -> Result<(), ExecutionError> {
        if self.duplicate || (self.fixed && self.fixed_complete) {
            self.output
                .as_mut()
                .expect("histogram vector")
                .set_computed_time(time);
            return Ok(());
        }
        let control = run.control;
        let account = run.account;
        self.positions.fill(usize::MAX);
        for (position, sample) in input.samples.iter().enumerate() {
            self.positions[sample.ordinal] = position;
        }
        let output = self.output.as_mut().expect("histogram vector");
        output.samples.clear();
        let options = self.clock.options(run, time);
        let plan = self.plan.as_ref().expect("initialized histogram plan");
        let mut step = crate::histogram::call::Step::new_current(plan, spec.arguments, account);
        loop {
            let preparation = crate::histogram::call::Preparation { cache: &self.cache };
            let action = match step.advance(
                options,
                preparation,
                &compiled.expression.source,
                control,
                account,
            ) {
                Err(EvaluationError::Invalid(crate::histogram::call::DUPLICATE_LABELSET))
                    if run.plan.first != run.plan.last =>
                {
                    // Go completes the vector argument across the range before this call can fail.
                    self.duplicate = true;
                    output.samples.clear();
                    break;
                }
                result => result?,
            };
            match action {
                crate::histogram::call::Action::Child { argument, ordinal } => {
                    if let Some(scalar) = spec.arguments.scalar_index(argument) {
                        let value = self.scalars[scalar].expect("evaluated histogram scalar");
                        step.receive(
                            crate::plan::rules::EvaluatedSample {
                                ordinal: 0,
                                labels: crate::model::sample_labels::SampleLabels::Borrowed(
                                    &self.empty_labels,
                                ),
                                value: OwnedValue::Float(value),
                                float_samples: Some(crate::base::statistics::OwnedSamples::new(
                                    account, 1,
                                )),
                                source_time_ms: time,
                                source_start_time_ms: 0,
                                drop_name: false,
                            },
                            control,
                            account,
                        )?;
                        continue;
                    }
                    let feed = |position: usize,
                                step: &mut crate::histogram::call::Step<'_>|
                     -> Result<(), ExecutionError> {
                        let sample = &input.samples[position];
                        let labels = plan.labels(sample.ordinal);
                        let value = OwnedValue::from_sample_checked(
                            sample.value.as_ref(),
                            control,
                            account,
                            MemoryKind::Workspace,
                        )?;
                        step.receive(
                            crate::plan::rules::EvaluatedSample {
                                ordinal: sample.ordinal,
                                labels: crate::model::sample_labels::SampleLabels::Borrowed(labels),
                                float_samples: crate::base::statistics::hold_float(
                                    account,
                                    value.as_ref(),
                                ),
                                value,
                                source_time_ms: sample.source_time_ms,
                                source_start_time_ms: sample.value.start_ms(),
                                drop_name: sample.drop_name,
                            },
                            control,
                            account,
                        )?;
                        Ok(())
                    };
                    if let Some(ordinal) = ordinal {
                        let position = self.positions[*ordinal];
                        if position != usize::MAX {
                            feed(position, &mut step)?;
                        }
                    } else {
                        for position in 0..input.samples.len() {
                            feed(position, &mut step)?;
                        }
                    }
                }
                crate::histogram::call::Action::Sample(sample) => {
                    output.samples.push(TickSample::computed(sample));
                }
                crate::histogram::call::Action::Done(notes) => {
                    if let Some(notes) = notes {
                        self.cache.get_mut().callbacks.collect(
                            notes,
                            &compiled.expression.source,
                            control,
                            account,
                        )?;
                    }
                    break;
                }
            }
        }
        output.set_computed_time(time);
        self.fixed_complete = self.fixed;
        Ok(())
    }
}

/// The first and the last timestamp of the evaluator that Go runs a node with. They are equal for
/// a fixed node of a range query, and Go then neither sorts nor merges the rows of the node.
#[derive(Clone, Copy)]
pub(super) struct NodeClock {
    start_ms: i64,
    end_ms: i64,
}

impl NodeClock {
    fn new(prepared: &Prepared<'_>, map_grid: &Grid, node: &Node<'_>) -> Self {
        let header = prepared.scope_header(node.ast, map_grid.header(prepared.evaluator_header()));
        Self {
            start_ms: header.start_ms,
            end_ms: if node.fixed {
                header.start_ms
            } else {
                header.end_ms
            },
        }
    }

    pub(super) fn one_step(self) -> bool {
        self.start_ms == self.end_ms
    }

    pub(super) fn options(
        self,
        run: &FoldRun<'_>,
        time_ms: i64,
    ) -> crate::plan::rules::EvaluationOptions {
        crate::plan::rules::EvaluationOptions {
            time_ms,
            start_ms: self.start_ms,
            end_ms: self.end_ms,
            step_ms: run.plan.schedule.step_ms,
            lookback_ms: run.compiled.options.lookback_ms,
            delayed_name_removal: run.compiled.options.delayed_name_removal,
        }
    }
}

/// Whether a node evaluates on one step: Go's evaluator for it has one timestamp.
fn one_step(prepared: &Prepared<'_>, map_grid: &Grid, node: &Node<'_>) -> bool {
    NodeClock::new(prepared, map_grid, node).one_step()
}

impl<'q> Graph<'q> {
    fn bind_copies(&mut self, children: &[Self], prepared: &Prepared<'_>, delayed: bool) {
        if !delayed {
            return;
        }
        for index in 0..self.nodes.len() {
            let node = &self.nodes[index];
            let input = || {
                node.children
                    .first()
                    .is_some_and(|&child| self.nodes[child].copies)
            };
            let one_step = || one_step(prepared, &self.map_grid, node);
            let copies = match &node.operation {
                Operation::Binary | Operation::Map(MapOperator::HistogramCall(_)) => one_step(),
                Operation::Subquery => self.subquery.as_ref().is_some_and(|spec| {
                    let child = &children[spec.child];
                    child.nodes[child.root].copies
                }),
                Operation::Window(spec) if spec.computed => input(),
                Operation::Rule => input() && node.rule.as_ref().is_some_and(|rule| rule.selects()),
                Operation::Map(MapOperator::Value(Map::Labels(_))) => false,
                Operation::Map(MapOperator::Value(Map::Negate)) => input(),
                // The engine keeps the answer of some maps that Go evaluates on every step.
                Operation::Map(_) => {
                    input()
                        && (prepared.flags().invariants[node.ast.0] && node.fixed
                            || self.map_grid.start_ms == self.map_grid.end_ms)
                }
                _ => false,
            };
            self.nodes[index].copies = copies;
        }
    }

    fn bind_matrix_order(
        &mut self,
        prepared: &Prepared<'_>,
        query: &CompiledQuery,
        nested: bool,
        account: &QueryAccounting,
    ) {
        let workspace = AllocationContext::new(account, MemoryKind::Workspace);
        for index in 0..self.nodes.len() {
            let (inputs, rest) = self.nodes.split_at_mut(index);
            let node = &mut rest[0];
            // HTTP range output is label-sorted. Only intermediate matrices need insertion ranks.
            if index == self.root && !nested {
                continue;
            }
            if one_step(prepared, &self.map_grid, node) {
                continue;
            }
            let groups = || {
                let input = Self::order_source(inputs, node.children[0]);
                MatrixOrder::Groups(match inputs[input].order {
                    MatrixOrder::Subquery | MatrixOrder::Groups(GroupOrder::Sorted) => {
                        GroupOrder::Sorted
                    }
                    _ => GroupOrder::Descriptors,
                })
            };
            let rule = &query.expression.arena[node.ast].expression;
            // A leaf also applies the functions and scalar operators fused with it.
            let collects = node
                .operation
                .storage_input()
                .is_some_and(|plan| !plan.maps.iter().all(|map| map.keeps_matrix()));
            node.order = match &node.operation {
                Operation::Map(MapOperator::Value(map)) if map.keeps_matrix() => MatrixOrder::Input,
                Operation::Selector(selector)
                    if !collects
                        && !selector
                            .direct
                            .as_ref()
                            .is_some_and(|s| matches!(s.kind, DirectKind::Clock)) =>
                {
                    MatrixOrder::Storage
                }
                Operation::Window(spec) if spec.computed => MatrixOrder::Subquery,
                Operation::Window(_) | Operation::Stored(_) if !collects => MatrixOrder::Storage,
                Operation::Aggregate => groups(),
                Operation::Rule
                    if !crate::functions::aggregate::topk::is_selection(rule)
                        && !crate::functions::aggregate::count_values::is_count(rule) =>
                {
                    groups()
                }
                Operation::Selector(_)
                | Operation::Window(_)
                | Operation::Stored(_)
                | Operation::Rule
                | Operation::Map(_)
                | Operation::Info
                | Operation::Binary => MatrixOrder::FirstSeen(AccountedBox::new(
                    std::cell::RefCell::new(FirstSeen {
                        count: 0,
                        ranks: AccountedVec::new(account, MemoryKind::Workspace),
                    }),
                    &workspace,
                )),
                // At most one row, or the rows of another graph.
                Operation::Subquery
                | Operation::Absence(_)
                | Operation::Scalar(_)
                | Operation::ToScalar
                | Operation::ToVector
                | Operation::Empty => MatrixOrder::Emitted,
            };
        }
    }

    /// Keeps the place of each group whose order a subquery over this graph reads.
    fn track_group_order(&mut self) {
        let mut index = self.root;
        loop {
            match &mut self.nodes[index].order {
                MatrixOrder::Groups(order @ GroupOrder::Descriptors) => {
                    *order = GroupOrder::Tracked;
                }
                MatrixOrder::Groups(_) | MatrixOrder::Input => {}
                _ => return,
            }
            index = self.nodes[index].children[0];
        }
    }

    /// The node that decides the order of the rows of `index`.
    fn order_source(nodes: &[Node<'_>], mut index: usize) -> usize {
        while matches!(nodes[index].order, MatrixOrder::Input) {
            index = nodes[index].children[0];
        }
        index
    }

    /// A number that sorts the rows of `index` as Go's matrix does. A joined row has the number of
    /// the first of its members that has had a point.
    fn matrix_key<Q: QueryProvider>(
        nodes: &[Node<'_>],
        states: &[RuntimeState<'_, '_, '_, Q>],
        mut index: usize,
        mut ordinal: usize,
    ) -> usize {
        while matches!(nodes[index].order, MatrixOrder::Input) {
            ordinal = states[index].place_of(ordinal);
            index = nodes[index].children[0];
        }
        match &nodes[index].order {
            // A node with one step numbers its rows as it emits them.
            MatrixOrder::Emitted | MatrixOrder::Storage => ordinal,
            MatrixOrder::FirstSeen(order) => {
                let order = order.borrow();
                order.ranks.get(ordinal).copied().unwrap_or(ordinal)
            }
            MatrixOrder::Input => unreachable!("resolved matrix order"),
            MatrixOrder::Subquery => match &states[nodes[index].children[0]] {
                RuntimeState::Subquery(source) => source.window_key(ordinal),
                _ => unreachable!("computed window requires subquery input"),
            },
            MatrixOrder::Groups(_) => match &states[index] {
                RuntimeState::Aggregate(state) => state.first.key(ordinal),
                RuntimeState::ComputedAggregate(state) => state.first.key(ordinal),
                RuntimeState::Rule(state) => state.first.key(ordinal),
                _ => unreachable!("group order"),
            },
        }
    }

    /// The node that gives the rows of `index` their labels. Selections and maps without classes of
    /// equal rows pass on the ordinals and the labels of their input.
    fn row_labels<Q: QueryProvider>(
        nodes: &[Node<'_>],
        states: &[RuntimeState<'_, '_, '_, Q>],
        mut index: usize,
    ) -> usize {
        while match &states[index] {
            RuntimeState::Map(state) => {
                matches!(&state.labels, Some(labels) if labels.collision_classes().is_none())
            }
            RuntimeState::Rule(state) => state.forwards_ordinals(),
            _ => false,
        } {
            index = nodes[index].children[0];
        }
        index
    }

    /// `ordinal` has a point: a joined row stands at the first of its members with one.
    fn reach<Q: QueryProvider>(
        nodes: &[Node<'_>],
        states: &mut [RuntimeState<'_, '_, '_, Q>],
        index: usize,
        ordinal: usize,
    ) {
        let place = states[index].place_of(ordinal);
        let input = nodes[index].children[0];
        let key = |member| Self::matrix_key(nodes, states, input, member);
        let first = if key(ordinal) < key(place) {
            ordinal
        } else {
            place
        };
        if let Some(classes) = states[index].joined_rows()
            && let Some(class) = classes.class_of(ordinal)
        {
            classes.reached[class] = first;
        }
    }

    fn order_matrix<Q: QueryProvider>(
        nodes: &[Node<'_>],
        index: usize,
        produced: Produced,
        states: &mut [RuntimeState<'_, '_, '_, Q>],
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        let Produced::Vector(owner) = produced else {
            return Ok(());
        };
        match &nodes[index].order {
            MatrixOrder::FirstSeen(order) => {
                let mut output = states[owner].take_output();
                let rows = &states[Self::row_labels(nodes, states, index)];
                let first = |ordinal| rows.first_equal(ordinal);
                let result = order
                    .borrow_mut()
                    .arrange(&mut output, first, control, account);
                states[owner].restore_output(output);
                result?;
            }
            // The rows stand in the order of the input, but for a joined row whose member changes.
            MatrixOrder::Input if states[index].joined_rows().is_none() => {}
            MatrixOrder::Input | MatrixOrder::Groups(GroupOrder::Sorted) => {
                let mut output = states[owner].take_output();
                if matches!(nodes[index].order, MatrixOrder::Input) {
                    for sample in &output.samples {
                        control.check()?;
                        Self::reach(nodes, states, index, sample.ordinal);
                    }
                }
                let key =
                    |sample: &TickSample| Self::matrix_key(nodes, states, index, sample.ordinal);
                let result = (|| {
                    let mut previous = 0;
                    let mut sorted = true;
                    for sample in &output.samples {
                        control.check()?;
                        let key = key(sample);
                        sorted &= previous <= key;
                        previous = key;
                    }
                    if !sorted {
                        crate::support::heap_sort::sort(
                            &mut output.samples,
                            control,
                            account,
                            |a, b| key(a).cmp(&key(b)),
                        )?;
                    }
                    Ok::<_, Interrupted>(())
                })();
                states[owner].restore_output(output);
                result?;
            }
            _ => {}
        }
        Ok(())
    }

    // A series' labels are available before its final DropName bit. Binding a parent
    // uses the current labels; the final public projection consumes the bit.
    fn bind_name_policies(&mut self, children: &[Self], query: &CompiledQuery, nested: bool) {
        use NamePolicy::*;
        let delayed = query.options.delayed_name_removal;
        if !delayed {
            return;
        }
        let binary = self.binary.as_ref().map(|binary| {
            let policy = |id: usize| children[id].nodes[children[id].root].name_policy;
            let left = policy(binary.left);
            let right = policy(binary.right);
            if binary.operator == TokenKind::LOR {
                left.choice(right)
            } else if binary.operator.is_set() {
                left
            } else if binary.return_bool {
                Drop
            } else {
                Keep
            }
        });
        let subquery = self.subquery.as_ref().map(|spec| {
            let child = &children[spec.child];
            child.nodes[child.root].name_policy
        });
        for index in 0..self.nodes.len() {
            let child = self.nodes[index]
                .children
                .first()
                .map_or(Keep, |child| self.nodes[*child].name_policy);
            let node = &mut self.nodes[index];
            let public = !nested && index == self.root;
            // A nested leaf keeps every label; its function's or fused maps' removal becomes its mark.
            let source_policy = |plan: &mut Plan| {
                if !public {
                    plan.projection = LabelProjection::All;
                }
                if plan.marks_name_drop() { Drop } else { Keep }
            };
            node.name_policy = match &mut node.operation {
                Operation::Window(spec) => {
                    let policy = source_policy(&mut spec.plan);
                    let policy = if spec.smooth.is_some() { Keep } else { policy };
                    if spec.computed && policy == Keep {
                        child
                    } else {
                        policy
                    }
                }
                Operation::Stored(spec) => source_policy(&mut spec.plan),
                Operation::Binary => binary.expect("binary operands"),
                Operation::Subquery => subquery.expect("subquery input"),
                Operation::Aggregate => child.grouped(),
                Operation::Rule => match query.expression.arena[node.ast].expression {
                    Expr::Aggregate {
                        operator: TokenKind::COUNT_VALUES,
                        ..
                    } => Keep,
                    Expr::Aggregate {
                        operator: TokenKind::QUANTILE,
                        ..
                    } => child.grouped(),
                    _ => child,
                },
                Operation::Map(MapOperator::Value(Map::Labels(call))) => {
                    // Ordered window maps prepare their literal arguments at expansion.
                    // Reading the destination here must not validate it before activation.
                    let Expr::Call {
                        function: Some(function),
                        arguments,
                    } = &query.expression.arena[*call].expression
                    else {
                        unreachable!("bound label call")
                    };
                    let policy = match &query.expression.arena[arguments[1]].expression {
                        Expr::String(name) if &name[..] != b"__name__" => child,
                        Expr::String(_) if function.name == "label_join" => Keep,
                        _ => child.choice(Keep),
                    };
                    policy.grouped()
                }
                Operation::Map(MapOperator::Value(map))
                    if map.projects(LabelProjection::All) != LabelProjection::All =>
                {
                    Drop
                }
                Operation::Map(MapOperator::HistogramCall(_)) => Drop,
                Operation::Map(_) | Operation::Info => child,
                Operation::Absence(_) if AbsenceState::drops_name(query, node.ast) => Drop,
                Operation::Selector(_)
                | Operation::Absence(_)
                | Operation::Scalar(_)
                | Operation::ToScalar
                | Operation::ToVector
                | Operation::Empty => Keep,
            };
        }
        if let Some(labels) = &mut self.selection_labels
            && (nested || self.nodes[self.root].name_policy == LastProductive)
        {
            // A label call merges full keys before the root applies the chosen mark.
            labels.root_cleanup = false;
        }
    }

    fn append_map(
        ast: NodeId,
        map: MapOperator,
        parent: usize,
        nodes: &mut AccountedVec<Node<'q>>,
        fixed: bool,
        ordered_labels: bool,
        query: &'q CompiledQuery,
        prepared: &Prepared<'_>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<usize, ExecutionError> {
        let histogram = match &map {
            MapOperator::HistogramCall(function) => {
                let arguments = crate::histogram::call::Arguments::new(
                    *function,
                    ast,
                    &query.expression,
                    prepared,
                    control,
                    account,
                )?;
                arguments.validate(control, account)?;
                let parameters =
                    arguments.scalar_nodes(ast, &query.expression, prepared, control, account)?;
                let mut literals = AccountedVec::new(account, MemoryKind::Workspace);
                for parameter in &parameters {
                    literals.push(scalar::parameter(
                        query, prepared, *parameter, control, account,
                    )?);
                }
                Some(HistogramSpec {
                    arguments,
                    parameters,
                    literals,
                })
            }
            _ => None,
        };
        let parameters: &[maps::ScalarParameter] = match &map {
            MapOperator::Value(Map::Scalar { parameter, .. }) => std::slice::from_ref(parameter),
            MapOperator::Value(
                Map::Histogram { parameters, .. } | Map::FunctionParameters { parameters, .. },
            ) => parameters,
            _ => &[],
        };
        let mut parameter_nodes = AccountedVec::new(account, MemoryKind::Workspace);
        for parameter in parameters {
            let (maps::ScalarParameter::Tick(parameter) | maps::ScalarParameter::Vector(parameter)) =
                *parameter
            else {
                continue;
            };
            let Some(operand) =
                scalar::graph_operand(query, prepared, parameter, control, account)?
            else {
                return Err(EvaluationError::Unsupported(
                    "streaming evaluator does not cover this expression",
                )
                .into());
            };
            nodes.push(Node {
                name_policy: NamePolicy::Keep,
                order: MatrixOrder::Emitted,
                ast: parameter,
                children: child_nodes(&[], account),
                metadata: None,
                operation: Operation::Scalar(operand),
                projection: LabelProjection::All,
                fixed: false,
                prepare_label: false,
                label_operation: None,
                histogram: None,
                rule: None,
                dynamic: false,
                evaluation_time_ms: None,
                copies: false,
            });
            parameter_nodes.push(nodes.len() - 1);
        }
        if let Some(spec) = &histogram {
            for (parameter, literal) in spec.parameters.iter().zip(&spec.literals) {
                if literal.is_some() {
                    continue;
                }
                let Some(operand) =
                    scalar::graph_operand(query, prepared, *parameter, control, account)?
                else {
                    return Err(EvaluationError::Unsupported(
                        "streaming evaluator does not cover this expression",
                    )
                    .into());
                };
                nodes.push(Node {
                    name_policy: NamePolicy::Keep,
                    order: MatrixOrder::Emitted,
                    ast: *parameter,
                    children: child_nodes(&[], account),
                    metadata: None,
                    operation: Operation::Scalar(operand),
                    projection: LabelProjection::All,
                    fixed: false,
                    prepare_label: false,
                    label_operation: None,
                    histogram: None,
                    rule: None,
                    dynamic: false,
                    evaluation_time_ms: None,
                    copies: false,
                });
                parameter_nodes.push(nodes.len() - 1);
            }
        }
        let projection = match &map {
            MapOperator::Value(map) => map.projects(nodes[parent].projection),
            MapOperator::Sort(_) | MapOperator::Info => nodes[parent].projection,
            MapOperator::ToScalar
            | MapOperator::ToVector
            | MapOperator::HistogramCall(_)
            | MapOperator::Absence(_) => LabelProjection::All,
        };
        let prepare_label = !ordered_labels && matches!(map, MapOperator::Value(Map::Labels(_)));
        let operation = match map {
            value @ (MapOperator::Value(_)
            | MapOperator::Sort(_)
            | MapOperator::HistogramCall(_)) => Operation::Map(value),
            MapOperator::Info => Operation::Info,
            MapOperator::Absence(argument) => Operation::Absence(argument),
            MapOperator::ToScalar => Operation::ToScalar,
            MapOperator::ToVector => Operation::ToVector,
        };
        let mut children = child_nodes(&[parent], account);
        children.extend_from_slice(&parameter_nodes);
        // A fixed map repeats its first output and skips later ticks, so its input must repeat as
        // well: over a recomputed input it would show the input's fresh, untransformed values.
        let fixed_node = (prepared.flags().invariants[ast.0] && nodes[parent].fixed)
            || (fixed
                && nodes[parent].fixed
                && matches!(
                    &operation,
                    Operation::Map(MapOperator::Value(map))
                        if !map.dynamic()
                            && !matches!(
                                map,
                                maps::Map::Function(crate::functions::pointwise::PointwiseFunction::Timestamp { .. })
                            )
                ));
        nodes.push(Node {
            name_policy: NamePolicy::Keep,
            order: MatrixOrder::Emitted,
            ast,
            children,
            metadata: None,
            operation,
            projection,
            fixed: fixed_node,
            prepare_label,
            label_operation: None,
            histogram,
            rule: None,
            dynamic: false,
            evaluation_time_ms: None,
            copies: false,
        });
        Ok(nodes.len() - 1)
    }

    pub(super) fn selection(
        query: &'q CompiledQuery,
        prepared: &Prepared<'_>,
        root: SeriesRoot,
        mut node: NodeId,
        root_ast: NodeId,
        scope: Option<Grid>,
        control: &Control,
        account: &'q QueryAccounting,
    ) -> Result<Option<Self>, ExecutionError> {
        if !matches!(
            query.expression.arena[root_ast].value_type,
            ValueType::Vector | ValueType::Scalar
        ) {
            return Ok(None);
        }
        let header = prepared.evaluator_header();
        let mut grid = scope.unwrap_or_else(|| Grid::from(header));
        if grid.interval_ms < 0
            && grid.start_ms == grid.end_ms
            && matches!(&query.expression.arena[node].expression, Expr::Call {
                function: Some(f), arguments,
            } if matches!(f.name, "timestamp" | "start_timestamp")
                && arguments.len() == 1
                && query.timestamp_selectors[arguments[0].0])
        {
            // Go's direct clock uses rangeEval's single-timestamp return.
            grid.interval_ms = 1;
        }
        let header = grid.header(header);
        if !grid.forward_without_wrap()
            || grid
                .end_ms
                .checked_sub(grid.start_ms)
                .is_none_or(|span| span < 0)
        {
            return Ok(None);
        }
        let lookback_ms = prepared.lookback_ms(query.options.lookback_ms);
        if lookback_ms < 0 {
            return Ok(None);
        }
        let expression = &query.expression;
        let arena = &expression.arena;
        let mut maps = AccountedVec::new(account, MemoryKind::Workspace);
        let mut graph_maps = AccountedVec::new(account, MemoryKind::Workspace);
        let mut map_nodes = AccountedVec::new(account, MemoryKind::Workspace);
        let mut invariant_depth = None;
        loop {
            control.check()?;
            account.work(1);
            if invariant_depth.is_none() && prepared.flags().invariants[node.0] {
                invariant_depth = Some(maps.len());
            }
            if let Expr::Selector(selector) = &arena[node].expression {
                let fixed = prepared.timestamp(node, &selector.modifiers).is_some();
                let clock_values = query.timestamp_selectors[node.0];
                let smoothed = selector.smooths_values(clock_values);
                if !smoothed
                    && graph_maps.iter().any(|(_, map)| {
                        matches!(map, MapOperator::Sort(_) | MapOperator::ToScalar)
                            || matches!(map, MapOperator::HistogramCall(_))
                                && maps.iter().any(|map| matches!(map, Map::Labels(_)))
                    })
                {
                    // These operations consume all productive rows, including rewritten classic buckets.
                    return Ok(None);
                }
                if clock_values && root.absence().is_some()
                    || (!fixed && selector.modifiers.start_or_end.is_some())
                {
                    return Ok(None);
                }
                let request_maps = if fixed && !prepared.flags().invariants[root_ast.0] {
                    let Some(depth) = invariant_depth else {
                        return Ok(None);
                    };
                    depth
                } else {
                    0
                };
                let lookup = if fixed {
                    let source = Grid::from(prepared.scope_header(node, header));
                    if source.start_ms != source.end_ms
                        || !grid.steps().is_ok_and(|steps| steps > 0)
                        || !crate::plan::rules::supports_selector_clock(
                            node,
                            &selector.modifiers,
                            prepared,
                            clock_values,
                            lookback_ms,
                            source,
                        )
                    {
                        return Ok(None);
                    }
                    source
                } else {
                    grid
                };
                let offset_ms = prepared.selector_lookup_offset(
                    node,
                    &selector.modifiers,
                    lookup.start_ms,
                    lookup.start_ms,
                    clock_values,
                ) / 1_000_000;
                let Some(start_ms) = lookup.start_ms.checked_sub(offset_ms) else {
                    return Ok(None);
                };
                let last = lookup.end_ms - (lookup.end_ms - lookup.start_ms) % lookup.interval_ms;
                let Some(end_ms) = last.checked_sub(offset_ms) else {
                    return Ok(None);
                };
                let lookback_ns = prepared.lookback_ns(query.options.lookback_ms);
                if start_ms.checked_sub(lookback_ms).is_none()
                    || selector.smoothed && end_ms.checked_add(lookback_ms).is_none()
                {
                    return Ok(None);
                }
                let schedule = crate::eval::series::selector::SelectorSchedule {
                    start_ms,
                    end_ms,
                    step_ms: lookup.interval_ms,
                    lookback_ms,
                };
                let smooth = if smoothed {
                    let moving = !fixed && (scope.is_some() || prepared.header.step_ms != 0);
                    let Some(smooth) = SmoothSpec::new(
                        schedule,
                        offset_ms,
                        lookback_ns,
                        moving,
                        selector.skip_histogram_buckets,
                    ) else {
                        return Ok(None);
                    };
                    Some(smooth)
                } else {
                    None
                };
                if !maps.is_empty()
                    && root.absence().is_none()
                    && !clock_values
                    && !selector.smoothed
                    && !selector.anchored
                    && !selector.skip_histogram_buckets
                    && prepared.offset(node, selector.modifiers.original_offset) == 0
                    && (fixed || plain_time(&selector.modifiers, 0))
                    && !maps
                        .iter()
                        .any(|map| matches!(map, maps::Map::Labels(_) | maps::Map::Negate))
                    && !(maps.len() > 1
                        && maps
                            .iter()
                            .any(|map| matches!(map, maps::Map::Histogram { .. })))
                {
                    return Ok(None);
                }
                let copies = if fixed {
                    Some(grid.steps().expect("validated selection grid"))
                } else {
                    None
                };
                let mut plan = Plan {
                    selector: node,
                    argument: node,
                    root,
                    fold: node,
                    operator: Operator::Raw,
                    matrix_call: MatrixCall::Window,
                    statistics_only: selector.skip_histogram_buckets,
                    projection: LabelProjection::All,
                    maps: AccountedVec::new(account, MemoryKind::Workspace),
                    parameter_nodes: [None; 2],
                    aggregate: None,
                    fixed: copies.map(|copies| FixedRaw {
                        lookup_ms: schedule.start_ms,
                        copies,
                        per_tick: false,
                        reads_per_tick: false,
                    }),
                    map_grid: grid,
                    schedule: WindowSchedule {
                        step_ms: schedule.step_ms,
                        width: schedule.lookback_ms,
                        range_ns: lookback_ns,
                        max_windows: 0,
                    },
                    first: schedule.start_ms,
                    last: schedule.end_ms,
                };
                if let Some(smooth) = &smooth {
                    smooth.bind(&mut plan);
                }
                let request_last = grid.end_ms - (grid.end_ms - grid.start_ms) % grid.interval_ms;
                let direct = (!smoothed).then_some(DirectSpec {
                    schedule,
                    offset_ms,
                    kind: if clock_values {
                        DirectKind::Clock
                    } else {
                        DirectKind::Values
                    },
                });
                // A distribution creates its own roster. Bind later labels to those output rows.
                let selection_roster = !graph_maps
                    .iter()
                    .any(|(_, map)| matches!(map, MapOperator::HistogramCall(_)));
                let calls = AccountedVec::new(account, MemoryKind::Workspace);
                let root_cleanup = root_ast == expression.root
                    && query.options.delayed_name_removal
                    && root.absence().is_none()
                    && graph_maps.first().map(|(ast, _)| ast) == map_nodes.first()
                    && maps
                        .iter()
                        .any(|map| map.projects(LabelProjection::All) != LabelProjection::All);
                let selection_labels = SelectionLabels {
                    maps,
                    child: LabelProjection::All,
                    nodes: map_nodes,
                    calls,
                    delayed: query.options.delayed_name_removal,
                    root_cleanup,
                    encoding_failures: None,
                    selector_clock: Some(SelectorLabelClock {
                        fixed,
                        request_maps,
                        productive_collisions: false,
                        merge_output: false,
                    }),
                    root,
                };
                let mut graph = Self::raw(
                    plan,
                    graph_maps,
                    grid,
                    query.options.delayed_name_removal,
                    query,
                    prepared,
                    control,
                    root_ast,
                    account,
                    GraphInput::Storage,
                )?;
                graph.root_plan.first = grid.start_ms;
                graph.root_plan.last = request_last;
                graph.root_plan.schedule = WindowSchedule {
                    step_ms: grid.interval_ms,
                    width: lookback_ms,
                    range_ns: 0,
                    max_windows: 0,
                };
                match &mut graph.nodes[0].operation {
                    Operation::Selector(spec) => spec.direct = direct,
                    Operation::Window(spec) => spec.smooth = smooth,
                    _ => unreachable!("selection source leaf"),
                }
                graph.selection_labels = selection_roster.then_some(selection_labels);
                return Ok(Some(graph));
            }
            let Some((operator, child)) =
                MapOperator::parse(node, query, prepared, control, account)?
            else {
                return Ok(None);
            };
            if let Some(op @ (MapOperator::Sort(_) | MapOperator::ToScalar)) = operator {
                graph_maps.push((node, op));
                node = child;
                continue;
            }
            let previous_maps = maps.len();
            let Some(map_child) =
                maps::map_child(query, prepared, node, &mut maps, control, account)?
            else {
                return Ok(None);
            };
            if maps.len() != previous_maps {
                map_nodes.push(node);
            }
            if let Some(operator) = operator {
                graph_maps.push((node, operator));
            }
            let child = arena.unparenthesized(child, control, account)?;
            debug_assert_eq!(child, arena.unparenthesized(map_child, control, account)?);
            node = child;
        }
    }

    /// The graph of a smoothed selector below the operators that `Graph::raw` puts above a leaf.
    #[allow(clippy::too_many_arguments)]
    pub(super) fn smoothed(
        mut plan: Plan,
        smooth: SmoothSpec,
        maps: AccountedVec<(NodeId, MapOperator)>,
        grid: Grid,
        query: &'q CompiledQuery,
        prepared: &Prepared<'_>,
        control: &Control,
        root_ast: NodeId,
        account: &'q QueryAccounting,
    ) -> Result<Self, ExecutionError> {
        smooth.bind(&mut plan);
        let mut graph = Self::raw(
            plan,
            maps,
            grid,
            query.options.delayed_name_removal,
            query,
            prepared,
            control,
            root_ast,
            account,
            GraphInput::Storage,
        )?;
        graph.root_plan.first = grid.start_ms;
        graph.root_plan.last = grid.last_or_end();
        graph.root_plan.schedule = WindowSchedule {
            step_ms: grid.interval_ms,
            width: smooth.schedule.lookback_ms,
            range_ns: 0,
            max_windows: 0,
        };
        let Operation::Window(spec) = &mut graph.nodes[0].operation else {
            unreachable!("smoothed selector leaf")
        };
        spec.smooth = Some(smooth);
        Ok(graph)
    }

    fn argument_graphs(
        nodes: &[Node<'q>],
        account: &QueryAccounting,
    ) -> Option<AccountedBox<AccountedVec<ArgumentGraph>>> {
        let mut arguments = AccountedVec::new(account, MemoryKind::Workspace);
        for (index, node) in nodes.iter().enumerate().rev() {
            let mut add = |operand: &scalar::OperandPlan| {
                for ast in operand.sources() {
                    arguments.push(ArgumentGraph {
                        owner: index,
                        node: ast,
                        before_input: node.operation.parameters_first(),
                        evaluation_time: node.evaluation_time_ms,
                        graph: usize::MAX,
                    });
                }
            };
            if index == 0
                && let Operation::Scalar(operand) = &node.operation
            {
                add(operand);
            }
            for &child in node.children.iter().skip(1) {
                if let Operation::Scalar(operand) = &nodes[child].operation {
                    add(operand);
                }
            }
            let operands = match &node.operation {
                Operation::Window(spec) => &spec.operands,
                Operation::Stored(spec) => &spec.operands,
                _ => continue,
            };
            for (_, operand) in operands {
                add(operand);
            }
        }
        (!arguments.is_empty()).then(|| {
            AccountedBox::new(
                arguments,
                &AllocationContext::new(account, MemoryKind::Workspace),
            )
        })
    }

    pub(super) fn finish_operand(&mut self, earlier: &[Self]) {
        // Children were emitted consecutively before this chain. A failed activation
        // releases just this subtree, including children opened before the fault.
        let first = self
            .binary
            .as_ref()
            .map(|b| b.left)
            .or_else(|| self.subquery.as_ref().map(|s| s.child))
            .or_else(|| {
                self.arguments
                    .as_ref()
                    .and_then(|a| a.first())
                    .map(|a| a.graph)
            });
        self.subtree_start = first.map_or(earlier.len(), |id| earlier[id].subtree_start);
    }

    pub(super) fn argument_request(&self, index: usize) -> Option<(NodeId, Grid)> {
        let argument = self.arguments.as_ref()?.get(index)?;
        let grid = argument.evaluation_time.map_or(self.map_grid, |time| Grid {
            start_ms: time,
            end_ms: time,
            ..self.map_grid
        });
        Some((argument.node, grid))
    }

    pub(super) fn bind_argument(&mut self, index: usize, child: usize) {
        let argument = &mut self.arguments.as_mut().expect("scalar source")[index];
        argument.graph = child;
    }

    pub(super) fn raw(
        mut plan: Plan,
        mut maps: AccountedVec<(NodeId, MapOperator)>,
        map_grid: Grid,
        delayed: bool,
        query: &'q CompiledQuery,
        prepared: &Prepared<'_>,
        control: &Control,
        root_ast: NodeId,
        account: &'q QueryAccounting,
        input: GraphInput,
    ) -> Result<Self, ExecutionError> {
        let storage_input = matches!(input, GraphInput::Storage);
        let empty_leaf = matches!(input, GraphInput::Empty);
        let (number_leaf, binary_leaf, subquery_leaf, binary_fixed, binary_repeats) = match input {
            GraphInput::Number(number) => (Some(number), None, None, false, false),
            GraphInput::Binary(binary, fixed, repeats) => {
                (None, Some(binary), None, fixed, repeats)
            }
            GraphInput::Subquery(subquery) => (None, None, Some(subquery), false, false),
            GraphInput::Storage | GraphInput::Empty => (None, None, None, false, false),
        };
        let window_maps = plan.aggregate.is_none()
            && matches!(
                plan.operator,
                Operator::Window(_) | Operator::Single(_) | Operator::Numeric(_)
            )
            && plan.graph_window_maps(delayed);
        // A distribution groups classic buckets across ordinals. Later labels belong to its output.
        let distribution = maps.iter().any(|(_, map)| map.requires_vector_input())
            || window_maps
                && plan
                    .maps
                    .iter()
                    .any(|map| matches!(map, Map::Histogram { .. }));
        let ordered = window_maps && !distribution;
        if distribution {
            plan.maps.clear();
            plan.projection = if delayed {
                LabelProjection::All
            } else {
                plan.operator.labels()
            };
        }
        let selection_labels = if ordered {
            let child = plan.operator.labels();
            let values = std::mem::replace(
                &mut plan.maps,
                AccountedVec::new(account, MemoryKind::Workspace),
            );
            if values.len() != maps.len() {
                return Err(ExecutionError::Internal);
            }
            let mut ids = AccountedVec::new(account, MemoryKind::Workspace);
            for ((ast, operator), value) in maps.iter_mut().zip(&values) {
                ids.push(*ast);
                // These maps preserve the window's member ordinals.
                *operator = MapOperator::Value(*value);
            }
            plan.projection = if delayed { LabelProjection::All } else { child };
            let query_root =
                query
                    .expression
                    .arena
                    .unparenthesized(query.expression.root, control, account)?;
            let root_cleanup = delayed
                && ids.first() == Some(&query_root)
                && plan.root.absence().is_none()
                && (child != LabelProjection::All
                    || values
                        .iter()
                        .any(|map| map.projects(LabelProjection::All) != LabelProjection::All));
            Some(SelectionLabels {
                maps: values,
                child,
                nodes: ids,
                calls: AccountedVec::new(account, MemoryKind::Workspace),
                delayed,
                root_cleanup,
                encoding_failures: None,
                selector_clock: None,
                root: plan.root,
            })
        } else {
            None
        };
        let stored_clock = match plan.operator {
            // The graph maps above a stored window also hold sorts and the other operators that
            // take a whole vector, which the plan's value maps do not count.
            Operator::Single(window) if plan.fixed.is_some() => {
                Some((window.request_graph_maps, window.value_time_ms))
            }
            _ => None,
        };
        let mut root_plan = plan.clone();
        if storage_input && plan.fixed.is_none() && plan.first != map_grid.start_ms {
            // The leaf advances at its physical endpoint, while its parent publishes on this grid.
            root_plan.first = map_grid.start_ms;
            root_plan.last = map_grid.last_or_end();
        }
        let fixed = binary_leaf.as_ref().map_or(
            // A subquery plan marks the whole range call fixed only after checking its arguments.
            plan.fixed.is_some_and(|fixed| !fixed.per_tick)
                && (subquery_leaf.is_some() || plan.parameter_nodes.iter().all(Option::is_none)),
            |_| binary_fixed,
        );
        if binary_leaf.is_some() {
            root_plan.fixed = if fixed { plan.fixed } else { None };
        }
        let absence = match plan.root {
            SeriesRoot::Absent(argument) | SeriesRoot::AbsentOverTime(argument) => Some(argument),
            _ => None,
        };
        let mut aggregates = AccountedVec::new(account, MemoryKind::Workspace);
        let mut aggregate = plan.aggregate;
        while let Some(root) = aggregate {
            let Expr::Aggregate {
                operator,
                expression: Some(child),
                ..
            } = &query.expression.arena[root].expression
            else {
                return Err(EvaluationError::Unsupported(
                    "streaming evaluator does not cover this expression",
                )
                .into());
            };
            let rule =
                parameter_aggregates::Spec::prepare(root, query, prepared, control, account)?;
            if rule.is_none() && !crate::functions::aggregate::aggregation::ordinary(*operator) {
                return Err(EvaluationError::Unsupported(
                    "streaming evaluator does not cover this expression",
                )
                .into());
            }
            let mut child = query
                .expression
                .arena
                .unparenthesized(*child, control, account)?;
            let mut inner_maps = AccountedVec::new(account, MemoryKind::Workspace);
            let raw = matches!(plan.operator, Operator::Raw);
            while !matches!(
                query.expression.arena[child].expression,
                Expr::Aggregate { .. } | Expr::Selector(_)
            ) && !vector_vector_binary(query, child)
                && !(number_leaf.is_some() && child == plan.selector)
                && (raw || child != plan.fold)
            {
                let ast = child;
                let Some((operator, next)) =
                    MapOperator::parse(ast, query, prepared, control, account)?
                else {
                    return Err(EvaluationError::Unsupported(
                        "streaming evaluator does not cover this expression",
                    )
                    .into());
                };
                if let Some(operator) = operator {
                    inner_maps.push((ast, operator));
                }
                child = next;
            }
            if !raw && child == plan.fold {
                // The window supplies its own values. The enclosing group consumes every
                // intervening map, including the absence conversion of a presence window.
                if let Expr::Call {
                    function: Some(function),
                    arguments,
                } = &query.expression.arena[child].expression
                    && function.name == "absent_over_time"
                {
                    let argument = prepared.preprocessing.child(
                        &query.expression,
                        child,
                        arguments[0],
                        control,
                        account,
                    )?;
                    inner_maps.push((child, MapOperator::Absence(argument)));
                }
                plan.maps.clear();
                plan.projection = if delayed {
                    LabelProjection::All
                } else {
                    plan.operator.labels()
                };
                root_plan.maps.clear();
                root_plan.projection = plan.projection;
            }
            aggregates.push((root, rule, inner_maps));
            aggregate = match &query.expression.arena[child].expression {
                _ if number_leaf.is_some() && child == plan.selector => None,
                Expr::Aggregate { .. } => Some(child),
                Expr::Selector(_) => {
                    plan.selector = child;
                    None
                }
                Expr::Binary { .. }
                    if binary_leaf.is_some() && vector_vector_binary(query, child) =>
                {
                    None
                }
                Expr::Call { .. } | Expr::Binary { .. }
                    if matches!(plan.operator, Operator::Window(_) | Operator::Numeric(_)) =>
                {
                    None
                }
                _ => {
                    return Err(EvaluationError::Unsupported(
                        "streaming evaluator does not cover this expression",
                    )
                    .into());
                }
            };
        }
        let selector = binary_leaf.as_ref().map_or(plan.selector, |spec| spec.ast);
        let selector = subquery_leaf.as_ref().map_or(selector, |_| plan.argument);
        let outer_window = subquery_leaf.as_ref().is_some_and(|spec| !spec.bare);
        let outer_plan = outer_window.then(|| plan.clone());
        let number_vector = number_leaf.is_some()
            && query.expression.arena[selector].value_type == ValueType::Vector;
        let leaf = if let Some(number) = number_leaf {
            Operation::Scalar(number)
        } else if empty_leaf {
            Operation::Empty
        } else if binary_leaf.is_some() {
            Operation::Binary
        } else if subquery_leaf.is_some() {
            Operation::Subquery
        } else {
            match plan.operator {
                Operator::Raw => Operation::Selector(SelectorSpec::raw(
                    plan,
                    query.timestamp_selectors[selector.0],
                )),
                Operator::Window(_) | Operator::Numeric(_) => {
                    let mut spec = WindowSpec::window(plan, query, prepared, account);
                    spec.operands = spec
                        .plan
                        .range_operands(query, prepared, control, account)?;
                    Operation::Window(spec)
                }
                Operator::Single(window) => {
                    let mut spec = StoredSpec {
                        plan,
                        window,
                        operands: AccountedVec::new(account, MemoryKind::Workspace),
                    };
                    spec.operands = spec
                        .plan
                        .range_operands(query, prepared, control, account)?;
                    Operation::Stored(spec)
                }
            }
        };
        let projection = match &leaf {
            Operation::Window(spec) => spec.plan.projection,
            Operation::Stored(spec) => spec.plan.projection,
            _ => LabelProjection::All,
        };
        let mut nodes = AccountedVec::new(account, MemoryKind::Workspace);
        nodes.push(Node {
            name_policy: NamePolicy::Keep,
            order: MatrixOrder::Emitted,
            ast: selector,
            children: child_nodes(&[], account),
            metadata: None,
            operation: leaf,
            projection,
            // The binary state keeps its output exactly when both operand roots repeat theirs.
            fixed: if binary_leaf.is_some() {
                binary_repeats
            } else {
                fixed
            },
            prepare_label: false,
            label_operation: None,
            histogram: None,
            rule: None,
            dynamic: false,
            evaluation_time_ms: None,
            copies: false,
        });
        if outer_window {
            let plan = outer_plan.expect("outer subquery plan");
            let projection = plan.projection;
            let ast = plan.argument;
            let operands = plan.range_operands(query, prepared, control, account)?;
            let fixed_node = fixed && prepared.flags().invariants[ast.0];
            nodes.push(Node {
                name_policy: NamePolicy::Keep,
                order: MatrixOrder::Emitted,
                ast,
                children: child_nodes(&[0], account),
                metadata: None,
                operation: Operation::Window(WindowSpec {
                    plan,
                    smooth: None,
                    computed: true,
                    operands,
                    initial_matrix: None,
                }),
                projection,
                fixed: fixed_node,
                prepare_label: false,
                label_operation: None,
                histogram: None,
                rule: None,
                dynamic: false,
                evaluation_time_ms: None,
                copies: false,
            });
        }
        let mut parent = usize::from(outer_window);
        if number_vector {
            parent = Self::append_map(
                selector,
                MapOperator::ToVector,
                parent,
                &mut nodes,
                fixed,
                false,
                query,
                prepared,
                control,
                account,
            )?;
        }
        for (aggregate, rule, inner_maps) in aggregates.into_iter().rev() {
            for (ast, map) in inner_maps.into_iter().rev() {
                parent = Self::append_map(
                    ast, map, parent, &mut nodes, fixed, false, query, prepared, control, account,
                )?;
            }
            let mut children = child_nodes(&[parent], account);
            let mut rule = rule;
            if let Some(spec) = &mut rule
                && let Some(operand) = spec.operand.take()
            {
                let ast = spec.parameter;
                nodes.push(Node {
                    name_policy: NamePolicy::Keep,
                    order: MatrixOrder::Emitted,
                    ast,
                    children: child_nodes(&[], account),
                    metadata: None,
                    operation: Operation::Scalar(operand),
                    projection: LabelProjection::All,
                    fixed: false,
                    prepare_label: false,
                    label_operation: None,
                    histogram: None,
                    rule: None,
                    dynamic: false,
                    evaluation_time_ms: None,
                    copies: false,
                });
                children.push(nodes.len() - 1);
            }
            let operation = if rule.is_some() {
                Operation::Rule
            } else {
                Operation::Aggregate
            };
            // Go evaluates a step-invariant aggregation once, parameter included, at the first
            // tick of its clock, and repeats that answer.
            let parameter_time = (children.len() > 1 && prepared.flags().invariants[aggregate.0])
                .then_some(map_grid.start_ms);
            nodes.push(Node {
                name_policy: NamePolicy::Keep,
                order: MatrixOrder::Emitted,
                ast: aggregate,
                children,
                metadata: None,
                operation,
                projection: LabelProjection::All,
                fixed: fixed && prepared.flags().invariants[aggregate.0],
                prepare_label: false,
                label_operation: None,
                histogram: None,
                rule,
                dynamic: false,
                evaluation_time_ms: parameter_time,
                copies: false,
            });
            parent = nodes.len() - 1;
        }
        for (depth, (ast, map)) in maps.into_iter().enumerate().rev() {
            parent = Self::append_map(
                ast, map, parent, &mut nodes, fixed, ordered, query, prepared, control, account,
            )?;
            if let Some((request_maps, value_time)) = stored_clock {
                nodes[parent].fixed = (window_maps || distribution) && depth >= request_maps;
                nodes[parent].evaluation_time_ms = nodes[parent].fixed.then_some(value_time);
            }
        }
        if let Some(argument) = absence {
            nodes.push(Node {
                name_policy: NamePolicy::Keep,
                order: MatrixOrder::Emitted,
                ast: query
                    .expression
                    .arena
                    .unparenthesized(root_ast, control, account)?,
                children: child_nodes(&[parent], account),
                metadata: None,
                operation: Operation::Absence(argument),
                projection: LabelProjection::All,
                fixed: prepared.flags().invariants[root_ast.0],
                prepare_label: false,
                label_operation: None,
                histogram: None,
                rule: None,
                dynamic: false,
                evaluation_time_ms: None,
                copies: false,
            });
            parent = nodes.len() - 1;
        }
        for index in 0..nodes.len() {
            let child_dynamic = nodes[index]
                .children
                .first()
                .is_some_and(|child| nodes[*child].dynamic);
            nodes[index].dynamic = match &nodes[index].operation {
                Operation::Rule => {
                    nodes[index]
                        .rule
                        .as_ref()
                        .is_some_and(parameter_aggregates::Spec::dynamic)
                        || child_dynamic
                }
                Operation::Map(MapOperator::HistogramCall(_)) => true,
                Operation::Info | Operation::Binary | Operation::Subquery => true,
                Operation::Window(spec) if spec.computed => child_dynamic,
                Operation::Aggregate | Operation::Map(_) => child_dynamic,
                Operation::Selector(_)
                | Operation::Window(_)
                | Operation::Stored(_)
                | Operation::Absence(_)
                | Operation::Scalar(_)
                | Operation::ToScalar
                | Operation::ToVector
                | Operation::Empty => false,
            };
        }
        if delayed {
            let query_root =
                query
                    .expression
                    .arena
                    .unparenthesized(query.expression.root, control, account)?;
            for node in &mut nodes {
                if matches!(node.operation, Operation::Map(_)) && node.ast != query_root {
                    // A parent matches on the full labels before delayed root cleanup.
                    node.projection = LabelProjection::All;
                } else if node.projection == LabelProjection::DropName {
                    node.projection = LabelProjection::DropReserved;
                }
            }
        }
        let arguments = Self::argument_graphs(&nodes, account);
        Ok(Self {
            subtree_start: 0,
            nodes,
            root: parent,
            arguments,
            map_grid,
            fixed,
            root_plan,
            binary: binary_leaf.map(|spec| {
                AccountedBox::new(
                    spec,
                    &AllocationContext::new(account, MemoryKind::Workspace),
                )
            }),
            subquery: subquery_leaf.map(|spec| {
                AccountedBox::new(
                    spec,
                    &AllocationContext::new(account, MemoryKind::Workspace),
                )
            }),
            selection_labels,
        })
    }

    /// The operand of a subquery whose grid holds no step.
    pub(super) fn empty(
        ast: NodeId,
        grid: Grid,
        query: &'q CompiledQuery,
        prepared: &Prepared<'_>,
        control: &Control,
        account: &'q QueryAccounting,
    ) -> Result<Self, ExecutionError> {
        Self::raw(
            Plan::computed_clock(ast, ast, grid, account),
            AccountedVec::new(account, MemoryKind::Workspace),
            grid,
            query.options.delayed_name_removal,
            query,
            prepared,
            control,
            ast,
            account,
            GraphInput::Empty,
        )
    }

    pub(super) fn bare_subquery(
        child: usize,
        chains: &[Self],
        inner: Grid,
        query: &'q CompiledQuery,
        prepared: &Prepared<'_>,
        control: &Control,
        root_ast: NodeId,
        account: &'q QueryAccounting,
    ) -> Result<Self, ExecutionError> {
        let parent =
            Plan::computed_clock(chains[child].root_plan.selector, root_ast, inner, account);
        Self::raw(
            parent,
            AccountedVec::new(account, MemoryKind::Workspace),
            inner,
            query.options.delayed_name_removal,
            query,
            prepared,
            control,
            root_ast,
            account,
            GraphInput::Subquery(SubquerySpec {
                child,
                inner,
                ring_capacity: None,
                forward_window: None,
                outer_width_ms: 0,
                clock: subquery::Clock {
                    parent: inner,
                    offset_ns: 0,
                    fixed: false,
                },
                windows: None,
                bare: true,
            }),
        )
    }

    pub(super) fn request_output(&mut self, output: Grid) {
        debug_assert!(matches!(
            self.nodes[0].operation,
            Operation::Stored(_) | Operation::Window(_)
        ));
        self.root_plan.first = output.start_ms;
        self.root_plan.last = output.last_or_end();
        self.root_plan.schedule.step_ms = output.interval_ms;
        self.root_plan.map_grid = output;
    }

    pub(super) fn subquery_graph(
        child: usize,
        chains: &[Self],
        average: subquery::ComputedRange,
        aggregate: Option<NodeId>,
        maps: AccountedVec<(NodeId, MapOperator)>,
        query: &'q CompiledQuery,
        prepared: &Prepared<'_>,
        control: &Control,
        root_ast: NodeId,
        account: &'q QueryAccounting,
    ) -> Result<Self, ExecutionError> {
        let inner = average.inner;
        let operator = Operator::moving(
            average.function,
            average.parameters,
            query.options.start_timestamps,
            true,
            false,
        );
        let grid = average.clock.parent;
        let parent = Plan {
            selector: chains[child].root_plan.selector,
            argument: average.node,
            root: average.root,
            fold: average.node,
            operator,
            matrix_call: average.matrix_call,
            statistics_only: false,
            projection: operator.labels(),
            maps: AccountedVec::new(account, MemoryKind::Workspace),
            parameter_nodes: average.parameter_nodes,
            aggregate,
            fixed: (average.clock.fixed && prepared.flags().invariants[average.node.0]).then(
                || FixedRaw {
                    lookup_ms: average.clock.end(grid.start_ms),
                    copies: grid.steps().expect("validated parent grid"),
                    per_tick: false,
                    reads_per_tick: false,
                },
            ),
            map_grid: grid,
            schedule: average.schedule,
            first: grid.start_ms,
            last: average.last,
        };
        let forward_window = (average.matrix_call == MatrixCall::Window
            && (!average.clock.fixed || parent.fixed.is_some()))
        .then(|| subquery::ForwardWindow::new(&parent, average.clock))
        .flatten();
        Self::raw(
            parent,
            maps,
            grid,
            query.options.delayed_name_removal,
            query,
            prepared,
            control,
            root_ast,
            account,
            GraphInput::Subquery(SubquerySpec {
                child,
                inner,
                ring_capacity: (average.matrix_call == MatrixCall::Window)
                    .then_some(average.ring_capacity),
                forward_window,
                outer_width_ms: average.schedule.width,
                clock: average.clock,
                windows: average.windows,
                bare: false,
            }),
        )
    }

    pub(super) fn binary(
        left: usize,
        right: usize,
        chains: &[Self],
        operator: TokenKind,
        matching: VectorMatching,
        return_bool: bool,
        map_grid: Grid,
        root_ast: NodeId,
        account: &'q QueryAccounting,
    ) -> Self {
        let (root_plan, fixed) = Self::binary_plan(left, right, chains, account);
        let mut nodes = AccountedVec::new(account, MemoryKind::Workspace);
        nodes.push(Node {
            name_policy: NamePolicy::Keep,
            order: MatrixOrder::Emitted,
            ast: root_ast,
            children: child_nodes(&[], account),
            metadata: None,
            operation: Operation::Binary,
            projection: LabelProjection::All,
            // The binary state keeps its output exactly when both operand roots repeat theirs.
            fixed: Self::operand_roots_repeat(chains, left, right),
            prepare_label: false,
            label_operation: None,
            histogram: None,
            rule: None,
            dynamic: true,
            evaluation_time_ms: None,
            copies: false,
        });
        Self {
            subtree_start: 0,
            nodes,
            root: 0,
            map_grid,
            fixed,
            root_plan,
            binary: Some(AccountedBox::new(
                BinarySpec {
                    ast: root_ast,
                    left,
                    right,
                    operator,
                    matching,
                    return_bool,
                },
                &AllocationContext::new(account, MemoryKind::Workspace),
            )),
            subquery: None,
            arguments: None,
            selection_labels: None,
        }
    }

    #[allow(clippy::too_many_arguments)]
    pub(super) fn binary_with_parents(
        left: usize,
        right: usize,
        chains: &[Self],
        operator: TokenKind,
        matching: VectorMatching,
        return_bool: bool,
        binary_ast: NodeId,
        series_root: SeriesRoot,
        aggregate: Option<NodeId>,
        maps: AccountedVec<(NodeId, MapOperator)>,
        map_grid: Grid,
        query: &'q CompiledQuery,
        prepared: &Prepared<'_>,
        control: &Control,
        root_ast: NodeId,
        account: &'q QueryAccounting,
    ) -> Result<Self, ExecutionError> {
        let (mut plan, fixed) = Self::binary_plan(left, right, chains, account);
        plan.argument = binary_ast;
        plan.root = series_root;
        plan.fold = aggregate.unwrap_or(binary_ast);
        plan.aggregate = aggregate;
        plan.map_grid = map_grid;
        Self::raw(
            plan,
            maps,
            map_grid,
            query.options.delayed_name_removal,
            query,
            prepared,
            control,
            root_ast,
            account,
            GraphInput::Binary(
                BinarySpec::new(binary_ast, left, right, operator, matching, return_bool),
                fixed,
                Self::operand_roots_repeat(chains, left, right),
            ),
        )
    }

    /// The clock of a binary operation comes from its left operand. The operand's own call, with
    /// its modifiers and parameters, belongs to the operand's chain and must not run again here.
    fn binary_plan(
        left: usize,
        right: usize,
        chains: &[Self],
        account: &'q QueryAccounting,
    ) -> (Plan, bool) {
        let fixed = chains[left].fixed && chains[right].fixed;
        let mut plan = chains[left].root_plan.clone();
        plan.operator = Operator::Raw;
        plan.matrix_call = MatrixCall::Window;
        plan.statistics_only = false;
        plan.projection = Operator::Raw.labels();
        plan.maps = AccountedVec::new(account, MemoryKind::Workspace);
        plan.parameter_nodes = [None; 2];
        if !fixed {
            plan.fixed = None;
        }
        (plan, fixed)
    }

    /// Whether `BinaryState` keeps its output after the first tick: it does exactly when both
    /// operand runs report `fixed_complete`, which reads each operand chain's root flag.
    fn operand_roots_repeat(chains: &[Self], left: usize, right: usize) -> bool {
        let repeats = |chain: &Self| chain.nodes[chain.root].fixed;
        repeats(&chains[left]) && repeats(&chains[right])
    }

    #[allow(clippy::too_many_arguments)]
    fn evaluate_operator<'r, Q>(
        runs: &mut graph_run::Runs<'r, 'q, Q>,
        nodes: &[Node<'_>],
        states: &mut [RuntimeState<'_, 'r, 'q, Q>],
        roster: &[crate::plan::catalog::OwnedSeries<'_, Q>],
        selection: Option<&SelectionLabels<'_>>,
        memberships: &[Option<group::Memberships<'_>>],
        effects: &mut [Option<MapEffects<'_>>],
        bound: &mut [usize],
        group_marks: &mut [GroupMarkSlot],
        arguments: Option<&graph_run::Arguments>,
        catalog: &'r Catalog<'q, Q>,
        index: usize,
        time: i64,
        input: Option<Produced>,
        run: &mut FoldRun<'r>,
        row: &mut Row,
    ) -> Result<Produced, ExecutionError>
    where
        Q: QueryProvider + 'q,
        'q: 'r,
    {
        let (inputs, current) = states.split_at_mut(index);
        let (current, following) = current.split_first_mut().expect("graph node");
        if arguments.is_some_and(|args| args.blocked(index)) {
            return Ok(Produced::Blocked);
        }
        if matches!(input, Some(Produced::Vector(_))) {
            Self::bind_input(
                nodes,
                inputs,
                current,
                index,
                nodes[index].children[0],
                &mut bound[index],
                roster,
                selection,
                run,
            )?;
        }
        let produced: Result<_, ExecutionError> = match (&nodes[index].operation, &mut *current) {
            (Operation::Selector(plan), RuntimeState::Selector(state)) => {
                let membership = memberships[nodes[index].metadata.expect("selector membership")]
                    .as_ref()
                    .expect("selector membership table");
                state.evaluate(&plan.plan, membership, time, run, row)?;
                Ok(Produced::Vector(index))
            }
            // The immediate aggregate consumes its selector inside this same root tick.
            (Operation::Selector(_), RuntimeState::AggregateSelector(_)) => {
                Ok(Produced::Vector(index))
            }
            (Operation::Selector(_), RuntimeState::Direct(state)) => {
                state.evaluate(time, run, row)?;
                Ok(Produced::Vector(index))
            }
            (Operation::Selector(_), RuntimeState::Clock(state)) => {
                state.evaluate(time, run, row)?;
                Ok(Produced::Vector(index))
            }
            (Operation::Window(_), RuntimeState::Smooth(state)) => {
                state.evaluate(time, run, row)?;
                Ok(Produced::Vector(index))
            }
            (Operation::Window(plan), RuntimeState::Window(state)) => {
                let membership = memberships[nodes[index].metadata.expect("window membership")]
                    .as_ref()
                    .expect("window membership table");
                let aggregate = state.fold_into_parent.then(|| {
                    let RuntimeState::Aggregate(parent) = &mut following[0] else {
                        unreachable!("direct window aggregate")
                    };
                    parent
                });
                state.evaluate(plan, membership, time, aggregate, run, row)?;
                if run.range_failure.is_some() {
                    return Ok(Produced::Blocked);
                }
                Ok(Produced::Vector(index))
            }
            (Operation::Stored(spec), RuntimeState::Stored(state)) => {
                state.evaluate(spec, roster, time, run, row)?;
                if run.range_failure.is_some() {
                    return Ok(Produced::Blocked);
                }
                Ok(Produced::Vector(index))
            }
            (Operation::Aggregate, RuntimeState::Aggregate(state)) => {
                let Produced::Vector(owner) = input.expect("aggregate input") else {
                    unreachable!("aggregate requires vector input")
                };
                if let RuntimeState::AggregateSelector(selector) = &mut inputs[owner] {
                    let Operation::Selector(spec) = &nodes[owner].operation else {
                        unreachable!("direct selector aggregate")
                    };
                    state.evaluate_selector(selector, &spec.plan, time, run, row)?;
                } else {
                    let child = nodes[index].children[0];
                    let key = |ordinal| Self::matrix_key(nodes, inputs, child, ordinal);
                    state.evaluate(inputs[owner].output(), key, time, run, row)?;
                }
                Ok(Produced::Vector(index))
            }
            (Operation::Aggregate, RuntimeState::ComputedAggregate(state)) => {
                let Produced::Vector(owner) = input.expect("computed aggregate input") else {
                    unreachable!("aggregate requires vector input")
                };
                let child = nodes[index].children[0];
                let key = |ordinal| Self::matrix_key(nodes, inputs, child, ordinal);
                state.evaluate(inputs[owner].output(), key, time, run, row)?;
                Ok(Produced::Vector(index))
            }
            (Operation::Rule, RuntimeState::Rule(state)) => {
                let input = match input {
                    Some(Produced::Vector(owner)) => Some(inputs[owner].output()),
                    Some(Produced::Scalar(_) | Produced::Blocked) => {
                        unreachable!("rule requires vector input")
                    }
                    None => None,
                };
                let key =
                    |ordinal| Self::matrix_key(nodes, inputs, nodes[index].children[0], ordinal);
                state.evaluate(nodes[index].ast, input, key, time, run)?;
                Ok(Produced::Vector(index))
            }
            (Operation::Map(MapOperator::HistogramCall(_)), RuntimeState::Histogram(state)) => {
                let Produced::Vector(owner) = input.expect("histogram input") else {
                    unreachable!("histogram requires vector input")
                };
                state.evaluate(
                    nodes[index]
                        .histogram
                        .as_ref()
                        .expect("histogram specification"),
                    inputs[owner].output(),
                    time,
                    run.compiled,
                    run,
                )?;
                Ok(Produced::Vector(index))
            }
            (
                Operation::Map(MapOperator::Sort(
                    order @ crate::functions::aggregate::vector_sort::Order::Labels { .. },
                )),
                RuntimeState::Map(state),
            ) => {
                let Produced::Vector(owner) = input.expect("sort input") else {
                    unreachable!("sort requires vector input")
                };
                if state.fixed && state.fixed_complete {
                    inputs[owner].output_mut().set_computed_time(time);
                    return Ok(Produced::Vector(owner));
                }
                let child = nodes[index].children[0];
                order.validate_strings(&run.compiled.expression, run.control, run.account)?;
                // Both the permutation and the cursor resume tokens stay in the child's tick vector.
                let mut output = inputs[owner].take_output();
                let sorted = crate::support::go_sort::try_sort_by_with(
                    &mut output.samples,
                    |left, right| {
                        Self::compare_sort_labels(
                            order,
                            nodes,
                            inputs,
                            roster,
                            selection,
                            child,
                            left.ordinal,
                            right.ordinal,
                            run,
                        )
                    },
                    || {
                        run.control.check()?;
                        run.account.work(1);
                        Ok::<_, ExecutionError>(())
                    },
                );
                output.set_computed_time(time);
                let checked = sorted.and_then(|()| {
                    let several = run.plan.map_grid.start_ms != run.plan.map_grid.end_ms;
                    state.check_copies(&mut output, several, run.control)
                });
                inputs[owner].restore_output(output);
                checked?;
                state.fixed_complete = state.fixed;
                Ok(Produced::Vector(owner))
            }
            (Operation::Map(operator), RuntimeState::Map(state)) => {
                if state.invariant_error(MatrixConsumer::Invariant) {
                    return Ok(Produced::Blocked);
                }
                let Produced::Vector(owner) = input.expect("map input") else {
                    unreachable!("map requires vector input")
                };
                if state.unavailable.is_some()
                    && (state.encoding_failed
                        || inputs[owner]
                            .output()
                            .samples
                            .iter()
                            .any(|sample| state.excludes(sample.ordinal)))
                {
                    state.encoding_failed = true;
                    // Keep the child running so a later storage failure retains precedence.
                    let source = &mut inputs[owner];
                    let mut vector = source.take_output();
                    for sample in &mut vector.samples {
                        if let Some((ordinal, point)) = sample.value.take_resume() {
                            source.resume(ordinal, point)?;
                        }
                    }
                    source.restore_output(vector);
                    return Ok(Produced::Blocked);
                }
                if nodes[owner].fixed && !nodes[index].fixed {
                    // A dynamic map must not rewrite the fixed child's cached values for the next tick.
                    let mut output =
                        TickVector::copy_checked(inputs[owner].output(), run.control, run.account)?;
                    let mut resume =
                        |_: usize, _: ResumePoint<ValueParts>| -> Result<(), ExecutionError> {
                            unreachable!("independent map values need no selector resume")
                        };
                    state.evaluate(
                        operator,
                        &mut output,
                        time,
                        nodes[index].evaluation_time_ms,
                        run.plan.map_grid.start_ms != run.plan.map_grid.end_ms,
                        nodes[index].ast,
                        run.compiled,
                        run.scope.prepared,
                        effects[index].as_mut().expect("prepared map effects"),
                        run.control,
                        run.account,
                        &mut resume,
                    )?;
                    if state.invariant_error(MatrixConsumer::Invariant) {
                        return Ok(Produced::Blocked);
                    }
                    state.output = Some(output);
                    return Ok(Produced::Vector(index));
                }
                let source = &mut inputs[owner];
                let mut output = source.take_output();
                let result = state.evaluate(
                    operator,
                    &mut output,
                    time,
                    nodes[index].evaluation_time_ms,
                    run.plan.map_grid.start_ms != run.plan.map_grid.end_ms,
                    nodes[index].ast,
                    run.compiled,
                    run.scope.prepared,
                    effects[index].as_mut().expect("prepared map effects"),
                    run.control,
                    run.account,
                    &mut |ordinal, point| source.resume(ordinal, point),
                );
                source.restore_output(output);
                result?;
                Ok(if state.invariant_error(MatrixConsumer::Invariant) {
                    Produced::Blocked
                } else {
                    Produced::Vector(owner)
                })
            }
            (Operation::Info, RuntimeState::Info(state)) => {
                let Produced::Vector(owner) = input.expect("info base") else {
                    unreachable!("info requires a vector")
                };
                if state.fixed_done {
                    inputs[owner].output_mut().set_computed_time(time);
                    return Ok(Produced::Vector(owner));
                }
                let independent = nodes[owner].fixed && !nodes[index].fixed;
                let mut output = if independent {
                    TickVector::copy_checked(inputs[owner].output(), run.control, run.account)?
                } else {
                    inputs[owner].take_output()
                };
                let result = info::bindings(
                    nodes[index].ast,
                    &output,
                    state,
                    catalog,
                    time,
                    run,
                    row,
                    |ordinal, control, account| {
                        let views = Self::labels(
                            nodes,
                            inputs,
                            roster,
                            selection,
                            nodes[index].children[0],
                            ordinal,
                            control,
                            account,
                        )?;
                        Ok(OwnedLabels::copy_from_checked(
                            &views,
                            account,
                            MemoryKind::Workspace,
                            control,
                        )?)
                    },
                )
                .and_then(|ids| {
                    info::apply(
                        &mut output,
                        ids,
                        &state.labels,
                        time,
                        run.control,
                        |source, point| inputs[owner].resume(source, point),
                    )
                });
                if independent {
                    state.output = Some(output);
                } else {
                    inputs[owner].restore_output(output);
                }
                result?;
                state.fixed_done = nodes[index].fixed;
                Ok(Produced::Vector(if independent { index } else { owner }))
            }
            (Operation::Window(spec), RuntimeState::ComputedWindow(state)) => {
                let Produced::Vector(owner) = input.expect("computed window input") else {
                    unreachable!("computed window requires vector input")
                };
                let RuntimeState::Subquery(source) = &mut inputs[owner] else {
                    unreachable!("computed window requires subquery input")
                };
                state.evaluate(source, runs, spec, time, run, row)?;
                if run.range_failure.is_some() {
                    return Ok(Produced::Blocked);
                }
                Ok(Produced::Vector(index))
            }
            (Operation::Absence(_), RuntimeState::Absence(state)) => {
                let Produced::Vector(owner) = input.expect("absence input") else {
                    unreachable!("absence requires vector input")
                };
                state.evaluate(
                    inputs[owner].output(),
                    time,
                    nodes[index].fixed,
                    run.control,
                    run.account,
                )?;
                Ok(Produced::Vector(index))
            }
            (Operation::ToScalar, RuntimeState::Conversion(state)) => {
                let Produced::Vector(owner) = input.expect("scalar conversion input") else {
                    unreachable!("scalar conversion requires vector input")
                };
                Ok(Produced::Scalar(state.to_scalar(inputs[owner].output())))
            }
            (Operation::ToVector, RuntimeState::Conversion(state)) => {
                let Produced::Scalar(value) = input.expect("vector conversion input") else {
                    unreachable!("vector conversion requires scalar input")
                };
                state.to_vector(value, time, nodes[index].fixed, run.account);
                Ok(Produced::Vector(index))
            }
            (Operation::Scalar(_), RuntimeState::Scalar(state)) => {
                let value = state.evaluate(time, run.control, run.account)?;
                Ok(Produced::Scalar(value))
            }
            _ => unreachable!("graph operation and runtime node differ"),
        };
        let produced = produced?;
        if nodes[index].name_policy == NamePolicy::LastProductive
            && (matches!(
                current,
                RuntimeState::Aggregate(_) | RuntimeState::ComputedAggregate(_)
            ) || matches!(
                run.compiled.expression.arena[nodes[index].ast].expression,
                Expr::Aggregate {
                    operator: TokenKind::QUANTILE,
                    ..
                }
            ))
        {
            let Expr::Aggregate { operator, .. } =
                run.compiled.expression.arena[nodes[index].ast].expression
            else {
                unreachable!()
            };
            let Some(Produced::Vector(owner)) = input else {
                return Err(ExecutionError::Internal);
            };
            let marks = group_marks[index].get_or_insert_with(|| {
                AccountedBox::new(
                    GroupMarks::new(run.account),
                    &AllocationContext::new(run.account, MemoryKind::Workspace),
                )
            });
            let reactive =
                nodes[nodes[index].children[0]].name_policy == NamePolicy::LastProductive;
            let source = inputs[owner].output();
            let output = current.output();
            if let RuntimeState::Rule(rule) = &*current {
                marks.observe(
                    output,
                    rule.ordered_input(source),
                    reactive,
                    true,
                    |id| rule.quantile_group(id),
                    run.control,
                )?;
            } else {
                let floats_first = matches!(
                    operator,
                    TokenKind::MIN | TokenKind::MAX | TokenKind::STDDEV | TokenKind::STDVAR
                );
                marks.observe(
                    output,
                    source.samples.iter(),
                    reactive,
                    floats_first,
                    |id| current.group_of(id),
                    run.control,
                )?;
            }
        }
        Ok(produced)
    }

    fn label_owner<Q: QueryProvider>(
        nodes: &[Node<'_>],
        states: &[RuntimeState<'_, '_, '_, Q>],
        mut index: usize,
    ) -> usize {
        while let RuntimeState::Map(state) = &states[index]
            && matches!(state.labels.as_ref(), Some(MapLabels::Forward))
        {
            index = nodes[index].children[0];
        }
        index
    }

    fn cardinality<Q>(
        nodes: &[Node<'_>],
        states: &[RuntimeState<'_, '_, '_, Q>],
        index: usize,
    ) -> usize
    where
        Q: QueryProvider,
    {
        let index = Self::label_owner(nodes, states, index);
        match &states[index] {
            RuntimeState::Selector(state) => state.len(),
            RuntimeState::AggregateSelector(state) => state.len(),
            RuntimeState::Direct(state) => state.len(),
            RuntimeState::Clock(state) => state.len(),
            RuntimeState::Smooth(state) => state.len(),
            RuntimeState::Window(state) => state.len(),
            RuntimeState::Stored(state) => state.len(),
            RuntimeState::Aggregate(state) => state.len(),
            RuntimeState::ComputedAggregate(state) => state.len(),
            RuntimeState::Rule(state) => state.cardinality(),
            RuntimeState::Binary(state) => state.cardinality(),
            RuntimeState::Subquery(state) => state.len(),
            RuntimeState::ComputedWindow(_) => {
                let RuntimeState::Subquery(source) = &states[nodes[index].children[0]] else {
                    unreachable!("computed window requires subquery input")
                };
                let Operation::Window(spec) = &nodes[index].operation else {
                    unreachable!("window plan")
                };
                source.window_len(spec.plan.operator.labels())
            }
            RuntimeState::Info(state) => state.labels.len(),
            RuntimeState::Absence(_) => 1,
            RuntimeState::Scalar(_) => unreachable!("scalar has no vector cardinality"),
            RuntimeState::Conversion(_) => 1,
            RuntimeState::Empty => 0,
            RuntimeState::Histogram(state) => state.cache.borrow().binding_count(),
            RuntimeState::Map(state) => {
                debug_assert!(
                    state.labels.is_some(),
                    "map labels must initialize before cardinality"
                );
                match state.labels.as_ref().expect("initialized map labels") {
                    MapLabels::Forward => unreachable!("forward labels resolved above"),
                    MapLabels::Selection { len, .. } => *len,
                    MapLabels::Owned { labels, .. } => labels.len(),
                }
            }
        }
    }

    fn source_projection(operation: &Operation) -> Option<LabelProjection> {
        operation.storage_input().map(|plan| plan.projection)
    }

    fn compare_sort_labels<Q: QueryProvider>(
        order: &crate::functions::aggregate::vector_sort::Order,
        nodes: &[Node<'_>],
        inputs: &mut [RuntimeState<'_, '_, '_, Q>],
        roster: &[crate::plan::catalog::OwnedSeries<'_, Q>],
        selection: Option<&SelectionLabels<'_>>,
        child: usize,
        left: usize,
        right: usize,
        run: &FoldRun<'_>,
    ) -> Result<std::cmp::Ordering, ExecutionError> {
        let control = run.control;
        let account = run.account;
        let expression = &run.compiled.expression;
        if let Some(projection) = Self::source_projection(&nodes[child].operation) {
            let left = ProjectedLabels(&roster[left].value, projection);
            let right = ProjectedLabels(&roster[right].value, projection);
            return Ok(order.compare_labels(expression, &left, &right, control, account)?);
        }
        let left = Self::labels(
            nodes, inputs, roster, selection, child, left, control, account,
        )?;
        // Rewriting the right member can replace the child's transient label row.
        let left = OwnedLabels::copy_from_checked(&left, account, MemoryKind::Workspace, control)?;
        let right = Self::labels(
            nodes, inputs, roster, selection, child, right, control, account,
        )?;
        Ok(order.compare_labels(expression, &left, &*right, control, account)?)
    }

    fn labels<'a, Q>(
        nodes: &[Node<'_>],
        states: &'a mut [RuntimeState<'_, '_, '_, Q>],
        roster: &'a [crate::plan::catalog::OwnedSeries<'_, Q>],
        selection: Option<&SelectionLabels<'_>>,
        index: usize,
        ordinal: usize,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<AccountedVec<LabelRef<'a>>, ExecutionError>
    where
        Q: QueryProvider,
    {
        let index = Self::label_owner(nodes, states, index);
        if matches!(states[index], RuntimeState::ComputedWindow(_)) {
            let input = nodes[index].children[0];
            let RuntimeState::Subquery(source) = &mut states[input] else {
                unreachable!("computed window requires subquery input")
            };
            return source.computed_labels(ordinal, nodes[index].projection, control, account);
        }
        if let Some(projection) = Self::source_projection(&nodes[index].operation) {
            return projected_labels(&roster[ordinal].value, projection, control, account)
                .map(|(_, labels)| labels);
        }
        match (&nodes[index].operation, &mut states[index]) {
            (Operation::Info, RuntimeState::Info(state)) => state
                .labels
                .labels(ordinal)
                .views_checked(account, control)
                .map_err(Into::into),
            (Operation::Aggregate, RuntimeState::Aggregate(state)) => state.descriptors[ordinal]
                .labels
                .views_checked(account, control)
                .map_err(Into::into),
            (Operation::Aggregate, RuntimeState::ComputedAggregate(state)) => state.descriptors
                [ordinal]
                .labels
                .views_checked(account, control)
                .map_err(Into::into),
            (Operation::Rule, RuntimeState::Rule(state)) => state.labels(ordinal, control, account),
            (Operation::Binary, RuntimeState::Binary(state)) => {
                state.labels(ordinal, control, account)
            }
            (Operation::Subquery, RuntimeState::Subquery(state)) => {
                state.labels(ordinal, control, account)
            }
            (Operation::Map(MapOperator::HistogramCall(_)), RuntimeState::Histogram(state)) => {
                let cache = state.cache.get_mut();
                cache
                    .binding_labels(ordinal)
                    .expect("emitted histogram binding")
                    .views_checked(account, control)
                    .map_err(Into::into)
            }
            (Operation::Map(_), RuntimeState::Map(state)) => {
                match state.labels.as_mut().expect("initialized map labels") {
                    MapLabels::Forward => unreachable!("forward labels resolved above"),
                    MapLabels::Selection { labels, .. } => {
                        let selection = selection.expect("selection label specification");
                        let depth = selection.depth(nodes[index].ast).expect("selection map");
                        *labels = selection
                            .rewrite(depth, true, &roster[ordinal].value, control, account)?
                            .0;
                        labels.views_checked(account, control).map_err(Into::into)
                    }
                    MapLabels::Owned { labels, .. } => labels[ordinal]
                        .views_checked(account, control)
                        .map_err(Into::into),
                }
            }
            (Operation::Absence(_), RuntimeState::Absence(state)) => state
                .labels
                .views_checked(account, control)
                .map_err(Into::into),
            (Operation::ToVector, RuntimeState::Conversion(_)) => {
                Ok(AccountedVec::new(account, MemoryKind::Workspace))
            }
            (Operation::ToScalar, RuntimeState::Conversion(_)) => {
                unreachable!("scalar output has no vector labels")
            }
            (Operation::Scalar(_), RuntimeState::Scalar(_)) => {
                unreachable!("scalar has no vector labels")
            }
            _ => unreachable!("graph operation and runtime node differ"),
        }
    }

    // Metadata keeps its dense ordinal even when a label call cannot encode this member.
    // Only the owning map can observe a productive row and raise its error.
    fn available<Q: QueryProvider>(
        nodes: &[Node<'_>],
        states: &[RuntimeState<'_, '_, '_, Q>],
        mut index: usize,
        ordinal: usize,
    ) -> bool {
        loop {
            match &states[index] {
                RuntimeState::Map(state) if state.may_have_unavailable => {
                    if state.excludes(ordinal) {
                        return false;
                    }
                }
                RuntimeState::Rule(state) if state.forwards_ordinals() => {}
                _ => return true,
            }
            index = nodes[index].children[0];
        }
    }

    fn current_descriptors<Q>(
        nodes: &[Node<'_>],
        states: &mut [RuntimeState<'_, '_, '_, Q>],
        roster: &[crate::plan::catalog::OwnedSeries<'_, Q>],
        selection: Option<&SelectionLabels<'_>>,
        input: usize,
        start: usize,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<AccountedVec<crate::plan::descriptors::Descriptor>, ExecutionError>
    where
        Q: QueryProvider,
    {
        let count = Self::cardinality(nodes, states, input);
        let workspace = AllocationContext::new(account, MemoryKind::Workspace);
        let mut rows = AccountedVec::with_capacity_in(count - start, Some(&workspace));
        for ordinal in start..count {
            if !Self::available(nodes, states, input, ordinal) {
                rows.push(crate::plan::descriptors::Descriptor::unavailable(
                    ordinal, account,
                ));
                continue;
            }
            let labels = Self::labels(
                nodes, states, roster, selection, input, ordinal, control, account,
            )?;
            let owned =
                OwnedLabels::copy_from_checked(&labels, account, MemoryKind::Workspace, control)?;
            let hash = crate::model::label_hash::full(&owned, control, account)?;
            rows.push(crate::plan::descriptors::Descriptor {
                labels: owned,
                ordinal,
                hash,
                kinds: 3,
            });
        }
        Ok(rows)
    }

    /// Whether the labels `index` presents can hold a reserved label (`__name__`, `__type__`,
    /// `__unit__`) that a label call or `info` wrote: the node that owns them, through maps that
    /// forward their input's labels and label calls that keep them, is such a node.
    fn reads_written_name<Q>(
        nodes: &[Node<'_>],
        states: &[RuntimeState<'_, '_, '_, Q>],
        selection: Option<&SelectionLabels<'_>>,
        mut index: usize,
    ) -> bool
    where
        Q: QueryProvider,
    {
        loop {
            let node = &nodes[index];
            // `info` adds the labels of the info series, and one can be the type or the unit.
            if matches!(&states[index], RuntimeState::Info(_)) {
                return true;
            }
            let RuntimeState::Map(state) = &states[index] else {
                return false;
            };
            match state.labels {
                Some(MapLabels::Selection { .. }) => {
                    let (Some(selection), Some(depth)) =
                        (selection, selection.and_then(|s| s.depth(node.ast)))
                    else {
                        return false;
                    };
                    return selection
                        .calls_from(depth)
                        .iter()
                        .any(|call| call.targets_metadata());
                }
                // Without delayed removal a label call keeps the labels of its input.
                // A histogram function drops only the name: a written type or unit passes it.
                Some(MapLabels::Owned { .. }) => match node.label_operation.as_deref() {
                    Some(call) if call.targets_metadata() => return true,
                    Some(_) => {}
                    None if matches!(
                        node.operation,
                        Operation::Map(MapOperator::Value(map))
                            if map.projects(LabelProjection::All) == LabelProjection::DropName
                    ) => {}
                    None => return false,
                },
                Some(MapLabels::Forward) | None => {
                    if node
                        .label_operation
                        .as_deref()
                        .is_some_and(|call| call.targets_metadata())
                    {
                        return true;
                    }
                }
            }
            let Some(&child) = node.children.first() else {
                return false;
            };
            index = child;
        }
    }

    fn rebind_map<Q>(
        nodes: &[Node<'_>],
        inputs: &mut [RuntimeState<'_, '_, '_, Q>],
        current: &mut RuntimeState<'_, '_, '_, Q>,
        roster: &[crate::plan::catalog::OwnedSeries<'_, Q>],
        selection: Option<&SelectionLabels<'_>>,
        index: usize,
        compiled: &CompiledQuery,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError>
    where
        Q: QueryProvider,
    {
        let input = nodes[index].children[0];
        let RuntimeState::Map(state) = current else {
            unreachable!("map runtime")
        };
        state.may_have_unavailable |= match &inputs[input] {
            RuntimeState::Map(child) => child.may_have_unavailable,
            RuntimeState::Rule(child) => child.forwards_ordinals(),
            _ => false,
        };
        let label_operation = nodes[index].label_operation.as_deref();
        if matches!(
            nodes[index].operation,
            Operation::Map(MapOperator::Value(Map::Histogram { .. }))
        ) && compiled.options.delayed_name_removal
        {
            let count = Self::cardinality(nodes, inputs, input);
            for ordinal in state.input_names.len()..count {
                if !Self::available(nodes, inputs, input, ordinal) {
                    state
                        .input_names
                        .push(AccountedVec::new(account, MemoryKind::Workspace));
                    continue;
                }
                let labels = Self::labels(
                    nodes, inputs, roster, selection, input, ordinal, control, account,
                )?;
                let mut name = AccountedVec::new(account, MemoryKind::Workspace);
                if let Some(label) = labels.iter().find(|label| label.name == b"__name__") {
                    crate::model::result::append_bytes_checked(
                        &mut name,
                        label.value,
                        account,
                        control,
                    )?;
                }
                state.input_names.push(name);
            }
        }
        if let Some(selection) = selection
            && let Some(depth) = selection.depth(nodes[index].ast)
        {
            let len = Self::cardinality(nodes, inputs, input);
            let (labels, previous) = match state.labels.take() {
                Some(MapLabels::Selection { labels, len, .. }) => (labels, len),
                _ => (OwnedLabels::new(account, MemoryKind::Workspace), 0),
            };
            let map = selection.maps[depth];
            if let Some(failed) = &selection.encoding_failures {
                for &(ordinal, failed_depth) in &**failed {
                    if failed_depth == depth && ordinal >= previous && ordinal < len {
                        state.exclude(ordinal, account);
                    }
                }
            }
            if matches!(map, Map::Labels(_)) && selection.calls_from(depth)[0].targets_metric_name()
            {
                for ordinal in previous..len {
                    if !state.excludes(ordinal)
                        && Self::available(nodes, inputs, input, ordinal)
                        && selection
                            .rewrite(depth, false, &roster[ordinal].value, control, account)?
                            .1
                    {
                        state.record_name_write(ordinal, account);
                    }
                }
            }
            // These are intermediate identities. Delayed cleanup is a typed
            // matrix merge at publication, even for an ordered window chain.
            let checked = matches!(map, Map::Labels(_))
                || (!selection.delayed
                    && map.projects(LabelProjection::All) != LabelProjection::All);
            let needs_check = selection
                .selector_clock
                .as_ref()
                .is_none_or(|clock| clock.productive_collisions);
            let collisions = if needs_check && checked && len > 1 {
                let valid = |ordinal| {
                    !state.excludes(ordinal) && Self::available(nodes, inputs, input, ordinal)
                };
                let rewrite = |ordinal: usize| {
                    selection
                        .rewrite(depth, false, &roster[ordinal].value, control, account)
                        .map(|(row, _)| row)
                };
                Some(CollisionState::new_with_growth(
                    len,
                    false,
                    valid,
                    |ordinal| {
                        crate::model::label_hash::full(&rewrite(ordinal)?, control, account)
                            .map_err(Into::into)
                    },
                    |left, right| Ok(rewrite(left)?.same(&rewrite(right)?)),
                    control,
                    account,
                )?)
            } else {
                None
            };
            state.labels = Some(MapLabels::Selection {
                len,
                labels,
                collisions,
            });
            return Ok(());
        }
        // Go marks a removed name and drops the reserved labels in its final cleanup: until then a
        // label call or `info` above can still read them, and a label call can take the mark back.
        let defer_cleanup = compiled.options.delayed_name_removal;
        // Go drops a name at once without delayed removal, also one a label call wrote after an
        // earlier drop (engine.go 3497-3503); an equal projection does not cover that name.
        let drops_written_name = !compiled.options.delayed_name_removal
            && matches!(
                nodes[index].operation,
                Operation::Map(MapOperator::Value(map))
                    if map.projects(LabelProjection::All) != LabelProjection::All
            )
            && Self::reads_written_name(nodes, inputs, selection, input);
        // The composed projection assumes the earlier drop left no reserved label, but a label call
        // may have written one since: then this map drops what Go's step drops, as the root does
        // (`rewrite_prepared`). The histogram functions drop only the name (functions.go 2044-2048).
        let name_only = nodes[index].projection == LabelProjection::DropName
            || (drops_written_name
                && matches!(
                    nodes[index].operation,
                    Operation::Map(MapOperator::Value(map))
                        if map.projects(LabelProjection::All) == LabelProjection::DropName
                ));
        // Several steps make this an error of the map itself, so it needs its input's classes.
        let checks_copies =
            nodes[input].copies && !nodes[index].copies && label_operation.is_none();
        // Without delayed removal each negation joins the rows of its input again (engine.go 2536).
        // One that removes no further label finds the same equal rows, and its consumer needs them.
        let joins_again = !defer_cleanup
            && matches!(
                nodes[index].operation,
                Operation::Map(MapOperator::Value(Map::Negate))
            )
            && matches!(
                nodes[input].operation,
                Operation::Map(MapOperator::Value(Map::Negate | Map::Labels(_)))
            )
            && matches!(&inputs[input], RuntimeState::Map(child)
                if child.labels.as_ref().and_then(MapLabels::collision_classes)
                    .is_some_and(|classes| classes.has_collisions() || classes.growth.is_some()));
        if !checks_copies
            && !joins_again
            && (matches!(nodes[index].operation, Operation::Map(MapOperator::Sort(_)))
                || (label_operation.is_none()
                    && !drops_written_name
                    && (defer_cleanup || nodes[index].projection == nodes[input].projection)))
        {
            state.labels.get_or_insert(MapLabels::Forward);
            return Ok(());
        }
        let count = Self::cardinality(nodes, inputs, input);
        let workspace = AllocationContext::new(account, MemoryKind::Workspace);
        let (mut labels, previous_collisions) = match state.labels.take() {
            Some(MapLabels::Owned { labels, collisions }) => (labels, Some(collisions)),
            _ => (
                AccountedVec::with_capacity_in(count, Some(&workspace)),
                None,
            ),
        };
        let start = labels.len();
        // Without delayed removal Go's label calls drop nothing (functions.go 2483-2570): their
        // input lost its reserved labels already, so only a label that a call wrote is left.
        let keeps_written = !compiled.options.delayed_name_removal
            && label_operation.is_some_and(|call| {
                (call.targets_metadata() && !call.targets_metric_name())
                    || Self::reads_written_name(nodes, inputs, selection, input)
            });
        for ordinal in start..count {
            if !Self::available(nodes, inputs, input, ordinal) {
                labels.push(OwnedLabels::new(account, MemoryKind::Workspace));
                continue;
            }
            let child = Self::labels(
                nodes, inputs, roster, selection, input, ordinal, control, account,
            )?;
            let mut output =
                OwnedLabels::copy_from_checked(&child, account, MemoryKind::Workspace, control)?;
            if let Some(operation) = &label_operation {
                let rewrote_name = match operation.apply(&mut output, account, control) {
                    Err(error) if crate::model::label_encoding::is_too_long(&error) => {
                        state.exclude(ordinal, account);
                        labels.push(OwnedLabels::new(account, MemoryKind::Workspace));
                        continue;
                    }
                    result => result?,
                };
                if rewrote_name {
                    state.record_name_write(ordinal, account);
                }
                match nodes[index].projection {
                    _ if defer_cleanup || keeps_written => {}
                    LabelProjection::DropReserved if rewrote_name => {
                        output.retain_labels_checked(account, control, |label| {
                            Ok::<_, Interrupted>(
                                &*label.name == b"__name__"
                                    || !crate::plan::rules::metadata(&label.name),
                            )
                        })?;
                    }
                    LabelProjection::DropReserved => {
                        crate::plan::rules::drop_reserved(&mut output, false, account, control)?
                    }
                    LabelProjection::DropName if !rewrote_name => {
                        crate::plan::rules::drop_reserved(&mut output, true, account, control)?
                    }
                    _ => {}
                }
            } else if !checks_copies {
                match crate::plan::rules::drop_reserved(&mut output, name_only, account, control) {
                    Err(error) if crate::plan::rules::is_reserved_name_failure(&error) => {
                        MapState::list(&mut state.undroppable, account).push(ordinal);
                    }
                    result => result?,
                }
            }
            labels.push(output);
        }
        if start != count {
            state.fixed_complete = false;
        }
        let hash = |ordinal| {
            crate::model::label_hash::full(&labels[ordinal], control, account).map_err(Into::into)
        };
        let available =
            |ordinal| !state.excludes(ordinal) && Self::available(nodes, inputs, input, ordinal);
        let same = |left: usize, right: usize| labels[left].same(&labels[right]);
        // An initially empty static child can acquire its complete roster at first
        // evaluation. Build the index from all labels when it first grows.
        let grew = previous_collisions.is_some() && start != count;
        let collisions = if let Some(mut collisions) =
            previous_collisions.filter(|state| !grew || state.growth.is_some())
        {
            if grew {
                collisions.append_available(
                    count,
                    available,
                    hash,
                    |a, b| Ok(same(a, b)),
                    control,
                    account,
                )?;
            }
            collisions
        } else {
            let appendable = grew
                || nodes[input].dynamic
                || matches!(inputs[input], RuntimeState::ComputedAggregate(_));
            CollisionState::new_with_growth(
                labels.len(),
                appendable,
                available,
                hash,
                |left, right| Ok(same(left, right)),
                control,
                account,
            )?
        };
        state.labels = Some(MapLabels::Owned { labels, collisions });
        Ok(())
    }

    fn initialize_map_labels<Q>(
        index: usize,
        nodes: &[Node<'_>],
        states: &mut [RuntimeState<'_, '_, '_, Q>],
        roster: &[crate::plan::catalog::OwnedSeries<'_, Q>],
        selection: Option<&SelectionLabels<'_>>,
        compiled: &CompiledQuery,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError>
    where
        Q: QueryProvider,
    {
        if matches!(
            nodes[index].operation,
            Operation::Map(MapOperator::HistogramCall(_))
        ) {
            let input = nodes[index].children[0];
            let (inputs, current) = states.split_at_mut(index);
            let RuntimeState::Histogram(state) = &mut current[0] else {
                unreachable!("histogram runtime")
            };
            let rows = Self::current_descriptors(
                nodes, inputs, roster, selection, input, 0, control, account,
            )?;
            state.rebind(rows, control, account)?;
        } else {
            let (inputs, current) = states.split_at_mut(index);
            Self::rebind_map(
                nodes,
                inputs,
                &mut current[0],
                roster,
                selection,
                index,
                compiled,
                control,
                account,
            )?;
        }
        Ok(())
    }

    #[allow(clippy::too_many_arguments)]
    fn bind_input<Q>(
        nodes: &[Node<'_>],
        inputs: &mut [RuntimeState<'_, '_, '_, Q>],
        current: &mut RuntimeState<'_, '_, '_, Q>,
        index: usize,
        input: usize,
        bound: &mut usize,
        roster: &[crate::plan::catalog::OwnedSeries<'_, Q>],
        selection: Option<&SelectionLabels<'_>>,
        run: &mut FoldRun<'_>,
    ) -> Result<(), ExecutionError>
    where
        Q: QueryProvider,
    {
        let count = Self::cardinality(nodes, inputs, input);
        if count < *bound {
            return Err(ExecutionError::Internal);
        }
        if count == *bound {
            return Ok(());
        }
        match current {
            RuntimeState::Rule(state) => {
                let rows = Self::current_descriptors(
                    nodes,
                    inputs,
                    roster,
                    selection,
                    input,
                    *bound,
                    run.control,
                    run.account,
                )?;
                state.rebind(
                    rows,
                    run.control,
                    run.account,
                    &run.compiled.expression,
                    nodes[index].ast,
                )?;
            }
            RuntimeState::Histogram(state) => {
                let rows = Self::current_descriptors(
                    nodes,
                    inputs,
                    roster,
                    selection,
                    input,
                    *bound,
                    run.control,
                    run.account,
                )?;
                state.rebind(rows, run.control, run.account)?;
            }
            RuntimeState::Map(_) => {
                Self::rebind_map(
                    nodes,
                    inputs,
                    current,
                    roster,
                    selection,
                    index,
                    run.compiled,
                    run.control,
                    run.account,
                )?;
            }
            RuntimeState::ComputedAggregate(state) => {
                let rows = Self::current_descriptors(
                    nodes,
                    inputs,
                    roster,
                    selection,
                    input,
                    *bound,
                    run.control,
                    run.account,
                )?;
                state.rebind(rows, run)?;
            }
            RuntimeState::Selector(_)
            | RuntimeState::AggregateSelector(_)
            | RuntimeState::Direct(_)
            | RuntimeState::Clock(_)
            | RuntimeState::Smooth(_)
            | RuntimeState::Window(_)
            | RuntimeState::Stored(_)
            | RuntimeState::Aggregate(_)
            | RuntimeState::Binary(_)
            | RuntimeState::Subquery(_)
            | RuntimeState::ComputedWindow(_)
            | RuntimeState::Info(_)
            | RuntimeState::Absence(_)
            | RuntimeState::Scalar(_)
            | RuntimeState::Conversion(_)
            | RuntimeState::Empty => {}
        }
        *bound = count;
        Ok(())
    }

    fn bind_reached_literals(
        &mut self,
        compiled: &'q CompiledQuery,
        prepared: &Prepared<'_>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        // Outer calls validate their literals before expanding their child.
        for node in self.nodes.iter_mut().rev() {
            if node.prepare_label {
                node.label_operation =
                    Some(crate::functions::label_functions::LabelOperation::prepare(
                        &compiled.expression,
                        node.ast,
                        prepared,
                        account,
                        control,
                    )?);
                node.prepare_label = false;
            }
            if let Some(rule) = &mut node.rule {
                rule.bind_count(node.ast, compiled, prepared, control, account)?;
            }
        }
        Ok(())
    }

    fn prepare_resources<'r, Q: QueryProvider>(
        chains: &mut [Self],
        compiled: &'q CompiledQuery,
        prepared: &Prepared<'_>,
        catalog: &Catalog<'q, Q>,
        control: &Control,
        account: &'r QueryAccounting,
        resources: &mut AccountedVec<graph_run::ChainResources>,
        sync_order: &mut AccountedVec<usize>,
    ) -> Result<(), ExecutionError> {
        let mut pending = AccountedVec::new(account, MemoryKind::Workspace);
        // The arena normally has provider accounting order. A scalar source above
        // a structural child must report its provider deltas before that child.
        let reordered = chains
            .iter()
            .any(|g| g.arguments.is_some() && (g.binary.is_some() || g.subquery.is_some()));
        // A generic or rejected call can fail before its sibling is expanded.
        let defer_input = chains
            .iter()
            .any(|g| g.root_plan.matrix_call != MatrixCall::Window);
        pending.push((chains.len() - 1, defer_input, false, false));
        while let Some((id, deferred, private, visited)) = pending.pop() {
            if visited {
                sync_order.push(id);
                continue;
            }
            if reordered {
                pending.push((id, deferred, private, true));
            }
            let graph = &mut chains[id];
            resources.push(graph_run::ChainResources::new(account, private, id));
            if !deferred {
                graph.bind_reached_literals(compiled, prepared, control, account)?;
            }
            let deferred = deferred || graph.arguments.is_some();
            if let Some(binary) = &graph.binary {
                pending.push((binary.right, deferred, private, false));
                pending.push((binary.left, deferred, private, false));
            } else if let Some(subquery) = &graph.subquery {
                pending.push((subquery.child, deferred, private || !subquery.bare, false));
            } else if !deferred {
                Self::expand_input(
                    graph.nodes[0].operation.storage_input(),
                    &mut graph.selection_labels,
                    resources.last_mut().expect("chain resource"),
                    compiled,
                    prepared,
                    catalog,
                    control,
                    account,
                )?;
            }
            if let Some(arguments) = &graph.arguments {
                for arg in arguments.iter().rev() {
                    pending.push((arg.graph, true, private, false));
                }
            }
        }
        Ok(())
    }

    fn expand_input<Q: QueryProvider>(
        plan: Option<&Plan>,
        labels: &mut Option<SelectionLabels<'q>>,
        resource: &mut graph_run::ChainResources,
        compiled: &'q CompiledQuery,
        prepared: &Prepared<'_>,
        catalog: &Catalog<'q, Q>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        if resource.expanded {
            return Ok(());
        }
        resource.expanded = true;
        let Some(plan) = plan else {
            return Ok(());
        };
        if let Some(labels) = labels {
            if labels.selector_clock.is_none() {
                prepared.activate(prepared.evaluator_header(), control, account)?;
            }
            labels.calls =
                labels::prepare_calls(&labels.maps, compiled, prepared, account, control)?;
        }
        match catalog.expand(plan.selector, control, account) {
            Ok(notes) => {
                resource.notes = notes;
                Ok(())
            }
            Err(failure) => {
                resource.expansion_failed = true;
                resource.notes = failure.annotations;
                Err(failure.error.into())
            }
        }
    }

    fn finish_annotations(
        chains: &[Self],
        resources: &mut [graph_run::ChainResources],
        completed: bool,
        compiled: &CompiledQuery,
        control: Option<&Control>,
        account: &QueryAccounting,
        annotations: &mut Annotations,
    ) -> Result<(), ExecutionError> {
        let mut notes = AnnotationBuilder::new(account);
        let mut merge = |resource: &mut graph_run::ChainResources| {
            let child = std::mem::replace(&mut resource.notes, AnnotationBuilder::new(account));
            notes.merge(child, &compiled.expression.source, control, account)
        };
        if completed {
            for resource in resources {
                merge(resource)?;
            }
        } else if let Some(failed) = resources
            .iter()
            .position(|resource| resource.expansion_failed)
        {
            // Expansion carries its own warnings and those of the matrix call's earlier arguments.
            let chain = &chains[resources[failed].operand];
            if let Some(arguments) = &chain.arguments {
                for arg in arguments
                    .iter()
                    .filter(|arg| arg.before_input && arg.owner == 0)
                {
                    let subtree = chains[arg.graph].subtree_start..=arg.graph;
                    for resource in resources
                        .iter_mut()
                        .filter(|r| subtree.contains(&r.operand))
                    {
                        merge(resource)?;
                    }
                }
            }
            merge(&mut resources[failed])?;
        }
        *annotations = notes.finish();
        Ok(())
    }

    #[allow(clippy::too_many_arguments)]
    pub(super) fn run<Q: QueryProvider + 'q, S: OutputSink>(
        chains: &mut [Self],
        compiled: &'q CompiledQuery,
        catalog: &Catalog<'q, Q>,
        scope: EvaluationScope<'_>,
        control: &Control,
        account: &QueryAccounting,
        sink: &mut S,
        annotations: &mut Annotations,
    ) -> Result<(), ExecutionError> {
        let mut resources = AccountedVec::new(account, MemoryKind::Workspace);
        let count = chains.len();
        for index in 0..count {
            let (children, rest) = chains.split_at_mut(index);
            let chain = &mut rest[0];
            let nested = index + 1 < count;
            chain.bind_name_policies(children, compiled, nested);
            chain.bind_copies(
                children,
                scope.prepared,
                compiled.options.delayed_name_removal,
            );
            chain.bind_matrix_order(scope.prepared, compiled, nested, account);
            if let Some(subquery) = &chain.subquery
                && subquery.ring_capacity.is_some()
            {
                children[subquery.child].track_group_order();
            }
        }
        let mut sync_order = AccountedVec::new(account, MemoryKind::Workspace);
        let mut result = Self::prepare_resources(
            chains,
            compiled,
            scope.prepared,
            catalog,
            control,
            account,
            &mut resources,
            &mut sync_order,
        );
        let mut tables = AccountedVec::new(account, MemoryKind::Workspace);
        let mut completed_body = false;
        if result.is_ok() {
            for _ in 0..resources.len() {
                tables.push(graph_run::ChainTables::new(account));
            }
            result = graph_run::GraphRun::execute(
                chains,
                compiled,
                catalog,
                scope,
                control,
                account,
                &mut resources,
                &mut tables,
                &sync_order,
                &mut completed_body,
                sink,
            );
        }
        let annotation_result = Self::finish_annotations(
            chains,
            &mut resources,
            completed_body || result.is_ok(),
            compiled,
            result.is_ok().then_some(control),
            account,
            annotations,
        );
        match result {
            Err(error) => Err(error),
            Ok(()) => annotation_result,
        }
    }
}
