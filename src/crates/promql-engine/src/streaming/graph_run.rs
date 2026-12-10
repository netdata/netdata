// SPDX-License-Identifier: GPL-3.0-or-later
//! Per-chain runtime shared by the root graph and recursive Binary children.
use super::*;

pub(super) struct GraphRun<'r, 'q, Q>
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
    root: usize,
    map_grid: Grid,
    fixed: bool,
    states: AccountedVec<RuntimeState<'r, 'r, 'q, Q>>,
    effects: AccountedVec<Option<MapEffects<'r>>>,
    bound: AccountedVec<usize>,
    outer: Option<subquery::Consumer<'r>>,
    outer_positions: AccountedVec<usize>,
    skip: bool,
}

impl<'r, 'q, Q> GraphRun<'r, 'q, Q>
where
    Q: QueryProvider + 'q,
    crate::query_catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    pub(super) fn new(
        graph: &'r mut Graph<'q>,
        plan: &'r Plan,
        progress: &'r PrimaryProgress,
        compiled: &'r CompiledQuery,
        catalog: &'r Catalog<'q, Q>,
        scope: EvaluationScope<'r>,
        control: &'r Control,
        account: &'r QueryAccounting,
        notes: &'r mut AnnotationBuilder,
        roster: &'r [crate::query_catalog::OwnedSeries<'q, Q>],
        descriptor_nodes: &'r mut AccountedVec<
            Option<AccountedVec<crate::evaluator_roster::GroupDescriptor>>,
        >,
        membership_nodes: &'r mut AccountedVec<Option<AccountedVec<group::Membership<'r>>>>,
    ) -> Result<Self, ExecutionError> {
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
        let mut states = AccountedVec::new(account, MemoryKind::Workspace);
        let mut effects = AccountedVec::new(account, MemoryKind::Workspace);
        let mut bound = AccountedVec::new(account, MemoryKind::Workspace);
        let mut outer = None;
        let mut outer_positions = AccountedVec::new(account, MemoryKind::Workspace);
        let mut skip = false;
        {
            let produces_on_empty = graph.nodes.iter().any(|node| {
                matches!(
                    node.operation,
                    Operation::Absence
                        | Operation::ToScalar
                        | Operation::Rule
                        | Operation::Map(MapOperator::HistogramCall(_))
                )
            });
            if roster.is_empty() && !produces_on_empty {
                skip = true;
            } else {
                let mut members = None;
                let mut window_members = None;
                for index in 0..graph.nodes.len() {
                    match graph.nodes[index].operation {
                        Operation::Selector(_)
                            if plan.aggregate.is_none()
                                || graph.nodes.iter().any(|parent| {
                                    matches!(parent.operation, Operation::Map(_))
                                        && parent
                                            .children
                                            .first()
                                            .is_some_and(|child| *child == index)
                                }) =>
                        {
                            debug_assert!(
                                graph.nodes[index].children.is_empty(),
                                "selector must remain a leaf"
                            );
                            let (selected, membership) =
                                plan.prepare_selector_members::<Q>(&roster, &mut run)?;
                            members = Some(selected);
                            graph.nodes[index].metadata = Some(0);
                            descriptor_nodes.push(None);
                            membership_nodes.push(Some(membership));
                        }
                        Operation::Selector(_) | Operation::Window(_) => {
                            descriptor_nodes.push(None);
                            membership_nodes.push(None);
                        }
                        Operation::Rule
                            if matches!(
                                graph.nodes[graph.nodes[index].children[0]].operation,
                                Operation::Selector(_) | Operation::Window(_)
                            ) =>
                        {
                            let input = graph.nodes[index].children[0];
                            let membership = match &graph.nodes[input].operation {
                                Operation::Selector(_) => {
                                    let (selected, membership) =
                                        plan.prepare_selector_members::<Q>(&roster, &mut run)?;
                                    members = Some(selected);
                                    membership
                                }
                                Operation::Window(leaf) => {
                                    let Operator::Window(operator) = leaf.operator else {
                                        unreachable!("window leaf")
                                    };
                                    let (selected, membership) = plan
                                        .prepare_window_members::<Q>(&roster, &mut run, operator)?;
                                    window_members = Some(selected);
                                    membership
                                }
                                _ => unreachable!("direct rule leaf"),
                            };
                            graph.nodes[input].metadata = Some(index);
                            descriptor_nodes.push(None);
                            membership_nodes.push(Some(membership));
                        }
                        Operation::Aggregate => {
                            let input = graph.nodes[index].children[0];
                            let direct = matches!(
                                graph.nodes[input].operation,
                                Operation::Selector(_) | Operation::Window(_)
                            );
                            let (mut descriptors, membership) = if direct {
                                match &graph.nodes[input].operation {
                                    Operation::Selector(_) => {
                                        let (descriptors, selected, membership) =
                                            plan.prepare_group_members::<group::RawSelector, Q>(
                                                graph.nodes[index].ast,
                                                &roster,
                                                &mut run,
                                                (),
                                            )?;
                                        members = Some(selected);
                                        (descriptors, membership)
                                    }
                                    Operation::Window(leaf) => {
                                        let Operator::Window(operator) = leaf.operator else {
                                            unreachable!("window leaf")
                                        };
                                        let (descriptors, selected, membership) =
                                            plan.prepare_group_members::<group::WindowInput, Q>(
                                                graph.nodes[index].ast,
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
                                    graph.nodes[index].ast,
                                    children,
                                    &mut run,
                                )?
                            } else {
                                graph.nodes[index].metadata = None;
                                descriptor_nodes.push(None);
                                membership_nodes.push(None);
                                continue;
                            };
                            if direct {
                                for descriptor in &mut *descriptors {
                                    descriptor.labels.reset_checked(account, control)?;
                                }
                                graph.nodes[input].metadata = Some(index);
                            }
                            graph.nodes[index].metadata = Some(index);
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
                for node in &mut graph.nodes {
                    rule_specs.push(node.rule.take());
                }
                for (index, node) in graph.nodes.iter().enumerate() {
                    let state = match &node.operation {
                        Operation::Selector(_) => {
                            let histogram_input = graph.nodes.iter().any(|parent| {
                                matches!(
                                    parent.operation,
                                    Operation::Map(MapOperator::HistogramCall(_))
                                ) && parent.children.first().is_some_and(|child| *child == index)
                            });
                            let deferred_map_input = compiled.options.delayed_name_removal
                                && graph.map_grid.start_ms == graph.map_grid.end_ms
                                && graph.nodes.iter().any(|parent| {
                                    matches!(parent.operation, Operation::Map(_))
                                        && parent
                                            .children
                                            .first()
                                            .is_some_and(|child| *child == index)
                                });
                            RuntimeState::Selector(group::SelectorState::new(
                                &roster,
                                &mut run,
                                members.take().expect("one selector runtime"),
                                !(histogram_input || deferred_map_input),
                            )?)
                        }
                        Operation::Window(plan) => RuntimeState::Window(group::WindowState::new(
                            &roster,
                            window_members.take().expect("one window runtime"),
                            plan,
                            &mut run,
                        )?),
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
                                &graph.nodes,
                                &mut states,
                                &roster,
                                node.children[0],
                                0,
                                graph.nodes[node.children[0]].projection != LabelProjection::All,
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
                            let members =
                                Graph::cardinality(&graph.nodes, &states, node.children[0]);
                            RuntimeState::Histogram(HistogramState::new(
                                node.histogram.as_ref().expect("histogram specification"),
                                members,
                                node.fixed,
                                account,
                            ))
                        }
                        Operation::Map(_) => RuntimeState::Map(MapState::new(
                            node.fixed,
                            compiled.options.delayed_name_removal
                                && graph.map_grid.start_ms == graph.map_grid.end_ms,
                            account,
                        )),
                        Operation::Binary(_) => unreachable!("binary operation is not admitted yet"),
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
                graph.initialize_labels(&mut states, &roster, compiled, control, account)?;
                for node in &graph.nodes {
                    let effect = match &node.operation {
                        Operation::Map(MapOperator::Value(map)) => {
                            let mut effect = MapEffects::new_graph_request(
                                std::slice::from_ref(map),
                                compiled,
                                graph.map_grid,
                                control,
                                account,
                            );
                            let members =
                                Graph::cardinality(&graph.nodes, &states, node.children[0]);
                            if !node.fixed
                                && members == 1
                                && matches!(
                                    graph.nodes[node.children[0]].operation,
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
                            graph.map_grid,
                            control,
                            account,
                        )?),
                        _ => None,
                    };
                    effects.push(effect);
                }
                for node in &graph.nodes {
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
                for index in 0..graph.nodes.len() {
                    let initial = match &states[index] {
                        RuntimeState::ComputedAggregate(_) => 0,
                        _ => graph.nodes[index]
                            .children
                            .first()
                            .map_or(0, |input| Graph::cardinality(&graph.nodes, &states, *input)),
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
                let selector_membership = membership_nodes
                    [graph.nodes[0].metadata.expect("selector membership")]
                .as_deref()
                .expect("selector membership table");
                for state in &mut *states {
                    match state {
                        RuntimeState::Selector(state) => state.open_readers(
                            &plan,
                            &roster,
                            scope.data_bounds,
                            account,
                            selector_membership,
                            &mut run,
                        )?,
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
                                selector_membership,
                                &mut run,
                            )?;
                        }
                        _ => {}
                    }
                }
            }
        }
        Ok(Self {
            run,
            catalog,
            roster,
            nodes: &graph.nodes,
            root: graph.root,
            map_grid: graph.map_grid,
            fixed: graph.fixed,
            states,
            membership_nodes: &*membership_nodes,
            effects,
            bound,
            outer,
            outer_positions,
            skip,
        })
    }

    pub(super) fn drive<S: OutputSink>(mut self, sink: &mut S) -> Result<(), ExecutionError> {
        let mut tick = Some(self.run.plan.first);
        while let Some(time) = tick {
            if self.skip {
                break;
            }
            let mut row = Row::new(self.run.control, self.run.account);
            row.begin()?;
            let tick_result = (|| {
                let produced = Graph::evaluate(
                    self.nodes,
                    &mut self.states,
                    &self.roster,
                    &self.membership_nodes,
                    &mut self.effects,
                    &mut self.bound,
                    self.root,
                    time,
                    &mut self.run,
                    &mut row,
                )?;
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
                if self.nodes[self.root].fixed {
                    let index = (time - self.run.plan.first) / self.run.plan.schedule.step_ms;
                    self.run.scope.prepared.statistics_index(
                        self.nodes[self.root].ast,
                        index,
                        self.run.control,
                        self.run.account,
                    )?;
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
                let mut vector = self.states[owner].take_output();
                let publish = (|| {
                    if let RuntimeState::Map(state) = &mut self.states[self.root] {
                        state.begin_deferred_duplicates();
                    }
                    for sample in &mut vector.samples {
                        if let RuntimeState::Map(state) = &mut self.states[self.root] {
                            state.check_deferred_duplicate(sample.ordinal, self.run.control)?;
                        }
                        let labels = Graph::labels(
                            self.nodes,
                            &mut self.states,
                            &self.roster,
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
                self.states[owner].restore_output(vector);
                publish
            })();
            for state in &mut *self.states {
                state.sync_resources();
            }
            if let Some(outer) = &mut self.outer {
                outer.sync_resources();
            }
            row.end();
            tick_result?;
            tick = time
                .checked_add(self.run.plan.schedule.step_ms)
                .filter(|next| *next <= self.run.plan.last);
        }
        if let Some(outer) = &mut self.outer {
            outer.finish(sink)?;
            outer.sync_resources();
        }
        for state in &*self.states {
            if let RuntimeState::Rule(state) = state {
                state.finish(&mut self.run)?;
            }
        }
        for effect in self.effects {
            if let Some(effect) = effect {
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
        if let Some(outer) = &self.outer {
            self.catalog.query().forward_range_work(
                outer.work.folds,
                outer.work.max_windows,
                outer.work.max_resets,
            );
        }
        if self.fixed && self.run.plan.outer.is_none() {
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
        self.run.map_effects.finish(self.run.notes)
    }
}
