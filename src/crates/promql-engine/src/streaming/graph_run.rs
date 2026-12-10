// SPDX-License-Identifier: GPL-3.0-or-later
//! Per-chain runtime shared by the root graph and recursive Binary children.
use super::*;
#[path = "binary.rs"]
pub(crate) mod binary;
pub(crate) use binary::BinaryState;

pub(in crate::execution) struct ChainResources<'r> {
    progress: PrimaryProgress<'r>,
    pub(super) notes: AnnotationBuilder,
}

pub(in crate::execution) struct ChainTables<'r> {
    descriptor_nodes: AccountedVec<Option<AccountedVec<crate::evaluator_roster::GroupDescriptor>>>,
    membership_nodes: AccountedVec<Option<AccountedVec<group::Membership<'r>>>>,
}

impl<'r> ChainResources<'r> {
    pub(in crate::execution) fn new(graph: &Graph<'_>, account: &'r QueryAccounting) -> Self {
        Self {
            progress: PrimaryProgress::new(
                account,
                0,
                !graph.fixed && graph.root_plan.outer.is_none(),
            ),
            notes: AnnotationBuilder::new(account),
        }
    }
}

impl<'r> ChainTables<'r> {
    pub(in crate::execution) fn new(account: &QueryAccounting) -> Self {
        Self {
            descriptor_nodes: AccountedVec::new(account, MemoryKind::Workspace),
            membership_nodes: AccountedVec::new(account, MemoryKind::Workspace),
        }
    }
}

pub(in crate::execution) struct GraphRun<'r, 'q, Q>
where
    Q: QueryProvider + 'q,
    crate::query_catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    run: FoldRun<'r>,
    catalog: &'r Catalog<'q, Q>,
    roster: &'r [crate::query_catalog::OwnedSeries<'q, Q>],
    membership_nodes: &'r AccountedVec<Option<AccountedVec<group::Membership<'r>>>>,
    nodes: &'r [Node<'q>],
    selection: Option<&'r SelectionLabels<'q>>,
    root: usize,
    map_grid: Grid,
    fixed: bool,
    states: AccountedVec<RuntimeState<'r, 'r, 'q, Q>>,
    effects: AccountedVec<Option<MapEffects<'r>>>,
    bound: AccountedVec<usize>,
    outer: Option<subquery::Consumer<'r>>,
    outer_positions: AccountedVec<usize>,
    skip: bool,
    complete: Option<i64>,
    has_binary: bool,
}

impl<'r, 'q, Q> GraphRun<'r, 'q, Q>
where
    Q: QueryProvider + 'q,
    crate::query_catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    pub(in crate::execution) fn new<'a>(
        graph: &'r mut Graph<'q>,
        compiled: &'r CompiledQuery,
        catalog: &'r Catalog<'q, Q>,
        scope: EvaluationScope<'r>,
        control: &'r Control,
        account: &'r QueryAccounting,
        resources: &mut std::slice::IterMut<'r, ChainResources<'a>>,
        tables: &mut std::slice::IterMut<'r, ChainTables<'r>>,
        rosters: &mut std::slice::Iter<'r, crate::query_catalog::RosterView<'r, 'q, Q>>,
        nested: bool,
    ) -> Result<Self, ExecutionError>
    where
        'a: 'r,
    {
        let Graph {
            nodes,
            root,
            map_grid,
            fixed,
            root_plan: plan,
            binary,
            subquery,
            selection_labels,
        } = graph;
        let has_binary = binary.is_some();
        let has_subquery = subquery.is_some();
        let ChainResources { progress, notes } =
            resources.next().expect("one resource owner per graph");
        let ChainTables {
            descriptor_nodes,
            membership_nodes,
        } = tables.next().expect("one table owner per graph");
        let roster: &'r [crate::query_catalog::OwnedSeries<'q, Q>] = if has_binary || has_subquery {
            &[]
        } else {
            &**rosters.next().expect("one roster view per direct graph")
        };
        scope
            .prepared
            .activate(scope.prepared.evaluator_header(), control, account)?;
        let mut run = FoldRun {
            plan,
            compiled,
            scope,
            progress,
            notes,
            map_effects: MapEffects::new_request(
                &plan.maps,
                compiled,
                scope.prepared,
                plan.map_grid,
                control,
                account,
            )?,
            control,
            account,
            work: WindowWork::default(),
            rank_bits: AccountedVec::new(account, MemoryKind::Workspace),
        };
        if let Some(selection) = selection_labels.as_ref() {
            selection.preflight(
                compiled,
                scope.prepared,
                catalog,
                plan.selector,
                control,
                account,
            )?;
        }
        let mut states = AccountedVec::new(account, MemoryKind::Workspace);
        let mut effects = AccountedVec::new(account, MemoryKind::Workspace);
        let mut bound = AccountedVec::new(account, MemoryKind::Workspace);
        let mut outer = None;
        let mut outer_positions = AccountedVec::new(account, MemoryKind::Workspace);
        let mut skip = false;
        {
            let produces_on_empty = nodes.iter().any(|node| {
                matches!(
                    node.operation,
                    Operation::Absence
                        | Operation::ToScalar
                        | Operation::Rule
                        | Operation::Map(MapOperator::HistogramCall(_))
                )
            });
            if !has_binary && !has_subquery && !nested && roster.is_empty() && !produces_on_empty {
                skip = true;
            } else {
                let mut members = None;
                let mut window_members = None;
                for index in 0..nodes.len() {
                    match &nodes[index].operation {
                        Operation::Selector(spec)
                            if spec.direct.is_none()
                                && (plan.aggregate.is_none()
                                    || nodes.iter().any(|parent| {
                                        matches!(parent.operation, Operation::Map(_))
                                            && parent
                                                .children
                                                .first()
                                                .is_some_and(|child| *child == index)
                                    })) =>
                        {
                            debug_assert!(
                                nodes[index].children.is_empty(),
                                "selector must remain a leaf"
                            );
                            let (selected, membership) =
                                plan.prepare_selector_members::<Q>(&roster, &mut run)?;
                            members = Some(selected);
                            nodes[index].metadata = Some(0);
                            descriptor_nodes.push(None);
                            membership_nodes.push(Some(membership));
                        }
                        Operation::Window(spec)
                            if !spec.computed
                                && spec.smooth.is_none()
                                && plan.aggregate.is_none() =>
                        {
                            let operator = match spec.plan.operator {
                                Operator::Window(operator) => operator,
                                Operator::Numeric(_) => WindowOperator::Present,
                                _ => unreachable!("graph window leaf"),
                            };
                            let (selected, membership) =
                                plan.prepare_window_members::<Q>(&roster, &mut run, operator)?;
                            window_members = Some(selected);
                            nodes[index].metadata = Some(0);
                            descriptor_nodes.push(None);
                            membership_nodes.push(Some(membership));
                        }
                        Operation::Selector(_) | Operation::Window(_) => {
                            descriptor_nodes.push(None);
                            membership_nodes.push(None);
                        }
                        Operation::Rule
                            if matches!(
                                nodes[nodes[index].children[0]].operation,
                                Operation::Selector(_) | Operation::Window(_)
                            ) =>
                        {
                            let input = nodes[index].children[0];
                            let membership = match &nodes[input].operation {
                                Operation::Selector(_) => {
                                    let (selected, membership) =
                                        plan.prepare_selector_members::<Q>(&roster, &mut run)?;
                                    members = Some(selected);
                                    membership
                                }
                                Operation::Window(leaf) => {
                                    let Operator::Window(operator) = leaf.plan.operator else {
                                        unreachable!("window leaf")
                                    };
                                    let (selected, membership) = plan
                                        .prepare_window_members::<Q>(&roster, &mut run, operator)?;
                                    window_members = Some(selected);
                                    membership
                                }
                                _ => unreachable!("direct rule leaf"),
                            };
                            nodes[input].metadata = Some(index);
                            descriptor_nodes.push(None);
                            membership_nodes.push(Some(membership));
                        }
                        Operation::Aggregate => {
                            let input = nodes[index].children[0];
                            let direct = matches!(
                                nodes[input].operation,
                                Operation::Selector(_) | Operation::Window(_)
                            );
                            let (mut descriptors, membership) = if direct {
                                match &nodes[input].operation {
                                    Operation::Selector(_) => {
                                        let (descriptors, selected, membership) =
                                            plan.prepare_group_members::<group::RawSelector, Q>(
                                                nodes[index].ast,
                                                &roster,
                                                &mut run,
                                                (),
                                            )?;
                                        members = Some(selected);
                                        (descriptors, membership)
                                    }
                                    Operation::Window(leaf) => {
                                        let Operator::Window(operator) = leaf.plan.operator else {
                                            unreachable!("window leaf")
                                        };
                                        let (descriptors, selected, membership) =
                                            plan.prepare_group_members::<group::WindowInput, Q>(
                                                nodes[index].ast,
                                                &roster,
                                                &mut run,
                                                operator,
                                            )?;
                                        window_members = Some(selected);
                                        (descriptors, membership)
                                    }
                                    _ => unreachable!("direct aggregate leaf"),
                                }
                            } else if let Some(children) = descriptor_nodes[input].as_deref() {
                                plan.prepare_computed_group_members(
                                    nodes[index].ast,
                                    children,
                                    &mut run,
                                )?
                            } else {
                                nodes[index].metadata = None;
                                descriptor_nodes.push(None);
                                membership_nodes.push(None);
                                continue;
                            };
                            if direct {
                                for descriptor in &mut *descriptors {
                                    descriptor.labels.reset_checked(account, control)?;
                                }
                                nodes[input].metadata = Some(index);
                            }
                            nodes[index].metadata = Some(index);
                            descriptor_nodes.push(Some(descriptors));
                            membership_nodes.push(Some(membership));
                        }
                        _ => {
                            descriptor_nodes.push(None);
                            membership_nodes.push(None);
                        }
                    }
                }
                let mut rule_specs = AccountedVec::new(account, MemoryKind::Workspace);
                for node in nodes.iter_mut() {
                    rule_specs.push(node.rule.take());
                }
                let mut binary = match binary {
                    Some(spec) => Some(&mut **spec),
                    None => None,
                };
                let mut subquery = match subquery {
                    Some(spec) => Some(&mut **spec),
                    None => None,
                };
                for (index, node) in nodes.iter().enumerate() {
                    let state = match &node.operation {
                        Operation::Selector(spec) => {
                            let histogram_input = nodes.iter().any(|parent| {
                                matches!(
                                    parent.operation,
                                    Operation::Map(MapOperator::HistogramCall(_))
                                ) && parent.children.first().is_some_and(|child| *child == index)
                            });
                            let deferred_map_input = compiled.options.delayed_name_removal
                                && map_grid.start_ms == map_grid.end_ms
                                && nodes.iter().any(|parent| {
                                    matches!(parent.operation, Operation::Map(_))
                                        && parent
                                            .children
                                            .first()
                                            .is_some_and(|child| *child == index)
                                });
                            match &spec.direct {
                                Some(direct) => match direct.kind {
                                    super::graph::DirectKind::Values => {
                                        RuntimeState::Direct(group::DirectState::new(
                                            &roster, direct, &spec.plan, &mut run,
                                        )?)
                                    }
                                    super::graph::DirectKind::Clock => {
                                        RuntimeState::Clock(group::ClockState::new(
                                            &roster, direct, &spec.plan, &mut run,
                                        )?)
                                    }
                                },
                                None => RuntimeState::Selector(group::SelectorState::new(
                                    &roster,
                                    &mut run,
                                    members.take().expect("one selector runtime"),
                                    !(histogram_input || deferred_map_input),
                                )?),
                            }
                        }
                        Operation::Window(spec) => {
                            if spec.computed {
                                RuntimeState::ComputedWindow(subquery::ComputedWindowState::new(
                                    spec, account,
                                ))
                            } else if let Some(smooth) = &spec.smooth {
                                RuntimeState::Smooth(group::SmoothState::new(
                                    &roster, smooth, &spec.plan, &mut run,
                                )?)
                            } else {
                                RuntimeState::Window(group::WindowState::new(
                                    &roster,
                                    window_members.take().expect("one window runtime"),
                                    &spec,
                                    &mut run,
                                )?)
                            }
                        }
                        Operation::Aggregate => {
                            if let Some(descriptors) = descriptor_nodes[index].as_deref() {
                                RuntimeState::Aggregate(group::AggregateState::new(
                                    node.ast,
                                    node.fixed,
                                    descriptors,
                                    membership_nodes[index]
                                        .as_deref()
                                        .expect("aggregate membership"),
                                    &mut run,
                                )?)
                            } else {
                                RuntimeState::ComputedAggregate(group::ComputedAggregateState::new(
                                    node.ast, node.fixed, account,
                                ))
                            }
                        }
                        Operation::Rule => {
                            let rows = Graph::current_descriptors(
                                &nodes,
                                &mut states,
                                &roster,
                                selection_labels.as_ref(),
                                node.children[0],
                                0,
                                nodes[node.children[0]].projection != LabelProjection::All,
                                control,
                                account,
                            )?;
                            RuntimeState::Rule(rules::State::new(
                                rule_specs[index].take().expect("rule specification"),
                                rows,
                                node.fixed,
                                control,
                                account,
                                &compiled.expression,
                                node.ast,
                            )?)
                        }
                        Operation::Map(MapOperator::HistogramCall(_)) => {
                            RuntimeState::Histogram(HistogramState::new(
                                node.histogram.as_ref().expect("histogram specification"),
                                0,
                                node.fixed,
                                account,
                            ))
                        }
                        Operation::Map(_) => RuntimeState::Map(MapState::new(
                            node.fixed,
                            compiled.options.delayed_name_removal
                                && map_grid.start_ms == map_grid.end_ms,
                            account,
                        )),
                        Operation::Subquery => {
                            RuntimeState::Subquery(subquery::SubqueryState::new(
                                subquery.take().expect("subquery specification"),
                                compiled,
                                catalog,
                                scope,
                                control,
                                account,
                                resources,
                                tables,
                                rosters,
                            )?)
                        }
                        Operation::Binary => RuntimeState::Binary(BinaryState::new(
                            binary.take().expect("binary specification"),
                            compiled,
                            catalog,
                            scope,
                            control,
                            account,
                            resources,
                            tables,
                            rosters,
                        )?),
                        Operation::Absence => RuntimeState::Absence(AbsenceState::new(
                            plan.root.absence().expect("absence argument"),
                            compiled,
                            control,
                            account,
                        )?),
                        Operation::Scalar(plan) => RuntimeState::Scalar(plan.clone()),
                        Operation::ToScalar | Operation::ToVector => {
                            RuntimeState::Conversion(ConversionState::new(account))
                        }
                    };
                    states.push(state);
                }
                Graph::initialize_labels(
                    nodes,
                    &mut states,
                    &roster,
                    selection_labels.as_ref(),
                    compiled,
                    control,
                    account,
                )?;
                for node in nodes.iter() {
                    let effect = match &node.operation {
                        Operation::Map(MapOperator::Value(map)) => {
                            let mut effect = MapEffects::new_graph_request(
                                std::slice::from_ref(map),
                                compiled,
                                *map_grid,
                                control,
                                account,
                            );
                            let members = Graph::cardinality(&nodes, &states, node.children[0]);
                            if !node.fixed
                                && members == 1
                                && matches!(
                                    nodes[node.children[0]].operation,
                                    Operation::Selector(_)
                                )
                            {
                                effect.prepare_moving_trim(members, false)?;
                            }
                            Some(effect)
                        }
                        Operation::Map(_) => Some(MapEffects::new_request(
                            &[],
                            compiled,
                            scope.prepared,
                            *map_grid,
                            control,
                            account,
                        )?),
                        _ => None,
                    };
                    effects.push(effect);
                }
                for node in nodes.iter() {
                    if let Operation::Map(MapOperator::Value(map)) = &node.operation {
                        maps::check_histogram_roster(
                            std::slice::from_ref(map),
                            catalog,
                            plan.selector,
                            control,
                            account,
                        )?;
                    }
                }
                for index in 0..nodes.len() {
                    let initial = match &states[index] {
                        RuntimeState::ComputedAggregate(_) => 0,
                        _ => nodes[index]
                            .children
                            .first()
                            .map_or(0, |input| Graph::cardinality(&nodes, &states, *input)),
                    };
                    bound.push(initial);
                }
                outer = plan.outer.map(|spec| {
                    spec.open_dynamic(
                        TimeBounds {
                            start_ms: plan.first,
                            end_ms: plan.last,
                        },
                        scope,
                        control,
                        account,
                    )
                });
                outer_positions = AccountedVec::new(account, MemoryKind::Workspace);
                if !has_binary && !has_subquery {
                    let selector_membership = nodes[0].metadata.map(|metadata| {
                        membership_nodes[metadata]
                            .as_deref()
                            .expect("selector membership table")
                    });
                    for state in &mut *states {
                        match state {
                            RuntimeState::Selector(state) => state.open_readers(
                                &plan,
                                &roster,
                                scope.data_bounds,
                                account,
                                selector_membership.expect("raw selector membership"),
                                &mut run,
                            )?,
                            RuntimeState::Direct(state) => {
                                state.open_readers(&roster, catalog, &mut run)?
                            }
                            RuntimeState::Clock(state) => {
                                state.open_readers(&roster, catalog, &mut run)?
                            }
                            RuntimeState::Smooth(state) => state.open_readers(&mut run)?,
                            RuntimeState::Window(state) => {
                                let bounds = TimeBounds {
                                    start_ms: (plan.first - plan.schedule.width + 1)
                                        .max(scope.data_bounds.start_ms),
                                    end_ms: scope.data_bounds.end_ms,
                                };
                                state.open_readers(
                                    &plan,
                                    &roster,
                                    bounds,
                                    account,
                                    selector_membership.expect("raw window membership"),
                                    &mut run,
                                )?;
                            }
                            _ => {}
                        }
                    }
                }
            }
        }
        Ok(Self {
            run,
            catalog,
            roster,
            nodes: &**nodes,
            selection: selection_labels.as_ref(),
            root: *root,
            map_grid: *map_grid,
            fixed: *fixed,
            states,
            membership_nodes: &*membership_nodes,
            effects,
            bound,
            outer,
            outer_positions,
            skip,
            complete: None,
            has_binary,
        })
    }

    pub(in crate::execution) fn current_descriptors(
        &mut self,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<AccountedVec<crate::evaluator_roster::Descriptor>, ExecutionError> {
        Graph::current_descriptors(
            self.nodes,
            &mut self.states,
            self.roster,
            self.selection,
            self.root,
            0,
            self.nodes[self.root].projection != LabelProjection::All,
            control,
            account,
        )
    }

    pub(in crate::execution) fn set_progress_publish(&self, publish: bool) {
        self.run.progress.set_publish(publish);
    }

    pub(in crate::execution) fn labels(
        &mut self,
        ordinal: usize,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<AccountedVec<LabelRef<'_>>, ExecutionError> {
        Graph::labels(
            self.nodes,
            &mut self.states,
            self.roster,
            self.selection,
            self.root,
            ordinal,
            control,
            account,
        )
    }

    pub(in crate::execution) fn cardinality(&self) -> usize {
        Graph::cardinality(self.nodes, &self.states, self.root)
    }

    pub(in crate::execution) fn output(&self, owner: usize) -> &TickVector {
        self.states[owner].output()
    }

    fn logical_units(&self, time: i64) -> u64 {
        let own = if self.fixed && self.run.plan.outer.is_none() {
            let copies = self.run.plan.fixed.map_or(0, |fixed| {
                let elapsed = time.saturating_sub(self.run.plan.first);
                if elapsed < 0 {
                    return 0;
                }
                let step = self.run.plan.schedule.step_ms;
                let prior = if step > 0 { elapsed / step } else { 0 };
                prior
                    .saturating_add(i64::from(self.complete == Some(time)))
                    .min(fixed.copies)
            });
            crate::statistics::repeated_units(self.run.progress.units(), copies, self.run.account)
        } else {
            self.run.progress.units()
        };
        if !self.has_binary {
            return own;
        }
        let RuntimeState::Binary(state) = &self.states[0] else {
            unreachable!("binary graph leaf")
        };
        let mut total = own;
        crate::statistics::add_units(&mut total, state.logical_units(time), self.run.account);
        total
    }

    fn failure_units(&self, time: i64) -> Option<u64> {
        if let Some(units) = self.run.progress.failure() {
            return Some(units);
        }
        if !self.has_binary {
            return None;
        }
        let RuntimeState::Binary(state) = &self.states[0] else {
            unreachable!("binary graph leaf")
        };
        state.failure_units(time)
    }

    pub(in crate::execution) fn take_output(&mut self, owner: usize) -> TickVector {
        self.states[owner].take_output()
    }

    pub(in crate::execution) fn restore_output(&mut self, owner: usize, output: TickVector) {
        self.states[owner].restore_output(output);
    }

    pub(in crate::execution) fn fixed_complete(&self) -> bool {
        if self.complete.is_none() || !self.nodes[self.root].fixed {
            return false;
        }
        match &self.states[self.root] {
            RuntimeState::Binary(state) => state.fixed_complete(),
            _ => true,
        }
    }

    pub(in crate::execution) fn merge_notes(
        &mut self,
        parent: &mut FoldRun<'_>,
    ) -> Result<(), ExecutionError> {
        let notes = std::mem::replace(self.run.notes, AnnotationBuilder::new(self.run.account));
        parent.notes.merge(
            notes,
            &parent.compiled.expression.source,
            Some(parent.control),
            parent.account,
        )?;
        Ok(())
    }

    pub(in crate::execution) fn sync_resources(&mut self) {
        for state in &mut *self.states {
            state.sync_resources();
        }
        if let Some(outer) = &mut self.outer {
            outer.sync_resources();
        }
    }

    pub(in crate::execution) fn evaluate_tick(
        &mut self,
        time: i64,
        row: &mut Row,
    ) -> Result<Produced, ExecutionError> {
        let produced = Graph::evaluate(
            self.nodes,
            &mut self.states,
            self.roster,
            self.selection,
            self.membership_nodes,
            &mut self.effects,
            &mut self.bound,
            self.root,
            time,
            &mut self.run,
            row,
        )?;
        if self.outer.is_none() && self.nodes[self.root].fixed {
            let index = (time - self.run.plan.first) / self.run.plan.schedule.step_ms;
            self.run.scope.prepared.statistics_index(
                self.nodes[self.root].ast,
                index,
                self.run.control,
                self.run.account,
            )?;
        }
        self.complete = Some(time);
        Ok(produced)
    }

    fn finish_operators(&mut self) -> Result<(), ExecutionError> {
        for state in &mut *self.states {
            match state {
                RuntimeState::Rule(state) => state.finish(&mut self.run)?,
                RuntimeState::Binary(state) => state.finish(&mut self.run)?,
                RuntimeState::Subquery(state) => state.finish(&mut self.run)?,
                _ => {}
            }
        }
        for effect in &mut *self.effects {
            if let Some(effect) = effect.take() {
                effect.finish(self.run.notes)?;
            }
        }
        for node in self.nodes {
            if matches!(node.operation, Operation::Map(MapOperator::Sort(_)))
                && self.run.scope.prepared.evaluator_header().start_ms
                    != self.run.scope.prepared.evaluator_header().end_ms
            {
                self.run.notes.add(
                    AnnotationKind::SortInRangeQuery,
                    b"",
                    self.run.compiled.expression.arena[node.ast].span,
                    &self.run.compiled.expression.source,
                    self.run.control,
                    self.run.account,
                )?;
            }
        }
        Ok(())
    }

    fn finish_work(&mut self, publish: bool) -> Result<(), ExecutionError> {
        if publish && self.has_binary {
            let units = self.logical_units(self.run.plan.last);
            self.run.account.queryable_samples(units);
        } else if publish && self.fixed && self.run.plan.outer.is_none() {
            self.run
                .account
                .queryable_samples(crate::statistics::repeated_units(
                    self.run.progress.units(),
                    self.run.plan.fixed.expect("fixed graph").copies,
                    self.run.account,
                ));
        }
        self.catalog.query().forward_range_work(
            self.run.work.folds,
            self.run.work.max_windows,
            self.run.work.max_resets,
        );
        let effects = std::mem::replace(
            &mut self.run.map_effects,
            MapEffects::new_request(
                &[],
                self.run.compiled,
                self.run.scope.prepared,
                self.run.plan.map_grid,
                self.run.control,
                self.run.account,
            )?,
        );
        effects.finish(self.run.notes)
    }

    pub(in crate::execution) fn finish_nested(
        &mut self,
        publish: bool,
    ) -> Result<(), ExecutionError> {
        self.finish_operators()?;
        self.finish_work(publish)
    }

    pub(in crate::execution) fn drive<S: OutputSink>(
        mut self,
        sink: &mut S,
    ) -> Result<(), ExecutionError> {
        let ordinal_major = self.fixed && self.nodes[self.root].fixed && self.selection.is_some();
        let mut ordinal_owner = None;
        let mut tick = Some(self.run.plan.first);
        while let Some(time) = tick {
            if self.skip {
                break;
            }
            let mut row = Row::new(self.run.control, self.run.account);
            row.begin()?;
            let tick_result = (|| {
                let produced = self.evaluate_tick(time, &mut row)?;
                if let Some(outer) = self.outer.as_mut() {
                    outer.finish_before(time, &mut row, sink)?;
                    let Produced::Vector(owner) = produced else {
                        return Err(ExecutionError::Internal);
                    };
                    let vector = self.states[owner].take_output();
                    let publish = (|| {
                        let RuntimeState::Rule(rule) = &mut self.states[owner] else {
                            return Err(ExecutionError::Internal);
                        };
                        let count = rule.cardinality();
                        self.outer_positions.resize(count, usize::MAX);
                        self.outer_positions.fill(usize::MAX);
                        for (position, sample) in vector.samples.iter().enumerate() {
                            self.outer_positions[sample.ordinal] = position;
                        }
                        for ordinal in 0..count {
                            let position = self.outer_positions[ordinal];
                            let value = if position == usize::MAX {
                                None
                            } else {
                                match vector.samples[position].value.as_ref() {
                                    SampleValueRef::Float(value) => Some(value),
                                    _ => return Err(ExecutionError::Internal),
                                }
                            };
                            outer.stage_dynamic(ordinal, value, || {
                                rule.labels(ordinal, self.run.control, self.run.account)
                            })?;
                        }
                        outer.finish_dynamic_tick(time, &mut row)?;
                        outer.finish_before(time.saturating_add(1), &mut row, sink)
                    })();
                    self.states[owner].restore_output(vector);
                    return publish;
                }
                let owner = match produced {
                    Produced::Scalar(value) => {
                        if self.run.scope.prepared.evaluator_header().value_type
                            == ValueType::Scalar
                        {
                            sink.chunk_checked(
                                OutputChunk::Scalar {
                                    time_ms: time,
                                    value,
                                },
                                self.run.control,
                                self.run.account,
                            )
                            .map_err(|error| ExecutionError::output(error, self.run.account))?;
                        } else {
                            scheduled_output::emit_point(
                                sink,
                                0,
                                &[],
                                SampleRef {
                                    time_ms: time,
                                    start_time_ms: 0,
                                    value: SampleValueRef::Float(value),
                                },
                                self.run.control,
                                self.run.account,
                            )?;
                        }
                        self.run.account.output(1);
                        return Ok::<_, ExecutionError>(());
                    }
                    Produced::Vector(owner) => owner,
                };
                if ordinal_major {
                    ordinal_owner = Some(owner);
                    return Ok(());
                }
                let mut vector = self.states[owner].take_output();
                let publish = (|| {
                    let publish_binary = self.root == 0
                        && self.run.compiled.options.delayed_name_removal
                        && matches!(self.states[0], RuntimeState::Binary(_));
                    if publish_binary && let RuntimeState::Binary(state) = &mut self.states[0] {
                        state.begin_publication(self.run.account);
                    }
                    if let RuntimeState::Map(state) = &mut self.states[self.root] {
                        state.begin_deferred_duplicates();
                    }
                    for sample in &mut vector.samples {
                        if let RuntimeState::Map(state) = &mut self.states[self.root] {
                            state.check_deferred_duplicate(sample.ordinal, self.run.control)?;
                        }
                        let (series_id, labels) = if publish_binary {
                            let RuntimeState::Binary(state) = &mut self.states[0] else {
                                unreachable!("direct binary root")
                            };
                            state.publication_labels(
                                sample.ordinal,
                                self.run.control,
                                self.run.account,
                            )?
                        } else {
                            (
                                sample.ordinal,
                                Graph::labels(
                                    self.nodes,
                                    &mut self.states,
                                    &self.roster,
                                    self.selection,
                                    self.root,
                                    sample.ordinal,
                                    self.run.control,
                                    self.run.account,
                                )?,
                            )
                        };
                        scheduled_output::emit_point(
                            sink,
                            series_id,
                            &labels,
                            SampleRef {
                                time_ms: vector.time_ms,
                                start_time_ms: 0,
                                value: sample.value.as_ref(),
                            },
                            self.run.control,
                            self.run.account,
                        )?;
                        self.run.account.output(1);
                    }
                    Ok::<_, ExecutionError>(())
                })();
                let clock_failure = if publish.is_ok() {
                    self.states.iter_mut().find_map(|state| match state {
                        RuntimeState::Clock(state) => state.take_failure(),
                        _ => None,
                    })
                } else {
                    None
                };
                self.states[owner].restore_output(vector);
                publish?;
                if let Some(error) = clock_failure {
                    return Err(error);
                }
                Ok(())
            })();
            for state in &mut *self.states {
                state.sync_resources();
            }
            if let Some(outer) = &mut self.outer {
                outer.sync_resources();
            }
            row.end();
            if self.has_binary {
                let units = if tick_result.is_ok() {
                    Some(self.logical_units(time))
                } else {
                    self.failure_units(time)
                };
                if let Some(units) = units {
                    self.run.account.queryable_samples(units);
                }
            }
            tick_result?;
            tick = time
                .checked_add(self.run.plan.schedule.step_ms)
                .filter(|next| *next <= self.run.plan.last);
        }
        if let Some(owner) = ordinal_owner {
            let mut vector = self.states[owner].take_output();
            let publish = (|| {
                for sample in &vector.samples {
                    let mut time = self.run.plan.first;
                    while time <= self.run.plan.last {
                        let labels = Graph::labels(
                            self.nodes,
                            &mut self.states,
                            &self.roster,
                            self.selection,
                            self.root,
                            sample.ordinal,
                            self.run.control,
                            self.run.account,
                        )?;
                        scheduled_output::emit_point(
                            sink,
                            sample.ordinal,
                            &labels,
                            SampleRef {
                                time_ms: time,
                                start_time_ms: 0,
                                value: sample.value.as_ref(),
                            },
                            self.run.control,
                            self.run.account,
                        )?;
                        self.run.account.output(1);
                        time = time
                            .checked_add(self.run.plan.schedule.step_ms)
                            .ok_or(ExecutionError::Internal)?;
                    }
                }
                Ok::<_, ExecutionError>(())
            })();
            self.states[owner].restore_output(vector);
            publish?;
        }
        if let Some(outer) = &mut self.outer {
            outer.finish(sink)?;
            outer.sync_resources();
        }
        self.finish_operators()?;
        if let Some(outer) = &self.outer {
            self.catalog.query().forward_range_work(
                outer.work.folds,
                outer.work.max_windows,
                outer.work.max_resets,
            );
        }
        self.finish_work(true)
    }
}
