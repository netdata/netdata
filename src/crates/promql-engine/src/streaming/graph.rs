// SPDX-License-Identifier: GPL-3.0-or-later
//! Composable per-tick operators with ordinal-owned labels and no time-indexed storage.
use super::*;
use crate::{
    instant_select::ResumePoint,
    result::{OwnedLabels, OwnedValue},
    statistics::ValueParts,
    storage::LabelRef,
    streaming::{
        Row,
        selector::{SelectorPoint, SelectorValue},
    },
};

pub(super) enum TickValue {
    Selected(Option<ResumePoint<ValueParts>>),
    Computed(ValueParts),
}

impl TickValue {
    pub(super) fn owned(&self) -> &OwnedValue {
        match self {
            Self::Selected(point) => &point.as_ref().expect("selected tick value").parts().2.value,
            Self::Computed(value) => &value.value,
        }
    }

    pub(super) fn as_ref(&self) -> SampleValueRef<'_> {
        self.owned().as_ref()
    }
}

pub(super) struct TickSample {
    pub(super) ordinal: usize,
    pub(super) value: TickValue,
    source_time_ms: i64,
    source_start_time_ms: i64,
    drop_name: bool,
}

impl TickSample {
    pub(super) fn selected(ordinal: usize, point: ResumePoint<ValueParts>) -> Self {
        let (source_time_ms, source_start_time_ms, _) = point.parts();
        Self {
            ordinal,
            value: TickValue::Selected(Some(point)),
            source_time_ms,
            source_start_time_ms,
            drop_name: false,
        }
    }

    pub(super) fn synthetic_float(ordinal: usize, value: f64, time_ms: i64) -> Self {
        Self {
            ordinal,
            value: TickValue::Computed(ValueParts {
                value: OwnedValue::Float(value),
                float_samples: None,
            }),
            source_time_ms: time_ms,
            source_start_time_ms: 0,
            drop_name: false,
        }
    }

    pub(super) fn computed(sample: crate::evaluator::EvaluatedSample<'_>) -> Self {
        Self {
            ordinal: sample.ordinal,
            value: TickValue::Computed(ValueParts {
                value: sample.value,
                float_samples: sample.float_samples,
            }),
            source_time_ms: sample.source_time_ms,
            source_start_time_ms: sample.source_start_time_ms,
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

struct Node {
    ast: NodeId,
    input: Option<usize>,
    operation: Operation,
    projection: LabelProjection,
}

enum Operation {
    Selector(Plan),
    Aggregate,
    Map(Map),
    Absence,
}

pub(in crate::execution) struct Graph {
    nodes: AccountedVec<Node>,
    root: usize,
    map_grid: Grid,
    fixed: bool,
}

enum RuntimeState<'d, 'r, 'q, Q>
where
    Q: QueryProvider + 'q,
    crate::query_catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    Selector(group::SelectorState<'r, 'q, Q>),
    Aggregate(group::AggregateState<'d, 'r>),
    Map(MapState),
    Absence(AbsenceState),
}

impl<Q> RuntimeState<'_, '_, '_, Q>
where
    Q: QueryProvider,
{
    fn sync_resources(&mut self) {
        if let Self::Selector(state) = self {
            state.sync_resources();
        }
    }

    fn take_output(&mut self) -> TickVector {
        match self {
            Self::Selector(state) => state.output.take().expect("produced selector vector"),
            Self::Aggregate(state) => state.output.take().expect("produced aggregate vector"),
            Self::Map(_) => unreachable!("maps transform their input vector"),
            Self::Absence(state) => state.output.take().expect("produced absence vector"),
        }
    }

    fn restore_output(&mut self, output: TickVector) {
        match self {
            Self::Selector(state) => state.output = Some(output),
            Self::Aggregate(state) => state.output = Some(output),
            Self::Map(_) => unreachable!("maps transform their input vector"),
            Self::Absence(state) => state.output = Some(output),
        }
    }
}

pub(super) struct CollisionState {
    by_ordinal: AccountedVec<usize>,
    seen: AccountedVec<(usize, usize)>,
    classes: usize,
}

impl CollisionState {
    pub(super) fn new<'a>(
        count: usize,
        mut labels: impl FnMut(usize) -> &'a OwnedLabels,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Self, ExecutionError> {
        let workspace = AllocationContext::new(account, MemoryKind::Workspace);
        let mut hashes = AccountedVec::with_capacity_in(count, Some(&workspace));
        for ordinal in 0..count {
            hashes.push(crate::label_hash::full(labels(ordinal), control, account)?);
        }
        let mut by_ordinal = AccountedVec::with_capacity_in(count, Some(&workspace));
        for _ in 0..count {
            by_ordinal.push(usize::MAX);
        }
        let mut positions = crate::position_index::PositionIndex::new(account);
        let mut classes: usize = 0;
        for ordinal in 0..count {
            let hash = hashes[ordinal];
            if let Some(prior) = positions.find(
                hash,
                |prior| Ok(labels(ordinal).same(labels(prior))),
                control,
                account,
            )? {
                let class = if by_ordinal[prior] == usize::MAX {
                    let class = classes;
                    classes = classes.checked_add(1).expect("collision class overflow");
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
        Ok(Self {
            by_ordinal,
            seen: AccountedVec::new(account, MemoryKind::Workspace),
            classes,
        })
    }

    pub(super) fn check<'a>(
        &mut self,
        vector: &TickVector,
        labels: impl Fn(usize) -> &'a OwnedLabels,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        if self.classes == 0 {
            return Ok(());
        }
        self.seen.clear();
        for sample in &vector.samples {
            let class = self.by_ordinal[sample.ordinal];
            if class == usize::MAX {
                continue;
            }
            for &(prior_class, prior) in &self.seen {
                control.check()?;
                account.work(1);
                if class == prior_class && labels(sample.ordinal).same(labels(prior)) {
                    // Match the evaluator's completed-comparison cancellation boundary.
                    control.check()?;
                    return Err(EvaluationError::Invalid(
                        "vector cannot contain metrics with the same labelset",
                    )
                    .into());
                }
            }
            self.seen.push((class, sample.ordinal));
        }
        Ok(())
    }
}

enum MapLabels {
    Forward,
    Owned {
        labels: AccountedVec<OwnedLabels>,
        collisions: CollisionState,
    },
}

struct MapState {
    fixed: bool,
    fixed_complete: bool,
    labels: Option<MapLabels>,
}

impl MapState {
    fn new(fixed: bool) -> Self {
        Self {
            fixed,
            fixed_complete: false,
            labels: None,
        }
    }

    fn evaluate(
        &mut self,
        projection: LabelProjection,
        input: &mut TickVector,
        time: i64,
        effects: &mut MapEffects<'_>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        // Admission excludes dynamic operands, so fixed maps compute once and then repeat.
        if self.fixed && self.fixed_complete {
            input.set_computed_time(time);
            return Ok(());
        }
        let mut retained = 0;
        for index in 0..input.samples.len() {
            let sample = &mut input.samples[index];
            let point = SelectorPoint {
                time_ms: sample.source_time_ms,
                start_time_ms: sample.source_start_time_ms,
                value: SelectorValue::Borrowed(sample.value.as_ref()),
            };
            let mapped =
                effects.apply(point, time, sample.ordinal, |_| Ok(Bytes::Borrowed(&[])))?;
            match mapped {
                Some(SelectorValue::Owned(value)) => {
                    sample.value = TickValue::Computed(value);
                    sample.source_time_ms = time;
                    sample.source_start_time_ms = 0;
                    sample.drop_name = projection != LabelProjection::All;
                    if retained != index {
                        input.samples.swap(retained, index);
                    }
                    retained += 1;
                }
                Some(SelectorValue::Borrowed(_)) => {
                    unreachable!("raw scalar maps own their results")
                }
                None => {}
            }
        }
        input.samples.truncate(retained);
        input.set_computed_time(time);
        if let Some(MapLabels::Owned { labels, collisions }) = &mut self.labels {
            collisions.check(input, |ordinal| &labels[ordinal], control, account)?;
        }
        self.fixed_complete = self.fixed;
        Ok(())
    }
}

struct AbsenceState {
    labels: OwnedLabels,
    output: Option<TickVector>,
    _sample: crate::statistics::OwnedSamples,
}

impl AbsenceState {
    fn new(
        argument: NodeId,
        compiled: &CompiledQuery,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Self, ExecutionError> {
        let labels = crate::absence::labels(&compiled.expression, argument, account, control)?;
        Ok(Self {
            labels,
            output: Some(TickVector::with_capacity(0, 1, account)),
            _sample: crate::statistics::OwnedSamples::new(account, 1),
        })
    }

    fn evaluate(&mut self, input: &TickVector, time: i64) -> &mut TickVector {
        let output = self.output.as_mut().expect("absence vector");
        output.samples.clear();
        if input.samples.is_empty() {
            output
                .samples
                .push(TickSample::synthetic_float(0, 1.0, time));
        }
        output.set_computed_time(time);
        output
    }
}

impl Graph {
    pub(super) fn raw(
        plan: Plan,
        maps: AccountedVec<(NodeId, Map)>,
        map_grid: Grid,
        delayed: bool,
        root_ast: NodeId,
        account: &QueryAccounting,
    ) -> Self {
        let fixed = plan.fixed.is_some();
        let absence = match plan.root {
            SeriesRoot::Absent(argument) => Some(argument),
            _ => None,
        };
        let aggregate = plan.aggregate.expect("raw aggregate");
        let mut nodes = AccountedVec::new(account, MemoryKind::Workspace);
        nodes.push(Node {
            ast: plan.selector,
            input: None,
            operation: Operation::Selector(plan),
            projection: LabelProjection::All,
        });
        nodes.push(Node {
            ast: aggregate,
            input: Some(0),
            operation: Operation::Aggregate,
            projection: LabelProjection::All,
        });
        let mut parent = 1;
        for (ast, map) in maps.into_iter().rev() {
            let projection = map.projects(nodes[parent].projection);
            nodes.push(Node {
                ast,
                input: Some(parent),
                operation: Operation::Map(map),
                projection,
            });
            parent += 1;
        }
        if absence.is_some() {
            nodes.push(Node {
                ast: root_ast,
                input: Some(parent),
                operation: Operation::Absence,
                projection: LabelProjection::All,
            });
            parent += 1;
        }
        if delayed && nodes[parent].projection == LabelProjection::DropName {
            nodes[parent].projection = LabelProjection::DropReserved;
        }
        Self {
            nodes,
            root: parent,
            map_grid,
            fixed,
        }
    }

    #[allow(clippy::too_many_arguments)]
    fn evaluate<'s, Q>(
        nodes: &[Node],
        states: &'s mut [RuntimeState<'_, '_, '_, Q>],
        membership: &[group::Membership<'_>],
        effects: &mut [Option<MapEffects<'_>>],
        index: usize,
        time: i64,
        run: &mut FoldRun<'_>,
        row: &mut Row,
    ) -> Result<(usize, &'s mut TickVector), ExecutionError>
    where
        Q: QueryProvider,
    {
        let (inputs, current) = states.split_at_mut(index);
        let input = nodes[index]
            .input
            .map(|input| Self::evaluate(nodes, inputs, membership, effects, input, time, run, row));
        let current = &mut current[0];
        let input = input.transpose()?;
        match (&nodes[index].operation, current) {
            (Operation::Selector(plan), RuntimeState::Selector(state)) => state
                .evaluate(plan, membership, time, run, row)
                .map(|output| (index, output)),
            (Operation::Aggregate, RuntimeState::Aggregate(state)) => {
                let (_, input) = input.expect("aggregate input");
                state
                    .evaluate(input, time, run, row)
                    .map(|output| (index, output))
            }
            (Operation::Map(_), RuntimeState::Map(state)) => {
                let (owner, input) = input.expect("map input");
                state.evaluate(
                    nodes[index].projection,
                    input,
                    time,
                    effects[index].as_mut().expect("prepared map effects"),
                    run.control,
                    run.account,
                )?;
                Ok((owner, input))
            }
            (Operation::Absence, RuntimeState::Absence(state)) => {
                let (_, input) = input.expect("absence input");
                Ok((index, state.evaluate(input, time)))
            }
            _ => unreachable!("graph operation and runtime node differ"),
        }
    }

    fn cardinality<Q>(nodes: &[Node], states: &[RuntimeState<'_, '_, '_, Q>], index: usize) -> usize
    where
        Q: QueryProvider,
    {
        match &states[index] {
            RuntimeState::Selector(state) => state.len(),
            RuntimeState::Aggregate(state) => state.len(),
            RuntimeState::Absence(_) => 1,
            RuntimeState::Map(state) => {
                match state.labels.as_ref().expect("initialized map labels") {
                    MapLabels::Forward => {
                        Self::cardinality(nodes, states, nodes[index].input.expect("map input"))
                    }
                    MapLabels::Owned { labels, .. } => labels.len(),
                }
            }
        }
    }

    fn labels<'a, Q>(
        nodes: &[Node],
        states: &'a [RuntimeState<'_, '_, '_, Q>],
        roster: &'a [crate::query_catalog::OwnedSeries<'_, Q>],
        index: usize,
        ordinal: usize,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<AccountedVec<LabelRef<'a>>, ExecutionError>
    where
        Q: QueryProvider,
    {
        match (&nodes[index].operation, &states[index]) {
            (Operation::Selector(plan), RuntimeState::Selector(_)) => {
                projected_labels(&roster[ordinal].value, plan.projection, control, account)
                    .map(|(_, labels)| labels)
                    .map_err(Into::into)
            }
            (Operation::Aggregate, RuntimeState::Aggregate(state)) => state.descriptors[ordinal]
                .labels
                .views_checked(account, control)
                .map_err(Into::into),
            (Operation::Map(_), RuntimeState::Map(state)) => {
                match state.labels.as_ref().expect("initialized map labels") {
                    MapLabels::Forward => Self::labels(
                        nodes,
                        states,
                        roster,
                        nodes[index].input.expect("map input"),
                        ordinal,
                        control,
                        account,
                    ),
                    MapLabels::Owned { labels, .. } => labels[ordinal]
                        .views_checked(account, control)
                        .map_err(Into::into),
                }
            }
            (Operation::Absence, RuntimeState::Absence(state)) => state
                .labels
                .views_checked(account, control)
                .map_err(Into::into),
            _ => unreachable!("graph operation and runtime node differ"),
        }
    }

    fn initialize_labels<Q>(
        &self,
        states: &mut [RuntimeState<'_, '_, '_, Q>],
        roster: &[crate::query_catalog::OwnedSeries<'_, Q>],
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError>
    where
        Q: QueryProvider,
    {
        for index in 0..self.nodes.len() {
            if !matches!(self.nodes[index].operation, Operation::Map(_)) {
                continue;
            }
            let input = self.nodes[index].input.expect("map input");
            let (inputs, current) = states.split_at_mut(index);
            let RuntimeState::Map(state) = &mut current[0] else {
                unreachable!("map runtime")
            };
            if self.nodes[index].projection == self.nodes[input].projection {
                state.labels = Some(MapLabels::Forward);
                continue;
            }
            let count = Self::cardinality(&self.nodes, inputs, input);
            let workspace = AllocationContext::new(account, MemoryKind::Workspace);
            let mut labels = AccountedVec::<OwnedLabels>::with_capacity_in(count, Some(&workspace));
            for ordinal in 0..count {
                let child = Self::labels(
                    &self.nodes,
                    inputs,
                    roster,
                    input,
                    ordinal,
                    control,
                    account,
                )?;
                let mut output = OwnedLabels::copy_from_checked(
                    &child,
                    account,
                    MemoryKind::Workspace,
                    control,
                )?;
                crate::evaluator::drop_reserved(
                    &mut output,
                    self.nodes[index].projection == LabelProjection::DropName,
                    account,
                    control,
                )?;
                labels.push(output);
            }
            let collisions =
                CollisionState::new(labels.len(), |ordinal| &labels[ordinal], control, account)?;
            state.labels = Some(MapLabels::Owned { labels, collisions });
        }
        Ok(())
    }

    #[allow(clippy::too_many_arguments)]
    pub(super) fn run<Q: QueryProvider, S: OutputSink>(
        &mut self,
        compiled: &CompiledQuery,
        catalog: &Catalog<'_, Q>,
        scope: EvaluationScope<'_>,
        control: &Control,
        account: &QueryAccounting,
        sink: &mut S,
        annotations: &mut Annotations,
    ) -> Result<(), ExecutionError> {
        let Operation::Selector(plan) = &self.nodes[0].operation else {
            unreachable!("graph selector leaf")
        };
        scope
            .prepared
            .activate(scope.prepared.evaluator_header(), control, account)?;
        let mut notes = catalog
            .expand(plan.selector, control, account)
            .map_err(|failure| {
                *annotations = failure.annotations.finish();
                failure.error
            })?;
        let result = (|| {
            let progress = PrimaryProgress::new(account, 0, !self.fixed);
            let mut run = FoldRun {
                plan,
                compiled,
                scope,
                progress: &progress,
                notes: &mut notes,
                map_effects: MapEffects::new_request(
                    &[],
                    compiled,
                    scope.prepared,
                    plan.map_grid,
                    control,
                    account,
                )?,
                control,
                account,
                work: WindowWork::default(),
            };
            catalog.with_roster(plan.selector, |roster| -> Result<(), ExecutionError> {
                if roster.is_empty() && plan.root.absence().is_none() {
                    return Ok(());
                }
                let (mut descriptors, members, membership) = plan
                    .prepare_group_members::<group::RawSelector, Q>(
                        plan.aggregate.expect("raw aggregate"),
                        roster,
                        &mut run,
                        (),
                    )?;
                // Final aggregate identities discard empty values once, before any cursor opens.
                for descriptor in &mut *descriptors {
                    descriptor.labels.reset_checked(account, control)?;
                }
                let mut members = Some(members);
                let mut states = AccountedVec::<RuntimeState<'_, '_, '_, Q>>::new(
                    account,
                    MemoryKind::Workspace,
                );
                for node in &self.nodes {
                    let state = match &node.operation {
                        Operation::Selector(_) => {
                            RuntimeState::Selector(group::SelectorState::new(
                                roster,
                                &mut run,
                                members.take().expect("one selector runtime"),
                            ))
                        }
                        Operation::Aggregate => {
                            RuntimeState::Aggregate(group::AggregateState::new(
                                node.ast,
                                self.fixed,
                                &descriptors,
                                &membership,
                                &mut run,
                            )?)
                        }
                        Operation::Map(_) => RuntimeState::Map(MapState::new(self.fixed)),
                        Operation::Absence => RuntimeState::Absence(AbsenceState::new(
                            plan.root.absence().expect("absence argument"),
                            compiled,
                            control,
                            account,
                        )?),
                    };
                    states.push(state);
                }
                let mut effects = AccountedVec::new(account, MemoryKind::Workspace);
                for node in &self.nodes {
                    let effect = match &node.operation {
                        Operation::Map(map) => Some(MapEffects::new_request(
                            std::slice::from_ref(map),
                            compiled,
                            scope.prepared,
                            self.map_grid,
                            control,
                            account,
                        )?),
                        _ => None,
                    };
                    effects.push(effect);
                }
                self.initialize_labels(&mut states, roster, control, account)?;
                for state in &mut *states {
                    if let RuntimeState::Selector(state) = state {
                        state.open_readers(
                            plan,
                            roster,
                            scope.data_bounds,
                            account,
                            &membership,
                            &mut run,
                        )?;
                    }
                }
                let mut tick = Some(plan.first);
                while let Some(time) = tick {
                    let mut row = Row::new(control, account);
                    row.begin()?;
                    let tick_result = (|| {
                        let (owner, _) = Self::evaluate(
                            &self.nodes,
                            &mut states,
                            &membership,
                            &mut effects,
                            self.root,
                            time,
                            &mut run,
                            &mut row,
                        )?;
                        if self.fixed {
                            let index = (time - plan.first) / plan.schedule.step_ms;
                            scope.prepared.statistics_index(
                                self.nodes[self.root].ast,
                                index,
                                control,
                                account,
                            )?;
                        }
                        let mut vector = states[owner].take_output();
                        let publish = (|| {
                            for sample in &mut vector.samples {
                                let labels = Self::labels(
                                    &self.nodes,
                                    &states,
                                    roster,
                                    self.root,
                                    sample.ordinal,
                                    control,
                                    account,
                                )?;
                                scheduled_output::emit_point(
                                    sink,
                                    sample.ordinal,
                                    &labels,
                                    SampleRef {
                                        time_ms: vector.time_ms,
                                        start_time_ms: 0,
                                        value: sample.value.as_ref(),
                                    },
                                    control,
                                    account,
                                )?;
                                account.output(1);
                            }
                            Ok::<(), ExecutionError>(())
                        })();
                        states[owner].restore_output(vector);
                        publish
                    })();
                    for state in &mut *states {
                        state.sync_resources();
                    }
                    row.end();
                    tick_result?;
                    tick = time
                        .checked_add(plan.schedule.step_ms)
                        .filter(|next| *next <= plan.last);
                }
                for effect in effects {
                    if let Some(effect) = effect {
                        effect.finish(run.notes)?;
                    }
                }
                Ok(())
            })?;
            if self.fixed {
                account.queryable_samples(crate::statistics::repeated_units(
                    progress.units(),
                    plan.fixed.expect("fixed graph").copies,
                    account,
                ));
            }
            catalog.query().forward_range_work(
                run.work.folds,
                run.work.max_windows,
                run.work.max_resets,
            );
            run.map_effects.finish(run.notes)
        })();
        // Raw aggregation has no rewritten-label path; the outer wrapper clears provider-read notes.
        *annotations = notes.finish();
        result
    }
}
