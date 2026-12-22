// SPDX-License-Identifier: GPL-3.0-or-later
//! Runtime state for an operand chain on the root evaluation clock.
use super::*;
use crate::eval::execution::operators::group::LabelChecks;
use crate::plan::rules::is_reserved_name_failure;
pub(crate) mod binary;
pub(crate) use binary::BinaryState;
mod arguments;
pub(super) use arguments::Arguments;

mod credits;
use credits::Credit;
mod dispatch;
use dispatch::TickFrame;

// Root cleanup can join disjoint bindings. The operator already owns each binding's labels.
struct PublicationKey {
    ordinal: usize,
    hash: u64,
    drop_reserved: bool,
    last_tick: i64,
    kinds: u8,
}

struct Publication {
    ids: AccountedVec<usize>,
    keys: AccountedVec<PublicationKey>,
    index: crate::support::position_index::PositionIndex,
}

impl Publication {
    fn new(account: &QueryAccounting) -> Self {
        Self {
            ids: AccountedVec::new(account, MemoryKind::Workspace),
            keys: AccountedVec::new(account, MemoryKind::Workspace),
            index: crate::support::position_index::PositionIndex::new(account),
        }
    }

    fn intern(
        &mut self,
        ordinal: usize,
        drop_reserved: bool,
        hash: u64,
        mut same: impl FnMut(&PublicationKey) -> Result<bool, ExecutionError>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<usize, ExecutionError> {
        let existing = self.index.try_find(
            hash,
            |id| {
                let key = &self.keys[id];
                Ok::<_, ExecutionError>(key.hash == hash && same(key)?)
            },
            control,
            account,
        )?;
        let id = if let Some(id) = existing {
            id
        } else {
            let id = self.keys.len();
            self.keys.push(PublicationKey {
                ordinal,
                hash,
                drop_reserved,
                last_tick: 0,
                kinds: 0,
            });
            self.index.insert_new(
                hash,
                id,
                |prior| Ok(self.keys[prior].hash),
                control,
                account,
            )?;
            id
        };
        if self.ids.len() <= ordinal {
            self.ids.resize(ordinal + 1, usize::MAX);
        }
        self.ids[ordinal] = id;
        Ok(id)
    }

    fn observe(&mut self, id: usize, tick: i64, kind: u8) -> bool {
        let key = &mut self.keys[id];
        if key.last_tick != tick {
            key.last_tick = tick;
            key.kinds = 0;
        }
        let duplicate = key.kinds & kind != 0;
        key.kinds |= kind;
        duplicate
    }
}

// Go's rangeEval keys its output by labels, so ordinals with equal final labels are one series.
// The map that owns those labels already holds them in collision classes. A class publishes
// under its lowest ordinal: that first inserted member is the only one a growing roster can
// publish before the class exists, so the ID holds from the first point.
struct ClassSeries {
    chain: Option<usize>,
    node: usize,
    first: Option<AccountedVec<usize>>,
}

impl ClassSeries {
    fn id<'r, 'q, Q: QueryProvider>(
        &mut self,
        owner: &GraphRun<'r, 'q, Q>,
        runs: &Runs<'r, 'q, Q>,
        ordinal: usize,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<usize, ExecutionError> {
        let owner = self.chain.map_or(owner, |id| {
            runs[id].as_ref().expect("bare subquery producer")
        });
        let classes = match &owner.states[self.node] {
            RuntimeState::Map(state) => {
                state.labels.as_ref().and_then(MapLabels::collision_classes)
            }
            RuntimeState::Window(state) => {
                state.label_checks.as_ref().map(LabelChecks::output_classes)
            }
            RuntimeState::Stored(state) => {
                state.label_checks.as_ref().map(LabelChecks::output_classes)
            }
            _ => return Err(ExecutionError::Internal),
        };
        let Some(classes) = classes else {
            return Ok(ordinal);
        };
        let Some(class) = classes.class_of(ordinal) else {
            return Ok(ordinal);
        };
        let first = self
            .first
            .get_or_insert_with(|| AccountedVec::new(account, MemoryKind::Workspace));
        if first.len() <= class {
            // Classes only grow by appended ordinals; earlier entries stay valid.
            let known = first.len();
            first.resize(classes.stamps.len(), usize::MAX);
            for (member, &member_class) in classes.by_ordinal.iter().enumerate() {
                control.check()?;
                if member_class != usize::MAX
                    && member_class >= known
                    && first[member_class] == usize::MAX
                {
                    first[member_class] = member;
                }
            }
        }
        Ok(first[class])
    }
}

pub(in crate::eval::execution) struct ChainResources {
    pub(super) operand: usize,
    pub(super) expansion_failed: bool,
    pub(super) expanded: bool,
    private_progress: bool,
    pub(super) notes: AnnotationBuilder,
}

pub(in crate::eval::execution) struct ChainTables<'r> {
    progress: PrimaryProgress<'r>,
    descriptor_nodes: AccountedVec<Option<AccountedVec<crate::plan::descriptors::GroupDescriptor>>>,
    membership_nodes: AccountedVec<Option<group::Memberships<'r>>>,
}

impl ChainResources {
    pub(in crate::eval::execution) fn new(
        account: &QueryAccounting,
        private_progress: bool,
        operand: usize,
    ) -> Self {
        Self {
            operand,
            expansion_failed: false,
            expanded: false,
            private_progress,
            notes: AnnotationBuilder::new(account),
        }
    }
}

impl<'r> ChainTables<'r> {
    pub(in crate::eval::execution) fn new(account: &'r QueryAccounting) -> Self {
        Self {
            progress: PrimaryProgress::new(account, 0, false),
            descriptor_nodes: AccountedVec::new(account, MemoryKind::Workspace),
            membership_nodes: AccountedVec::new(account, MemoryKind::Workspace),
        }
    }
}

struct Initial<'r, 'q> {
    graph: &'r mut Graph<'q>,
    resource: &'r mut ChainResources,
    table: &'r mut ChainTables<'r>,
}

// A chain releases its structural children, then its own cursors, then its scalar sources.
// Chains without sourced scalars already have that order in the postorder arena.
struct CloseOrder(AccountedVec<usize>);

impl CloseOrder {
    fn new(chains: &[Graph<'_>], account: &QueryAccounting) -> Self {
        let mut order = AccountedVec::new(account, MemoryKind::Workspace);
        if chains.iter().any(|chain| chain.arguments.is_some()) {
            order.extend(0..chains.len());
            order.sort_unstable_by_key(|&id| {
                let first_scalar = chains[id]
                    .arguments
                    .as_ref()
                    .and_then(|sources| sources.first())
                    .map_or(id, |source| chains[source.graph].subtree_start);
                (first_scalar, std::cmp::Reverse(id))
            });
        }
        Self(order)
    }

    fn release<T>(&self, slots: &mut [Option<T>], first: usize, last: usize) {
        if self.0.is_empty() {
            for slot in &mut slots[first..=last] {
                *slot = None;
            }
        } else {
            for &id in &self.0 {
                if (first..=last).contains(&id) {
                    slots[id] = None;
                }
            }
        }
    }
}

struct Context<'r, 'q, Q: QueryProvider> {
    close_order: CloseOrder,
    compiled: &'q CompiledQuery,
    catalog: &'r Catalog<'q, Q>,
    scope: EvaluationScope<'r>,
    control: &'r Control,
    account: &'r QueryAccounting,
    single_step: bool,
}

type Inputs<'r, 'q> = [Option<Initial<'r, 'q>>];

pub(in crate::eval::execution) type Runs<'r, 'q, Q> = [Option<GraphRun<'r, 'q, Q>>];

pub(in crate::eval::execution) fn child_run<'a, 'r, 'q, Q: QueryProvider>(
    runs: &'a mut Runs<'r, 'q, Q>,
    id: usize,
) -> (&'a mut GraphRun<'r, 'q, Q>, &'a mut Runs<'r, 'q, Q>) {
    let (children, owner) = runs.split_at_mut(id);
    (owner[0].as_mut().expect("reached operand"), children)
}

pub(in crate::eval::execution) struct GraphRun<'r, 'q, Q>
where
    Q: QueryProvider + 'q,
    crate::plan::catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    run: FoldRun<'r>,
    catalog: &'r Catalog<'q, Q>,
    roster: &'r [crate::plan::catalog::OwnedSeries<'q, Q>],
    membership_nodes: &'r AccountedVec<Option<group::Memberships<'r>>>,
    nodes: &'r [Node<'q>],
    selection: Option<&'r SelectionLabels<'q>>,
    root: usize,
    fixed: bool,
    states: AccountedVec<RuntimeState<'r, 'r, 'q, Q>>,
    evaluation_stack: AccountedVec<TickFrame>,
    effects: AccountedVec<Option<MapEffects<'r>>>,
    group_marks: Option<AccountedBox<AccountedVec<GroupMarkSlot>>>,
    bound: AccountedVec<usize>,
    skip: bool,
    single_step: bool,
    complete: Option<i64>,
    has_binary: bool,
    has_info: bool,
    arguments: Option<AccountedBox<Arguments>>,
}

impl<'r, 'q, Q> GraphRun<'r, 'q, Q>
where
    Q: QueryProvider + 'q,
    crate::plan::catalog::SelectedSeries<'q, Q>: 'r,
    'q: 'r,
{
    pub(super) fn execute<S: OutputSink>(
        chains: &'r mut [Graph<'q>],
        compiled: &'q CompiledQuery,
        catalog: &'r Catalog<'q, Q>,
        scope: EvaluationScope<'r>,
        control: &'r Control,
        account: &'r QueryAccounting,
        resources: &'r mut [ChainResources],
        tables: &'r mut [ChainTables<'r>],
        sync_order: &[usize],
        completed_body: &mut bool,
        sink: &mut S,
    ) -> Result<(), ExecutionError> {
        let ctx = Context {
            close_order: CloseOrder::new(chains, account),
            compiled,
            catalog,
            scope,
            control,
            account,
            single_step: chains
                .last()
                .is_some_and(|root| root.root_plan.first == root.root_plan.last),
        };
        if let [graph] = chains {
            let input = Initial {
                graph,
                resource: &mut resources[0],
                table: &mut tables[0],
            };
            let mut runtime = Self::enter(input, &ctx, None, false, false)?(&mut [])?;
            return runtime.drive(&ctx, &mut [], &mut [], &[], completed_body, sink);
        }
        let root = chains.len() - 1;
        let mut initial = AccountedVec::new(account, MemoryKind::Workspace);
        initial.extend((0..=root).map(|_| None));
        {
            let mut graphs = AccountedVec::new(account, MemoryKind::Workspace);
            graphs.extend(chains.iter_mut().map(Some));
            for (resource, table) in resources.iter_mut().zip(tables) {
                let id = resource.operand;
                initial[id] = Some(Initial {
                    graph: graphs[id].take().expect("unique operand"),
                    resource,
                    table,
                });
            }
        }
        let mut runs = AccountedVec::new(account, MemoryKind::Workspace);
        runs.extend((0..=root).map(|_| None));
        let mut row = Row::new(control, account);
        Self::dispatch(&ctx, &mut initial, &mut runs, None, root, None, &mut row)?;
        let (slot, children) = runs.split_last_mut().expect("root slot");
        let result = slot.as_mut().expect("initialized root").drive(
            &ctx,
            &mut initial,
            children,
            sync_order,
            completed_body,
            sink,
        );
        ctx.close_order.release(&mut runs, 0, root);
        result
    }

    fn enter(
        input: Initial<'r, 'q>,
        ctx: &Context<'r, 'q, Q>,
        arguments: Option<AccountedBox<Arguments>>,
        nested: bool,
        follows: bool,
    ) -> Result<
        impl FnOnce(&mut Runs<'r, 'q, Q>) -> Result<Self, ExecutionError> + use<'r, 'q, Q>,
        ExecutionError,
    > {
        let Initial {
            graph,
            resource,
            table,
        } = input;
        let Context {
            compiled,
            catalog,
            scope,
            control,
            account,
            single_step,
            ..
        } = *ctx;
        let blocked_before_input = arguments
            .as_ref()
            .is_some_and(|args| args.blocked_before_input());
        if !resource.expanded && !blocked_before_input {
            graph.bind_reached_literals(compiled, scope.prepared, control, account)?;
        }
        let Graph {
            nodes,
            root,
            map_grid,
            fixed,
            root_plan: plan,
            binary,
            subquery,
            arguments: _,
            subtree_start: _,
            selection_labels,
        } = graph;
        let plan: &'r Plan = plan;
        let has_binary = binary.is_some() && !blocked_before_input;
        let has_info = nodes
            .iter()
            .any(|node| matches!(node.operation, Operation::Info));
        let storage = nodes[0].operation.storage_input();
        let has_storage = storage.is_some();
        let ChainTables {
            progress,
            descriptor_nodes,
            membership_nodes,
        } = table;
        if resource.private_progress {
            progress.keep_private();
        }
        let generic_raw = matches!(plan.matrix_call, MatrixCall::Generic(_)) && storage.is_some();
        let rejected = !blocked_before_input && plan.matrix_call == MatrixCall::RejectedModifier;
        if !blocked_before_input && generic_raw && plan.map_grid.start_ms != plan.map_grid.end_ms {
            let text = crate::model::label_sets::formatted(
                format_args!("cannot do range evaluation of matrix selector"),
                control,
                account,
            )?;
            return Err(EvaluationError::Runtime(text).into());
        }
        let expansion = if blocked_before_input {
            Ok(())
        } else if rejected {
            // Go raises this error when it reaches the call, after the operands before it.
            Err(crate::plan::rules::matrix_modifier_error(
                &compiled.expression,
                scope.prepared,
                plan.fold,
                control,
                account,
            )?
            .expect("bound matrix modifier")
            .evaluation_error(control, account)
            .into())
        } else {
            Graph::expand_input(
                storage,
                selection_labels,
                resource,
                compiled,
                scope.prepared,
                catalog,
                control,
                account,
            )
        };
        let expansion_failure = match expansion {
            // An operand before a rejected call can still fail. The call's own scalar operands have
            // finished, and without another operand no source needs to open.
            Err(error)
                if (rejected && follows && arguments.is_none())
                    || (!rejected && plan.dynamic_smoothing() && numeric::deferrable(&error)) =>
            {
                Some(error)
            }
            other => {
                other?;
                None
            }
        };
        if !blocked_before_input && plan.matrix_call == MatrixCall::AbsenceCapacity {
            if !catalog.roster_view(plan.selector).is_empty() {
                return Err(
                    EvaluationError::Unsupported("signed absence grid with a source").into(),
                );
            }
            // engine.go:2473-2496 allocates missing points after evaluating the input.
            let grid = Grid::from(scope.prepared.evaluator_header());
            scope.prepared.slice_capacity(
                grid.steps().expect("nonzero interval"),
                control,
                account,
            )?;
        }
        if !blocked_before_input && (generic_raw || plan.matrix_call == MatrixCall::ExhaustedScalar)
        {
            let arena = &compiled.expression.arena;
            let Expr::Matrix { range, .. } = arena[plan.argument].expression else {
                unreachable!("stored matrix argument")
            };
            let Expr::Selector(selector) = &arena[plan.selector].expression else {
                unreachable!("stored matrix selector")
            };
            let tick = plan.map_grid.start_ms;
            let offset = scope
                .prepared
                .adjusted_offset(plan.selector, &selector.modifiers, tick);
            let end = tick.wrapping_sub(offset / 1_000_000);
            let width = scope.prepared.range(plan.argument, range) / 1_000_000;
            let interval = crate::eval::series::MatrixInterval::new(end.wrapping_sub(width), end);
            // Go's matrixSelector widens an anchored or smoothed window by the lookback, fails on
            // the first series whose window met a histogram and counts the extended matrix,
            // boundary points included (engine.go 2906-2942).
            let modifier = (selector.anchored || selector.smoothed).then(|| {
                let lookback = scope.prepared.lookback_ms(compiled.options.lookback_ms);
                let wide = crate::eval::series::MatrixInterval::new(
                    interval.lower_ms.wrapping_sub(lookback),
                    if selector.smoothed {
                        end.wrapping_add(lookback)
                    } else {
                        end
                    },
                );
                (
                    wide,
                    if selector.smoothed {
                        "smoothed"
                    } else {
                        "anchored"
                    },
                )
            });
            let mut row = Row::new(control, account);
            row.begin()?;
            for member in catalog.roster_view(plan.selector) {
                let (units, histogram) = crate::eval::series::discard_matrix(
                    &member.value,
                    scope.data_bounds,
                    interval,
                    modifier.map(|(wide, _)| (wide, selector.smoothed)),
                    plan.statistics_only,
                    &mut row,
                )?;
                progress.add(units);
                if let Some((_, name)) = modifier
                    && histogram
                {
                    row.end();
                    let text = crate::model::label_sets::formatted(
                        format_args!("{name} modifier is not supported with histograms"),
                        control,
                        account,
                    )?;
                    return Err(EvaluationError::Runtime(text).into());
                }
                if plan.matrix_call == MatrixCall::ExhaustedScalar {
                    // engine.go:2316-2378 indexes the scalar anew for each series.
                    // The single-tick scalar is exhausted before the second window.
                    let grid = Grid::from(scope.prepared.evaluator_header());
                    let length = grid.steps().expect("nonzero interval");
                    scope.prepared.index_error(1, length, control, account)?;
                }
            }
            row.end();
            plan.matrix_call
                .finish_generic(scope.prepared, control, account)?;
        }
        let roster = storage
            .filter(|_| !blocked_before_input && expansion_failure.is_none() && !generic_raw)
            .map_or(&[][..], |input| catalog.roster_view(input.selector));
        let notes = &mut resource.notes;
        progress.set_publish(!*fixed);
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
            numeric_scratch: AccountedVec::new(account, MemoryKind::Workspace),
            raw_headers: None,
            range_failure: None,
        };
        if let Some(error) = expansion_failure {
            run.keep_range_error(0, i64::MIN, error);
        }
        if let Some(selection) = selection_labels.as_mut()
            && run.range_failure.is_none()
            && !blocked_before_input
        {
            selection.preflight(scope.prepared, catalog, plan.selector, control, account)?;
        }
        let mut states = AccountedVec::new(account, MemoryKind::Workspace);
        let mut effects = AccountedVec::new(account, MemoryKind::Workspace);
        let mut bound = AccountedVec::new(account, MemoryKind::Workspace);

        let produces_on_empty = nodes.iter().any(|node| {
            matches!(
                node.operation,
                Operation::Absence(_)
                    | Operation::ToScalar
                    | Operation::Rule
                    | Operation::Map(MapOperator::HistogramCall(_))
            )
        });
        let skip = has_storage
            && !nested
            && roster.is_empty()
            && !produces_on_empty
            && run.range_failure.is_none()
            && arguments.is_none();
        let mut members = None;
        let mut fold_members = None;
        let mut window_members = None;
        if !skip && !blocked_before_input {
            let grouped_leaf = nodes.iter().any(|parent| {
                matches!(parent.operation, Operation::Aggregate | Operation::Rule)
                    && parent.children.first() == Some(&0)
            });
            for index in 0..nodes.len() {
                match &nodes[index].operation {
                    Operation::Selector(spec) if spec.direct.is_none() && !grouped_leaf => {
                        debug_assert!(
                            nodes[index].children.is_empty(),
                            "selector must remain a leaf"
                        );
                        let (selected, membership) =
                            plan.prepare_selector_members::<Q>(roster, &mut run)?;
                        members = Some(selected);
                        nodes[index].metadata = Some(0);
                        descriptor_nodes.push(None);
                        membership_nodes.push(Some(membership));
                    }
                    Operation::Window(spec)
                        if !spec.computed && spec.smooth.is_none() && !grouped_leaf =>
                    {
                        let operator = spec.member_operator();
                        let (selected, membership) =
                            plan.prepare_window_members::<Q>(roster, &mut run, operator)?;
                        window_members = Some(selected);
                        nodes[index].metadata = Some(0);
                        descriptor_nodes.push(None);
                        membership_nodes.push(Some(membership));
                    }
                    Operation::Selector(_) | Operation::Window(_) | Operation::Stored(_) => {
                        descriptor_nodes.push(None);
                        membership_nodes.push(None);
                    }
                    Operation::Rule if nodes[nodes[index].children[0]].operation.has_members() => {
                        let input = nodes[index].children[0];
                        let membership = match &nodes[input].operation {
                            Operation::Selector(_) => {
                                let (selected, membership) =
                                    plan.prepare_selector_members::<Q>(roster, &mut run)?;
                                members = Some(selected);
                                membership
                            }
                            Operation::Window(leaf) => {
                                let operator = leaf.member_operator();
                                let (selected, membership) =
                                    plan.prepare_window_members::<Q>(roster, &mut run, operator)?;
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
                        let direct = nodes[input].operation.has_members();
                        let (mut descriptors, membership) = if direct {
                            match &nodes[input].operation {
                                Operation::Selector(spec)
                                    if spec.direct.is_none()
                                        && !spec.plan.statistics_only
                                        && !plan.statistics_only
                                        && run.map_effects.is_empty()
                                        && nodes
                                            .iter()
                                            .filter(|parent| parent.children.contains(&input))
                                            .count()
                                            == 1 =>
                                {
                                    let (descriptors, selected, membership) = plan
                                        .prepare_group_members::<group::RawSelector<
                                        group::FoldSeed,
                                    >, Q>(
                                        nodes[index].ast,
                                        roster,
                                        &mut run,
                                        (),
                                    )?;
                                    fold_members = Some(selected);
                                    (descriptors, membership)
                                }
                                Operation::Selector(_) => {
                                    let (descriptors, selected, membership) = plan
                                        .prepare_group_members::<group::RawSelector, Q>(
                                        nodes[index].ast,
                                        roster,
                                        &mut run,
                                        (),
                                    )?;
                                    members = Some(selected);
                                    (descriptors, membership)
                                }
                                Operation::Window(leaf) => {
                                    let operator = leaf.member_operator();
                                    let (descriptors, selected, membership) = plan
                                        .prepare_group_members::<group::WindowInput, Q>(
                                        nodes[index].ast,
                                        roster,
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
        }
        Ok(move |runs: &mut Runs<'r, 'q, Q>| {
            if !skip && !blocked_before_input {
                let mut rule_specs = AccountedVec::new(account, MemoryKind::Workspace);
                for node in nodes.iter_mut() {
                    rule_specs.push(node.rule.take());
                }
                let mut binary = binary.as_mut().map(|spec| &mut **spec);
                let mut subquery = subquery.as_mut().map(|spec| &mut **spec);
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
                                            roster, direct, &spec.plan, &mut run,
                                        )?)
                                    }
                                    super::graph::DirectKind::Clock => {
                                        // A computed parent requires the whole input vector before it runs.
                                        let publish_partial = !nested
                                            && selection_labels.as_ref().is_some_and(|labels| {
                                                labels.selector_clock.is_some()
                                                    && matches!(labels.root, SeriesRoot::Values)
                                            });
                                        RuntimeState::Clock(group::ClockState::new(
                                            roster,
                                            direct,
                                            &spec.plan,
                                            publish_partial,
                                            &mut run,
                                        )?)
                                    }
                                },
                                None if fold_members.is_some() => {
                                    RuntimeState::AggregateSelector(group::SelectorState::new(
                                        roster,
                                        &mut run,
                                        fold_members.take().expect("direct selector aggregate"),
                                        true,
                                    )?)
                                }
                                None => RuntimeState::Selector(group::SelectorState::new(
                                    roster,
                                    &mut run,
                                    members.take().expect("one selector runtime"),
                                    !(histogram_input || deferred_map_input),
                                )?),
                            }
                        }
                        Operation::Window(spec) => {
                            if spec.computed {
                                RuntimeState::ComputedWindow(subquery::ComputedWindowState::new(
                                    spec,
                                    !compiled.options.delayed_name_removal
                                        && (nested || index != *root)
                                        && !spec.plan.reports_absence(compiled),
                                    account,
                                ))
                            } else if let Some(smooth) = &spec.smooth {
                                RuntimeState::Smooth(group::SmoothState::new(
                                    roster, smooth, &spec.plan, &mut run,
                                )?)
                            } else {
                                // The direct parent can consume each leading float in roster order.
                                // A second consumer or late label decisions need the complete child.
                                let fold = node.metadata == Some(index + 1)
                                    && spec.plan.fixed.is_none()
                                    && !matches!(spec.plan.operator, Operator::Numeric(_))
                                    && !compiled.options.delayed_name_removal
                                    && run.map_effects.is_empty()
                                    && nodes.get(index + 1).is_some_and(|parent| {
                                        !parent.fixed
                                            && matches!(parent.operation, Operation::Aggregate)
                                            && matches!(
                                                compiled.expression.arena[parent.ast].expression,
                                                Expr::Aggregate {
                                                    operator: TokenKind::SUM | TokenKind::AVG,
                                                    ..
                                                }
                                            )
                                    })
                                    && nodes.iter().filter(|n| n.children.contains(&index)).count()
                                        == 1;
                                RuntimeState::Window(group::WindowState::new(
                                    roster,
                                    window_members.take().expect("one window runtime"),
                                    spec,
                                    fold,
                                    &mut run,
                                )?)
                            }
                        }
                        Operation::Stored(spec) => {
                            RuntimeState::Stored(stored_window::StoredState::new(
                                roster,
                                spec,
                                !nested && index == *root && compiled.options.delayed_name_removal,
                                &mut run,
                            )?)
                        }
                        Operation::Aggregate => {
                            let cleanup =
                                !nested && index == *root && compiled.options.delayed_name_removal;
                            let one_step = one_step(scope.prepared, map_grid, node);
                            let first = FirstMembers::new(nodes, node, account);
                            if let Some(descriptors) = descriptor_nodes[index].as_deref() {
                                RuntimeState::Aggregate(group::AggregateState::new(
                                    node.ast,
                                    node.fixed,
                                    one_step,
                                    first,
                                    cleanup,
                                    descriptors,
                                    membership_nodes[index]
                                        .as_ref()
                                        .expect("aggregate membership"),
                                    &mut run,
                                )?)
                            } else {
                                RuntimeState::ComputedAggregate(group::ComputedAggregateState::new(
                                    node.ast, node.fixed, one_step, first, account,
                                ))
                            }
                        }
                        Operation::Rule => {
                            let rows = Graph::current_descriptors(
                                nodes,
                                &mut states,
                                roster,
                                selection_labels.as_ref(),
                                node.children[0],
                                0,
                                nodes[node.children[0]].projection != LabelProjection::All,
                                control,
                                account,
                            )?;
                            RuntimeState::Rule(parameter_aggregates::State::new(
                                rule_specs[index].take().expect("rule specification"),
                                rows,
                                node.fixed,
                                NodeClock::new(scope.prepared, map_grid, node),
                                FirstMembers::new(nodes, node, account),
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
                                NodeClock::new(scope.prepared, map_grid, node),
                                account,
                            ))
                        }
                        Operation::Info => RuntimeState::Info(info::State::new(account)),
                        Operation::Map(_) => RuntimeState::Map(MapState::new(
                            node.fixed,
                            node.name_policy == NamePolicy::LastProductive
                                && matches!(
                                    node.operation,
                                    Operation::Map(MapOperator::Value(Map::Labels(_)))
                                ),
                            account,
                        )),
                        Operation::Subquery => {
                            RuntimeState::Subquery(subquery::SubqueryState::new(
                                subquery.take().expect("subquery specification"),
                                runs,
                                compiled,
                                account,
                            )?)
                        }
                        Operation::Binary => RuntimeState::Binary(BinaryState::new(
                            binary.take().expect("binary specification"),
                            runs,
                            compiled.options.delayed_name_removal,
                            NodeClock::new(scope.prepared, map_grid, node),
                            control,
                            account,
                        )?),
                        Operation::Absence(argument) => RuntimeState::Absence(AbsenceState::new(
                            *argument, compiled, control, account,
                        )?),
                        Operation::Scalar(plan) => RuntimeState::Scalar(plan.clone()),
                        Operation::ToScalar | Operation::ToVector => {
                            RuntimeState::Conversion(ConversionState::new(account))
                        }
                        Operation::Empty => RuntimeState::Empty,
                    };
                    states.push(state);
                    if matches!(node.operation, Operation::Map(_)) {
                        // A parent rule may request the child's descriptors during construction.
                        Graph::initialize_map_labels(
                            index,
                            nodes,
                            &mut states,
                            roster,
                            selection_labels.as_ref(),
                            compiled,
                            control,
                            account,
                        )?;
                    }
                }
                for node in nodes.iter() {
                    let effect = match &node.operation {
                        Operation::Map(MapOperator::Value(map)) => {
                            let effect = MapEffects::new_graph_request(
                                std::slice::from_ref(map),
                                compiled,
                                *map_grid,
                                control,
                                account,
                            );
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
                    if has_storage
                        && run.range_failure.is_none()
                        && let Operation::Map(MapOperator::Value(map)) = &node.operation
                        && !selection_labels.as_ref().is_some_and(|labels| {
                            labels.selector_clock.is_none() && labels.depth(node.ast).is_some()
                        })
                    {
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
                        RuntimeState::Conversion(_)
                            if matches!(nodes[index].operation, Operation::ToVector) =>
                        {
                            0
                        }
                        _ => nodes[index]
                            .children
                            .first()
                            .map_or(0, |input| Graph::cardinality(nodes, &states, *input)),
                    };
                    bound.push(initial);
                }
                if has_storage {
                    for (index, state) in states.iter_mut().enumerate() {
                        match state {
                            RuntimeState::Selector(_) | RuntimeState::AggregateSelector(_) => {
                                let physical = nodes[index]
                                    .operation
                                    .storage_input()
                                    .expect("selector leaf");
                                let metadata = nodes[index].metadata.expect("selector metadata");
                                let membership = membership_nodes[metadata]
                                    .as_ref()
                                    .expect("selector membership table");
                                match state {
                                    RuntimeState::Selector(state) => state.open_readers(
                                        physical,
                                        roster,
                                        scope.data_bounds,
                                        account,
                                        membership,
                                        &mut run,
                                    )?,
                                    RuntimeState::AggregateSelector(state) => state.open_readers(
                                        physical,
                                        roster,
                                        scope.data_bounds,
                                        account,
                                        membership,
                                        &mut run,
                                    )?,
                                    _ => unreachable!("selector reader"),
                                }
                            }
                            RuntimeState::Direct(state) => {
                                state.open_readers(roster, catalog, &mut run)?
                            }
                            RuntimeState::Clock(state) => {
                                state.open_readers(roster, catalog, &mut run)?
                            }
                            RuntimeState::Smooth(state) => state.open_readers(&mut run)?,
                            RuntimeState::Window(state) => {
                                let Operation::Window(spec) = &nodes[index].operation else {
                                    unreachable!("window operation")
                                };
                                let physical = &spec.plan;
                                let bounds = TimeBounds {
                                    start_ms: if physical.schedule.width == 0 {
                                        scope.data_bounds.start_ms
                                    } else {
                                        (physical.source_ticks().start_ms - physical.schedule.width
                                            + 1)
                                        .max(scope.data_bounds.start_ms)
                                    },
                                    end_ms: scope.data_bounds.end_ms,
                                };
                                let metadata = nodes[index].metadata.expect("window metadata");
                                let membership = membership_nodes[metadata]
                                    .as_ref()
                                    .expect("window membership table");
                                state.open_readers(
                                    spec, roster, bounds, account, membership, &mut run,
                                )?;
                            }
                            _ => {}
                        }
                    }
                }
            }
            if let Some(selection) = selection_labels.as_mut() {
                // Map binding transferred each failed ordinal to its owning node.
                selection.encoding_failures = None;
            }
            let group_marks = nodes
                .iter()
                .any(|node| {
                    node.name_policy == NamePolicy::LastProductive
                        && (matches!(node.operation, Operation::Aggregate)
                            || matches!(
                                compiled.expression.arena[node.ast].expression,
                                Expr::Aggregate {
                                    operator: TokenKind::QUANTILE,
                                    ..
                                }
                            ))
                })
                .then(|| {
                    let mut marks = AccountedVec::new(account, MemoryKind::Workspace);
                    for _ in 0..nodes.len() {
                        marks.push(None);
                    }
                    AccountedBox::new(
                        marks,
                        &AllocationContext::new(account, MemoryKind::Workspace),
                    )
                });
            Ok(Self {
                run,
                catalog,
                roster,
                nodes: &**nodes,
                selection: selection_labels.as_ref(),
                root: *root,
                fixed: *fixed,
                states,
                membership_nodes: &*membership_nodes,
                effects,
                group_marks,
                evaluation_stack: AccountedVec::new(account, MemoryKind::Workspace),
                bound,
                skip,
                single_step: single_step && plan.first == plan.last,
                complete: None,
                has_binary,
                has_info,
                arguments,
            })
        })
    }

    pub(in crate::eval::execution) fn current_descriptors(
        &mut self,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<AccountedVec<crate::plan::descriptors::Descriptor>, ExecutionError> {
        if self.blocked_before_input() {
            return Ok(AccountedVec::new(account, MemoryKind::Workspace));
        }
        Graph::current_descriptors(
            self.nodes,
            &mut self.states,
            self.roster,
            self.selection,
            self.root,
            0,
            self.nodes[self.root].name_policy == NamePolicy::Drop
                || self.nodes[self.root].projection != LabelProjection::All,
            control,
            account,
        )
    }

    pub(in crate::eval::execution) fn set_progress_publish(&self, publish: bool) {
        self.run.progress.set_publish(publish);
    }

    pub(in crate::eval::execution) fn local_labels(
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

    fn labels<'a>(
        &'a mut self,
        runs: &'a mut Runs<'r, 'q, Q>,
        ordinal: usize,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<AccountedVec<LabelRef<'a>>, ExecutionError> {
        if let Some(RuntimeState::Subquery(state)) = self.states.get(self.root)
            && let Some(id) = state.bare_child()
        {
            return runs[id]
                .as_mut()
                .expect("bare subquery producer")
                .local_labels(ordinal, control, account);
        }
        self.local_labels(ordinal, control, account)
    }

    /// Whether rows arrive at the consumer of this graph in the order of Go's matrix.
    pub(in crate::eval::execution) fn emits_matrix_order(&self) -> bool {
        matches!(
            self.nodes[Graph::order_source(self.nodes, self.root)].order,
            MatrixOrder::Emitted | MatrixOrder::FirstSeen(_)
        )
    }

    /// A number that sorts the rows of this graph as Go's matrix does.
    pub(in crate::eval::execution) fn matrix_key(&self, ordinal: usize) -> usize {
        debug_assert!(!self.emits_matrix_order());
        Graph::matrix_key(self.nodes, &self.states, self.root, ordinal)
    }

    pub(in crate::eval::execution) fn cardinality(&self) -> usize {
        if self.blocked_before_input() {
            0
        } else {
            Graph::cardinality(self.nodes, &self.states, self.root)
        }
    }

    pub(super) fn blocked_before_input(&self) -> bool {
        self.states.is_empty() && self.arguments.as_ref().is_some_and(|args| args.failed())
    }

    pub(in crate::eval::execution) fn output(&self, owner: usize) -> &TickVector {
        self.states[owner].output()
    }

    pub(in crate::eval::execution) fn take_output(&mut self, owner: usize) -> TickVector {
        self.states[owner].take_output()
    }

    pub(in crate::eval::execution) fn restore_output(&mut self, owner: usize, output: TickVector) {
        self.states[owner].restore_output(output);
    }

    pub(in crate::eval::execution) fn fixed_complete(&self) -> bool {
        if self.complete.is_none() || !self.nodes[self.root].fixed || self.blocked_before_input() {
            return false;
        }
        match &self.states[self.root] {
            RuntimeState::Binary(state) => state.fixed_complete(),
            _ => true,
        }
    }

    pub(in crate::eval::execution) fn merge_notes(
        &mut self,
        parent: &mut FoldRun<'_>,
    ) -> Result<(), ExecutionError> {
        parent.merge_notes(self.run.take_notes())
    }

    pub(in crate::eval::execution) fn sync_resources(&mut self) {
        for state in &mut *self.states {
            state.sync_resources();
        }
    }

    fn name_at(
        &self,
        runs: &Runs<'r, 'q, Q>,
        mut index: usize,
        mut ordinal: usize,
        mut fallback: bool,
    ) -> bool {
        let mut owner = self;
        loop {
            let node = &owner.nodes[index];
            match node.name_policy {
                NamePolicy::Keep => return false,
                NamePolicy::Drop => return true,
                _ => {}
            }
            if let Some(marks) = owner
                .group_marks
                .as_ref()
                .and_then(|nodes| nodes[index].as_ref())
            {
                return marks.dropped(ordinal);
            }
            match &owner.states[index] {
                RuntimeState::Binary(state) => return state.drop_name(ordinal),
                RuntimeState::Subquery(state) => {
                    ordinal = state.representative(ordinal);
                    owner = runs[state.child].as_ref().unwrap();
                    index = owner.root;
                    continue;
                }
                RuntimeState::Info(state) => (ordinal, fallback) = state.labels.source(ordinal),
                RuntimeState::Map(state) => {
                    (ordinal, fallback) = state.name_source(ordinal, fallback);
                    if state.wrote_name(ordinal) {
                        return false;
                    }
                }
                _ => {}
            }
            let Some(&child) = node.children.first() else {
                return fallback;
            };
            index = child;
        }
    }

    pub(in crate::eval::execution) fn final_drop_name(
        &self,
        runs: &Runs<'r, 'q, Q>,
        ordinal: usize,
        fallback: bool,
    ) -> bool {
        self.name_at(runs, self.root, ordinal, fallback)
    }

    fn finish_node(&mut self, runs: &Runs<'r, 'q, Q>, index: usize) -> Result<(), ExecutionError> {
        let node = &self.nodes[index];
        if matches!(node.operation, Operation::Window(_) | Operation::Stored(_))
            && let Some(failure) = self.run.range_failure.take()
        {
            let mut units = self.run.progress.failure().unwrap_or(0);
            if self.arguments.is_some() {
                crate::base::statistics::add_units(
                    &mut units,
                    self.count_units(runs, self.run.plan.last, Credit::Arguments(false))
                        .expect("argument credits"),
                    self.run.account,
                );
            }
            self.run.progress.publish_total(units);
            return Err(failure.into_inner().error);
        }
        // An empty roster can omit runtime state and still owe a call-site warning.
        if let Some(state) = self.states.get_mut(index) {
            match state {
                RuntimeState::Window(state) if state.duplicate => {
                    return Err(EvaluationError::Invalid(
                        crate::histogram::call::DUPLICATE_LABELSET,
                    )
                    .into());
                }
                RuntimeState::ComputedWindow(state) if state.duplicate => {
                    return Err(EvaluationError::Invalid(
                        crate::histogram::call::DUPLICATE_LABELSET,
                    )
                    .into());
                }
                // A map's duplicate in a range waits until the window has read the whole range.
                RuntimeState::Window(group::WindowState {
                    label_checks: Some(checks),
                    ..
                }) if checks.failed() => {
                    return Err(checks
                        .deferred_failure(&mut self.run)
                        .expect("kept duplicate"));
                }
                RuntimeState::Rule(state) => state.finish(&mut self.run)?,
                RuntimeState::Binary(state) => state.finish(runs, &mut self.run)?,
                RuntimeState::Map(state) => {
                    if state.encoding_failed {
                        return Err(crate::model::label_encoding::too_long(
                            self.run.control,
                            self.run.account,
                        )?
                        .into());
                    }
                    if state.duplicate {
                        return Err(EvaluationError::Invalid(
                            crate::histogram::call::DUPLICATE_LABELSET,
                        )
                        .into());
                    }
                    if state.invariant_error(MatrixConsumer::Invariant) {
                        return Err(EvaluationError::Invalid("unexpected number of samples").into());
                    }
                    state.finish_names(self.run.control)?;
                }
                RuntimeState::Info(state) => {
                    if let Err(error) = state.finish(&mut self.run) {
                        let total = self.logical_units(runs, self.run.plan.last);
                        self.run.progress.fail(total);
                        return Err(error);
                    }
                }
                RuntimeState::Histogram(state) if state.duplicate => {
                    return Err(EvaluationError::Invalid(
                        crate::histogram::call::DUPLICATE_LABELSET,
                    )
                    .into());
                }
                RuntimeState::Histogram(state) => state.cache.get_mut().callbacks.publish(
                    self.run.notes,
                    &self.run.compiled.expression.source,
                    self.run.control,
                    self.run.account,
                )?,
                _ => {}
            }
            // Go merges child annotations before those of the consuming call.
            if let Some(effect) = self.effects[index].take() {
                effect.finish(self.run.notes)?;
            }
        }
        if matches!(node.operation, Operation::Map(MapOperator::Sort(_))) {
            let prepared = self.run.scope.prepared;
            let header = prepared.scope_header(node.ast, prepared.evaluator_header());
            if header.start_ms != header.end_ms {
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

    /// Go meets the errors of one step in the order of its operands. There an operator that keeps an
    /// error for `finish_node` blocks what runs after it, which could fail first otherwise.
    fn settle(&self, node: usize, produced: Produced) -> Produced {
        if self.single_step && self.keeps_failure(node) {
            Produced::Blocked
        } else {
            produced
        }
    }

    /// Whether a node of this chain found an error that it raises later. A chain without input has no states.
    fn fails(&self) -> bool {
        (0..self.states.len()).any(|node| self.keeps_failure(node))
    }

    /// Whether `node` found an error that it raises in `finish_node`.
    fn keeps_failure(&self, node: usize) -> bool {
        match &self.states[node] {
            RuntimeState::Window(state) => {
                state.duplicate
                    || state
                        .label_checks
                        .as_ref()
                        .is_some_and(group::LabelChecks::failed)
            }
            RuntimeState::ComputedWindow(state) => state.duplicate,
            RuntimeState::Binary(state) => state.keeps_failure(),
            RuntimeState::Info(state) => state.keeps_failure(),
            RuntimeState::Histogram(state) => state.duplicate,
            RuntimeState::Map(state) => {
                state.duplicate
                    || state.encoding_failed
                    || state.invariant_error(MatrixConsumer::Invariant)
            }
            _ => false,
        }
    }

    fn finish_marks(&mut self, runs: &Runs<'r, 'q, Q>) -> Result<(), ExecutionError> {
        if self.group_marks.is_some() {
            for index in 0..self.states.len() {
                let Some(mut marks) = self.group_marks.as_mut().expect("group marks")[index].take()
                else {
                    continue;
                };
                let child = self.nodes[index].children[0];
                marks.finish(
                    |id| self.states[index].group_of(id),
                    |id, old| self.name_at(runs, child, id, old),
                    self.run.control,
                )?;
                self.group_marks.as_mut().expect("group marks")[index] = Some(marks);
            }
        }
        Ok(())
    }

    fn finish_work(
        &mut self,
        runs: &mut Runs<'r, 'q, Q>,
        publish: bool,
    ) -> Result<(), ExecutionError> {
        if publish && (self.has_binary || self.arguments.is_some() || self.has_info) {
            let units = self.logical_units(runs, self.run.plan.last);
            self.run.progress.publish_total(units);
        } else if publish && self.fixed {
            self.run
                .progress
                .publish_total(crate::base::statistics::repeated_units(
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

    pub(in crate::eval::execution) fn finish_operators(
        &mut self,
        runs: &mut Runs<'r, 'q, Q>,
    ) -> Result<(), ExecutionError> {
        enum Phase {
            Begin,
            Arguments(usize, Option<AnnotationBuilder>),
            Operands(usize),
            Local,
        }
        struct Frame {
            chain: usize,
            publish: bool,
            node: usize,
            phase: Phase,
            // What the chain itself noted at its steps. Go evaluates an operand over the whole range
            // before the operation, so the operands' notes and those of a window's arguments merge first.
            own: Option<AnnotationBuilder>,
        }
        impl Frame {
            fn new(chain: usize, publish: bool) -> Self {
                Self {
                    chain,
                    publish,
                    node: 0,
                    phase: Phase::Begin,
                    own: None,
                }
            }
        }
        let root = runs.len();
        let mut stack = AccountedVec::new(self.run.account, MemoryKind::Workspace);
        let mut current = Frame::new(root, false);
        let mut child_result: Option<(usize, Result<(), ExecutionError>)> = None;
        loop {
            let (owner, children) = if current.chain == root {
                (&mut *self, &mut *runs)
            } else {
                child_run(runs, current.chain)
            };
            let result = (|| -> Result<Option<(usize, bool)>, ExecutionError> {
                if let Some((id, result)) = child_result.take() {
                    let notes = children[id]
                        .as_mut()
                        .expect("completed operand")
                        .merge_notes(&mut owner.run);
                    if matches!(current.phase, Phase::Arguments(..)) {
                        notes.and(result)?;
                    } else if let Err(error) = result.and(notes) {
                        if let RuntimeState::Subquery(state) = &mut owner.states[current.node] {
                            state.blocked = true;
                            owner.run.progress.fail(0);
                        }
                        return Err(error);
                    }
                }
                while current.node < owner.nodes.len() {
                    match &mut current.phase {
                        Phase::Begin => {
                            if current.node == 0 {
                                current.own = Some(owner.run.take_notes());
                            } else if !matches!(
                                owner.nodes[current.node].operation,
                                Operation::Window(_)
                            ) && let Some(own) = current.own.take()
                            {
                                owner.run.merge_notes(own)?;
                            }
                            current.phase = if let Some(args) = &owner.arguments {
                                Phase::Arguments(
                                    0,
                                    args.before_finish(current.node, &mut owner.run),
                                )
                            } else {
                                Phase::Operands(0)
                            };
                        }
                        Phase::Arguments(index, input) => {
                            if let Some(id) = owner.arguments.as_mut().unwrap().next_finish(
                                current.node,
                                index,
                                input,
                                &mut owner.run,
                            )? {
                                return Ok(Some((id, false)));
                            }
                            current.phase = Phase::Operands(0);
                        }
                        Phase::Operands(next) => {
                            let child = match (owner.states.get(current.node), *next) {
                                (Some(RuntimeState::Binary(state)), 0) => Some((state.left, true)),
                                (Some(RuntimeState::Binary(state)), 1) => Some((state.right, true)),
                                (Some(RuntimeState::Subquery(state)), 0) if state.discarded() => {
                                    children[state.child]
                                        .as_mut()
                                        .expect("finished operand")
                                        .merge_notes(&mut owner.run)?;
                                    None
                                }
                                (Some(RuntimeState::Subquery(state)), 0) => {
                                    Some((state.child, state.bare_child().is_some()))
                                }
                                _ => None,
                            };
                            if child.is_some() {
                                *next += 1;
                                return Ok(child);
                            }
                            current.phase = Phase::Local;
                        }
                        Phase::Local => {
                            owner.finish_node(children, current.node)?;
                            current.node += 1;
                            current.phase = Phase::Begin;
                        }
                    }
                }
                if let Some(own) = current.own.take() {
                    owner.run.merge_notes(own)?;
                }
                owner.finish_marks(children)?;
                if current.chain != root {
                    owner.finish_work(children, current.publish)?;
                }
                Ok(None)
            })();
            let result = match result {
                Ok(Some((id, publish))) => {
                    stack.push(current);
                    current = Frame::new(id, publish);
                    continue;
                }
                Ok(None) => Ok(()),
                Err(error) => {
                    if let Some(own) = current.own.take() {
                        // A merge that fails must not hide the error.
                        let _ = owner.run.merge_notes(own);
                    }
                    if matches!(current.phase, Phase::Arguments(..))
                        && owner.run.plan.dynamic_smoothing()
                    {
                        let units = owner
                            .count_units(children, owner.run.plan.last, Credit::Arguments(true))
                            .expect("argument credits");
                        owner.run.progress.publish_total(units);
                    }
                    owner.record_failure(children, owner.run.plan.last, &error);
                    Err(error)
                }
            };
            let Some(parent) = stack.pop() else {
                return result;
            };
            child_result = Some((current.chain, result));
            current = parent;
        }
    }

    fn publication_views<'a>(
        &'a mut self,
        runs: &'a mut Runs<'r, 'q, Q>,
        ordinal: usize,
        drop_reserved: bool,
    ) -> Result<AccountedVec<LabelRef<'a>>, ExecutionError> {
        let (control, account) = (self.run.control, self.run.account);
        labels::publication_views(
            self.labels(runs, ordinal, control, account)?,
            drop_reserved,
            control,
            account,
        )
    }

    fn final_key<'a>(
        &'a mut self,
        runs: &'a mut Runs<'r, 'q, Q>,
        publication: &mut Publication,
        ordinal: usize,
        drop_reserved: bool,
    ) -> Result<usize, ExecutionError> {
        let (control, account) = (self.run.control, self.run.account);
        let hash = crate::model::label_hash::full_views(
            self.publication_views(runs, ordinal, drop_reserved)?
                .iter()
                .copied(),
            control,
            account,
        )?;
        publication.intern(
            ordinal,
            drop_reserved,
            hash,
            |key| {
                // Label-rewrite views borrow one scratch row. Copy only to compare equal hashes.
                let row = OwnedLabels::copy_from_checked(
                    &self.publication_views(runs, ordinal, drop_reserved)?,
                    account,
                    MemoryKind::Workspace,
                    control,
                )?;
                let prior = self.publication_views(runs, key.ordinal, key.drop_reserved)?;
                Ok(row.views_checked(account, control)?[..] == prior[..])
            },
            control,
            account,
        )
    }

    fn publication_binding<'a>(
        &'a mut self,
        runs: &'a mut Runs<'r, 'q, Q>,
        publication: &mut Publication,
        sample: &TickSample,
    ) -> Result<(usize, AccountedVec<LabelRef<'a>>), ExecutionError> {
        let ordinal = sample.ordinal;
        let id = if let Some(&id) = publication.ids.get(ordinal)
            && id != usize::MAX
        {
            id
        } else {
            let drop_reserved = match &self.states[self.root] {
                RuntimeState::Map(_)
                    if !self.run.compiled.options.delayed_name_removal
                        && matches!(
                            self.nodes[self.root].operation,
                            Operation::Map(MapOperator::Value(Map::Labels(_)))
                        ) =>
                {
                    false
                }
                RuntimeState::Histogram(_) => self.run.compiled.options.delayed_name_removal,
                RuntimeState::Binary(state) => state.drop_name(ordinal),
                _ => sample.drop_name,
            };
            self.final_key(runs, publication, ordinal, drop_reserved)?
        };
        let key = &publication.keys[id];
        Ok((
            id,
            self.publication_views(runs, key.ordinal, key.drop_reserved)?,
        ))
    }

    /// Whether a label call made the rows that this graph returns: with delayed name removal it is
    /// the only operator that joins the series of equal label sets.
    pub(in crate::eval::execution) fn merges_labels(&self) -> bool {
        let source = self.row_source();
        let labels = |map: &Map| matches!(map, Map::Labels(_));
        let mut index = self.root;
        while index != source {
            if matches!(&self.nodes[index].operation,
                Operation::Map(MapOperator::Value(map)) if labels(map))
            {
                return true;
            }
            index = self.nodes[index].children[0];
        }
        self.nodes[source]
            .operation
            .storage_input()
            .is_some_and(|plan| plan.maps.iter().any(labels))
    }

    /// The node that makes the root's rows. Ranking, sorting and value maps pass rows on, and with
    /// them equal label sets and removal marks that only the root's cleanup may resolve.
    fn row_source(&self) -> usize {
        let mut index = self.root;
        while matches!(
            self.states.get(index),
            Some(RuntimeState::Rule(state)) if state.forwards_ordinals()
        ) || matches!(
            &self.nodes[index].operation,
            Operation::Map(MapOperator::Value(_) | MapOperator::Sort(_))
        ) && !self
            .states
            .get(index)
            .is_some_and(RuntimeState::has_deferred_collisions)
        {
            index = self.nodes[index].children[0];
        }
        index
    }

    /// The map whose own label table gives the root's final labels, through nodes that pass
    /// their input's ordinals and labels on unchanged; or a window leaf whose fused maps do.
    fn identity_map(&self, runs: &Runs<'r, 'q, Q>) -> Option<(Option<usize>, usize)> {
        let (mut owner, mut chain, mut index) = (self, None, self.root);
        loop {
            match owner.states.get(index)? {
                RuntimeState::Map(state) => match state.labels.as_ref()? {
                    MapLabels::Forward => {}
                    labels => return labels.collision_classes().map(|_| (chain, index)),
                },
                RuntimeState::Window(state) => {
                    return state.label_checks.as_ref().map(|_| (chain, index));
                }
                RuntimeState::Stored(state) => {
                    return state.label_checks.as_ref().map(|_| (chain, index));
                }
                RuntimeState::Rule(state) if state.forwards_ordinals() => {}
                RuntimeState::Subquery(state) => {
                    let id = state.bare_child()?;
                    owner = runs[id].as_ref()?;
                    (chain, index) = (Some(id), owner.root);
                    continue;
                }
                _ => return None,
            }
            index = *owner.nodes[index].children.first()?;
        }
    }

    pub(in crate::eval::execution) fn mark_may_change(&self, runs: &Runs<'r, 'q, Q>) -> bool {
        self.mark_at_may_change(runs, self.root)
    }

    fn mark_at_may_change(&self, runs: &Runs<'r, 'q, Q>, mut index: usize) -> bool {
        let mut owner = self;
        loop {
            let node = &owner.nodes[index];
            if owner.skip
                || owner.blocked_before_input()
                || node.name_policy != NamePolicy::LastProductive
            {
                return false;
            }
            // A label call can adopt another input's mark only if their full keys can merge.
            // On a distinct roster its per-input writes are already determined.
            match &owner.states[index] {
                RuntimeState::Map(state) => {
                    if state.may_choose_representative() {
                        return true;
                    }
                }
                RuntimeState::Binary(state) => return state.inherits_late_mark(),
                RuntimeState::Subquery(state) => {
                    owner = runs[state.child].as_ref().unwrap();
                    index = owner.root;
                    continue;
                }
                RuntimeState::ComputedWindow(_) => {}
                RuntimeState::Rule(_)
                    if !matches!(
                        owner.run.compiled.expression.arena[node.ast].expression,
                        Expr::Aggregate {
                            operator: TokenKind::QUANTILE,
                            ..
                        }
                    ) => {}
                _ => return true,
            }
            index = node.children[0];
        }
    }

    fn can_publish_reserved(&self, mut index: usize) -> Result<bool, ExecutionError> {
        loop {
            let node = &self.nodes[index];
            match (
                &node.operation,
                &self.run.compiled.expression.arena[node.ast].expression,
            ) {
                (
                    Operation::Aggregate | Operation::Rule,
                    Expr::Aggregate {
                        operator,
                        grouping,
                        without,
                        ..
                    },
                ) if !matches!(
                    operator,
                    TokenKind::TOPK
                        | TokenKind::BOTTOMK
                        | TokenKind::LIMITK
                        | TokenKind::LIMIT_RATIO
                ) =>
                {
                    return Ok(!CompiledQuery::grouping_drops_metadata(
                        grouping.as_deref(),
                        *without,
                        self.run.control,
                        self.run.account,
                    )?);
                }
                (Operation::Map(MapOperator::Value(Map::Labels(_))), _) => return Ok(true),
                (Operation::Map(_) | Operation::Rule, _) => {
                    index = node.children[0];
                }
                _ => return Ok(true),
            }
        }
    }

    fn drive<S: OutputSink>(
        &mut self,
        ctx: &Context<'r, 'q, Q>,
        initial: &mut Inputs<'r, 'q>,
        runs: &mut Runs<'r, 'q, Q>,
        sync_order: &[usize],
        completed_body: &mut bool,
        sink: &mut S,
    ) -> Result<(), ExecutionError> {
        // An empty selection can omit runtime states but still owes operator annotations.
        if self.skip || self.run.plan.first > self.run.plan.last {
            self.finish_operators(runs)?;
            return self.finish_work(runs, true);
        }
        let delayed = self.run.compiled.options.delayed_name_removal;
        let root_state = self.states.get(self.root);
        let histogram_root = matches!(root_state, Some(RuntimeState::Histogram(_)));
        let computed_window = matches!(root_state, Some(RuntimeState::ComputedWindow(_)));
        let group_cleanup = if matches!(&self.nodes[0].operation, Operation::Window(spec) if spec.plan.delays_window_group_labels(delayed))
        {
            match root_state {
                Some(RuntimeState::Aggregate(_) | RuntimeState::ComputedAggregate(_)) => {
                    let Expr::Aggregate {
                        grouping, without, ..
                    } = &self.run.compiled.expression.arena[self.nodes[self.root].ast].expression
                    else {
                        unreachable!("aggregate root")
                    };
                    !CompiledQuery::grouping_drops_metadata(
                        grouping.as_deref(),
                        *without,
                        self.run.control,
                        self.run.account,
                    )?
                }
                // Ranking preserves its selected row's mark. A label write can clear it.
                Some(RuntimeState::Rule(_) | RuntimeState::Map(_)) => self
                    .nodes
                    .iter()
                    .any(|node| matches!(node.operation, Operation::Aggregate)),
                _ => false,
            }
        } else {
            false
        };
        let label_output = matches!(
            self.nodes[self.root].operation,
            Operation::Map(MapOperator::Value(Map::Labels(_)))
        );
        let unary_output = matches!(
            self.nodes[self.root].operation,
            Operation::Map(MapOperator::Value(Map::Negate))
        );
        let merge_output = label_output
            || unary_output
            || self
                .selection
                .and_then(|s| s.selector_clock.as_ref())
                .is_some_and(|clock| clock.merge_output);
        let invariant_merge = merge_output
            && (!delayed || label_output)
            && MatrixConsumer::at(
                self.nodes[self.root].ast,
                self.run.compiled,
                self.run.scope.prepared,
                self.run.control,
            )? == MatrixConsumer::RootInvariant;
        // A computed roster can acquire colliding groups after its first tick.
        let aggregate_aliases = match root_state {
            Some(RuntimeState::Aggregate(state)) => state
                .collisions
                .as_ref()
                .is_some_and(|collisions| collisions.has_collisions()),
            Some(RuntimeState::ComputedAggregate(_)) => delayed,
            _ => false,
        };
        let row_source = self.row_source();
        let delayed_publication = delayed
            && (matches!(
                self.nodes[self.root].name_policy,
                NamePolicy::LastProductive | NamePolicy::Drop
            ) || self
                .states
                .get(row_source)
                .is_some_and(RuntimeState::has_deferred_collisions)
                || matches!(
                    self.nodes[row_source].operation,
                    Operation::Binary
                        | Operation::Window(_)
                        | Operation::Subquery
                        | Operation::Info
                )
                || matches!(
                    self.nodes[self.root].operation,
                    Operation::Map(MapOperator::Sort(_))
                ));
        let mut publication = (merge_output
            || histogram_root
            || computed_window
            || group_cleanup
            || aggregate_aliases
            || delayed_publication)
            .then(|| Publication::new(self.run.account));
        let late = delayed
            && self.mark_may_change(runs)
            && self.run.plan.first < self.run.plan.last
            && !self.nodes[self.root].fixed
            && self.can_publish_reserved(self.root)?;
        let mut provisional = late
            .then(|| AccountedVec::<Option<bool>>::new(self.run.account, MemoryKind::Workspace));
        if late && !sink.supports_final_identity() {
            return Err(ExecutionError::output(
                crate::model::result::OutputError::FinalIdentityUnavailable,
                self.run.account,
            ));
        }
        let mut cleanup_duplicate = false;
        // Go's cleanup drops reserved labels after the whole evaluation, so its failure waits
        // for the last tick and keeps the annotations; a later evaluation error still wins.
        let mut cleanup_failure = None;
        let ordinal_major = self.fixed
            && self.nodes[self.root].fixed
            && provisional.is_none()
            && publication.is_none()
            && self
                .selection
                .is_some_and(|labels| labels.selector_clock.is_some())
            && !matches!(&self.nodes[self.root].operation, Operation::Stored(_));
        let mut ordinal_owner = None;
        let roster = self.roster;
        let mut source_labels = Graph::source_projection(&self.nodes[self.root].operation)
            .filter(|_| {
                !ordinal_major && publication.is_none() && provisional.is_none() && !computed_window
            })
            .map(|projection| {
                (
                    projection,
                    AccountedVec::new(self.run.account, MemoryKind::Workspace),
                )
            });
        // A stored projection is fixed for the roster. Remember only a dense
        // prefix of delivered IDs. Holes cost a repeat projection, never a bitmap.
        let reuse_labels = source_labels.is_some() && sink.retains_series_labels();
        // Other merges own their identities; this one serves roots that publish source ordinals.
        // One tick has no later step to join, and its duplicates already failed.
        let mut merge_classes = !delayed
            && self.run.plan.first < self.run.plan.last
            && !ordinal_major
            && publication.is_none()
            && provisional.is_none()
            && !computed_window;
        let mut class_series: Option<ClassSeries> = None;
        let mut delivered = 0;
        let snapshots = ctx.catalog.query().needs_row_snapshots();
        let mut tick = Some(self.run.plan.first);
        while let Some(time) = tick {
            let mut fixed_unwrap_failed = false;
            let mut row = Row::new(self.run.control, self.run.account);
            row.begin()?;
            let tick_result = (|| {
                let id = runs.len();
                let produced =
                    Self::dispatch(ctx, initial, runs, Some(self), id, Some(time), &mut row)?
                        .expect("completed tick");
                let owner = match produced {
                    Produced::Blocked => {
                        fixed_unwrap_failed = self.fixed
                            && !self.has_binary
                            && self.arguments.is_none()
                            && self.invariant_unwrap_failed();
                        return Ok(());
                    }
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
                            emit_series_point(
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
                    let (control, account) = (self.run.control, self.run.account);
                    // Go cleans a one-step matrix before selecting its histogram lane for an instant vector.
                    let mixed_instant = (delayed || merge_output)
                        && publication.is_some()
                        && self.run.scope.prepared.header.value_type == ValueType::Vector
                        && vector
                            .samples
                            .iter()
                            .any(|s| matches!(s.value.as_ref(), SampleValueRef::Float(_)))
                        && vector
                            .samples
                            .iter()
                            .any(|s| !matches!(s.value.as_ref(), SampleValueRef::Float(_)));
                    if let Some(index) = publication.as_mut().filter(|_| mixed_instant) {
                        for sample in &vector.samples {
                            if cleanup_failure.is_some() {
                                break;
                            }
                            let (id, _) = match self.publication_binding(runs, index, sample) {
                                Err(ExecutionError::Evaluation(error))
                                    if delayed && is_reserved_name_failure(&error) =>
                                {
                                    cleanup_failure = Some(ExecutionError::Evaluation(error));
                                    break;
                                }
                                binding => binding?,
                            };
                            cleanup_duplicate |=
                                index.observe(id, time, sample.value.as_ref().kind_bit());
                        }
                    }
                    for sample in &mut vector.samples {
                        if cleanup_failure.is_some() {
                            // The query fails at the end; nothing more is published.
                            break;
                        }
                        let owned_labels;
                        let (series_id, labels): (_, &[_]) = if let Some(marks) = &mut provisional {
                            let ordinal = sample.ordinal;
                            if marks.len() <= ordinal {
                                marks.resize(ordinal + 1, None);
                            }
                            marks[ordinal] = Some(sample.drop_name);
                            owned_labels = self.publication_views(runs, ordinal, false)?;
                            (ordinal, &owned_labels)
                        } else if let Some(publication) = &mut publication {
                            let (id, labels) =
                                match self.publication_binding(runs, publication, sample) {
                                    Err(ExecutionError::Evaluation(error))
                                        if delayed && is_reserved_name_failure(&error) =>
                                    {
                                        cleanup_failure = Some(ExecutionError::Evaluation(error));
                                        break;
                                    }
                                    binding => binding?,
                                };
                            let duplicate = if mixed_instant {
                                if sample.value.as_ref().kind_bit() == 1
                                    && publication.keys[id].kinds & 2 != 0
                                {
                                    continue;
                                }
                                false
                            } else {
                                publication.observe(id, time, sample.value.as_ref().kind_bit())
                            };
                            // An immediate matrix function checks all productive series after evaluation.
                            let duplicate = duplicate
                                || (computed_window
                                    && !delayed
                                    && publication.keys[id].ordinal != sample.ordinal);
                            if duplicate {
                                if delayed || computed_window || merge_output {
                                    cleanup_duplicate = true;
                                    continue;
                                }
                                return Err(EvaluationError::Invalid(
                                    crate::histogram::call::DUPLICATE_LABELSET,
                                )
                                .into());
                            }
                            owned_labels = labels;
                            (id, &owned_labels)
                        } else {
                            if merge_classes {
                                // Labels exist once a sample does, also in a bare subquery.
                                merge_classes = false;
                                class_series =
                                    self.identity_map(runs).map(|(chain, node)| ClassSeries {
                                        chain,
                                        node,
                                        first: None,
                                    });
                            }
                            let id = match &mut class_series {
                                Some(classes) => {
                                    classes.id(self, runs, sample.ordinal, control, account)?
                                }
                                None => sample.ordinal,
                            };
                            if let Some((projection, labels)) = &mut source_labels {
                                if id < delivered {
                                    (id, &[])
                                } else {
                                    let series = &roster[sample.ordinal].value;
                                    collect_projected_labels(series, *projection, labels, control)?;
                                    (id, labels)
                                }
                            } else {
                                owned_labels =
                                    self.labels(runs, sample.ordinal, control, account)?;
                                (id, &owned_labels)
                            }
                        };
                        emit_series_point(
                            sink,
                            series_id,
                            labels,
                            SampleRef {
                                time_ms: vector.time_ms,
                                start_time_ms: 0,
                                value: sample.value.as_ref(),
                            },
                            control,
                            account,
                        )?;
                        if reuse_labels && series_id == delivered {
                            delivered += 1;
                        }
                        account.output(1);
                    }
                    Ok::<_, ExecutionError>(())
                })();
                self.states[owner].restore_output(vector);
                publish
            })()
            .and_then(|()| {
                self.states
                    .iter_mut()
                    .find_map(|state| match state {
                        RuntimeState::Clock(state) => state.take_failure(),
                        _ => None,
                    })
                    .map_or(Ok(()), Err)
            });
            if snapshots {
                if let Some((_root, children)) = sync_order.split_last() {
                    for &id in children {
                        if let Some(child) = &mut runs[id] {
                            child.sync_resources();
                        }
                    }
                } else {
                    for child in runs.iter_mut().flatten() {
                        child.sync_resources();
                    }
                }
                self.sync_resources();
            }
            row.end();
            if fixed_unwrap_failed && tick_result.is_ok() {
                let copies = self.run.plan.fixed.expect("fixed graph").copies;
                self.run.progress.fail(self.units_for_copies(copies));
                break;
            }
            if self.has_binary || self.arguments.is_some() {
                let units = if tick_result.is_ok() {
                    Some(self.logical_units(runs, time))
                } else {
                    self.failure_units(runs, time)
                };
                if let Some(units) = units {
                    self.run.progress.publish_total(units);
                }
            } else if self.fixed && tick_result.is_ok() && !(invariant_merge && cleanup_duplicate) {
                self.run.progress.publish_total(self.own_units(time));
            }
            tick_result?;
            tick = time
                .checked_add(self.run.plan.schedule.step_ms)
                .filter(|next| *next <= self.run.plan.last);
        }
        if let Some(owner) = ordinal_owner {
            let (control, account) = (self.run.control, self.run.account);
            let vector = self.states[owner].take_output();
            let publish = (|| {
                for sample in &vector.samples {
                    let mut time = self.run.plan.first;
                    while time <= self.run.plan.last {
                        let labels = self.labels(runs, sample.ordinal, control, account)?;
                        emit_series_point(
                            sink,
                            sample.ordinal,
                            &labels,
                            SampleRef {
                                time_ms: time,
                                start_time_ms: 0,
                                value: sample.value.as_ref(),
                            },
                            control,
                            account,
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
        // A failure inside the invariant expression precedes replication and its logical credits.
        self.finish_operators(runs)?;
        self.finish_work(runs, !(invariant_merge && cleanup_duplicate))?;
        // Go fails before the fixed expression returns its annotations.
        if matches!(&self.states[self.root], RuntimeState::Map(state)
            if state.invariant_error(MatrixConsumer::RootInvariant))
        {
            return Err(EvaluationError::Invalid("unexpected number of samples").into());
        }
        *completed_body = delayed;
        if let Some(failure) = cleanup_failure {
            return Err(failure);
        }
        if cleanup_duplicate {
            return Err(
                EvaluationError::Invalid(crate::histogram::call::DUPLICATE_LABELSET).into(),
            );
        }
        if let Some(marks) = provisional {
            let (control, account) = (self.run.control, self.run.account);
            let mut final_keys = Publication::new(account);
            for (ordinal, mark) in marks.into_iter().enumerate() {
                let Some(mark) = mark else {
                    continue;
                };
                control.check()?;
                let mark = self.final_drop_name(runs, ordinal, mark);
                let id = self.final_key(runs, &mut final_keys, ordinal, mark)?;
                sink.final_identity(
                    ordinal,
                    final_keys.keys[id].ordinal,
                    &self.publication_views(runs, ordinal, mark)?,
                    control,
                    account,
                )
                .map_err(|error| ExecutionError::output(error, account))?;
            }
        }
        Ok(())
    }
}
