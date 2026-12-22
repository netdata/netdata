// SPDX-License-Identifier: GPL-3.0-or-later
//! Plan and execute typed operators on the prepared query clock.
use super::*;
use crate::{
    base::statistics::PrimaryProgress,
    eval::series::selector::SelectorValue,
    functions::pointwise::PointwiseFunction,
    functions::range::numeric::NumericRangeFunction,
    functions::range::rates::RateFunction,
    functions::range::reduce::FoldKind,
    functions::range::rolling::{RollingOperator, WindowSchedule, WindowWork},
    functions::range::windows::WindowOperator,
    model::annotations::AnnotationKind,
    model::value::SampleValueRef,
    plan::scopes::Grid,
};
use std::ops::ControlFlow;

mod graph;
mod group;
mod labels;
use crate::frontend::bytes::Bytes;
use labels::SeriesRoot;
mod maps;
mod matrix;
use maps::{Map, MapEffects, map_labels, projection_collisions};
mod numeric;
mod parameter_aggregates;
use numeric::NumericWindow;
mod stored_window;
use stored_window::StoredWindow;
mod subquery;
mod window;

mod graph_compile;
use graph_compile::{BinaryParents, Fragment, compile_operands};

#[cfg(test)]
mod tests;

pub(super) enum PreparedQuery<'q> {
    Graph(AccountedVec<graph::Graph<'q>>),
    Scalar(scalar::ScalarPlan<'q>),
    Matrix(matrix::MatrixPlan),
    InactiveGrid,
}

impl<'q> PreparedQuery<'q> {
    pub(super) fn prepare(
        query: &'q CompiledQuery,
        prepared: &Prepared<'_>,
        control: &Control,
        account: &'q QueryAccounting,
    ) -> Result<Self, ExecutionError> {
        let header = prepared.evaluator_header();
        if header.end_ms < header.start_ms || header.step_ms == 0 {
            // Go activates the evaluation grid after Select and before reaching the expression.
            return Ok(Self::InactiveGrid);
        }
        if let Some(plan) = scalar::ScalarPlan::prepare(query, prepared, control, account)? {
            return Ok(Self::Scalar(plan));
        }
        let root =
            query
                .expression
                .arena
                .unparenthesized(query.expression.root, control, account)?;
        let fragment = if matches!(
            query.expression.arena[root].expression,
            Expr::Subquery { .. }
        ) {
            Fragment::BareSubquery {
                ast: root,
                inner: prepared.subquery_scope(root, control, account)?,
            }
        } else {
            let (series_root, input) =
                SeriesRoot::from_expression(query, prepared, root, control, account)?;
            if vector_vector_binary(query, root) {
                Fragment::Binary {
                    ast: root,
                    grid: None,
                    parents: None,
                }
            } else if let Some(graph) = graph::Graph::selection(
                query,
                prepared,
                series_root,
                input,
                query.expression.root,
                None,
                control,
                account,
            )? {
                Fragment::Ready(graph)
            } else if let Some(plan) =
                matrix::MatrixPlan::prepare(query, prepared, control, account)?
            {
                return Ok(Self::Matrix(plan));
            } else {
                Plan::prepare(
                    query,
                    prepared,
                    series_root,
                    input,
                    query.expression.root,
                    false,
                    None,
                    control,
                    account,
                )?
            }
        };
        compile_operands(fragment, query, prepared, control, account).map(Self::Graph)
    }

    #[allow(clippy::too_many_arguments)]
    pub(super) fn run<Q: QueryProvider, S: OutputSink>(
        mut self,
        query: &'q CompiledQuery,
        catalog: &Catalog<'q, Q>,
        scope: EvaluationScope<'_>,
        control: &Control,
        account: &QueryAccounting,
        sink: &mut S,
        notes: &mut Annotations,
    ) -> Result<(), ExecutionError> {
        let result = match &mut self {
            Self::Graph(plan) => {
                graph::Graph::run(plan, query, catalog, scope, control, account, sink, notes)
            }
            Self::Scalar(plan) => plan.run(scope, control, account, sink),
            Self::Matrix(plan) => plan.run(query, catalog, scope, control, account, sink, notes),
            Self::InactiveGrid => {
                scope
                    .prepared
                    .activate(scope.prepared.evaluator_header(), control, account)?;
                Ok(())
            }
        };
        // Plain evaluator panics discard incomplete notes. Expansion errors carry their own.
        if matches!(
            &result,
            Err(ExecutionError::Evaluation(
                EvaluationError::Runtime(_) | EvaluationError::Storage(StorageError::Provider(_))
            ))
        ) {
            *notes = Annotations::default();
        }
        result
    }
}

#[derive(Clone, Copy, PartialEq)]
enum Operator {
    Raw,
    Single(StoredWindow),
    Window(WindowOperator),
    Numeric(NumericWindow),
}

impl Operator {
    fn labels(self) -> LabelProjection {
        let preserves_name = match self {
            Self::Raw => return LabelProjection::All,
            Self::Single(window) => return window.labels(),
            Self::Window(WindowOperator::Select(kind)) => kind.preserves_name(),
            Self::Window(WindowOperator::Last | WindowOperator::SmoothedSelector) => true,
            _ => false,
        };
        if preserves_name {
            LabelProjection::All
        } else {
            LabelProjection::DropReserved
        }
    }

    fn moving(
        function: RangeFunction,
        parameters: [f64; 2],
        start_timestamps: bool,
        histogram_resets: bool,
        anchored: bool,
    ) -> Self {
        let operator = match function {
            RangeFunction::Numeric(kind) => {
                return Self::Numeric(NumericWindow { kind, parameters });
            }
            RangeFunction::Rate(RateFunction::Extrapolated(kind)) => {
                WindowOperator::Rolling(RollingOperator::Extrapolated {
                    kind,
                    start_timestamps: start_timestamps
                        && kind != crate::functions::range::float::RateKind::Delta,
                })
            }
            RangeFunction::Rate(RateFunction::Instant { counter }) => WindowOperator::Instant {
                counter,
                start_timestamps,
            },
            RangeFunction::Fold(
                kind @ (FoldKind::Avg | FoldKind::Sum | FoldKind::Stdvar | FoldKind::Stddev),
            ) => WindowOperator::Rolling(RollingOperator::Numeric(kind)),
            RangeFunction::Fold(
                kind @ (FoldKind::First
                | FoldKind::Min
                | FoldKind::Max
                | FoldKind::TsFirst
                | FoldKind::TsLast
                | FoldKind::TsMin
                | FoldKind::TsMax),
            ) => WindowOperator::Select(kind),
            RangeFunction::Fold(kind @ (FoldKind::Changes | FoldKind::Resets)) => {
                WindowOperator::Transitions {
                    kind,
                    start_timestamps,
                    histogram_resets,
                    anchored,
                }
            }
            RangeFunction::Fold(FoldKind::Count) => WindowOperator::Count,
            RangeFunction::Fold(FoldKind::Last) => WindowOperator::Last,
            RangeFunction::Fold(FoldKind::Present) => WindowOperator::Present,
        };
        Self::Window(operator)
    }
}

#[derive(Clone, Copy)]
pub(super) struct FixedRaw {
    lookup_ms: i64,
    copies: i64,
    // The window is read once at the lookup and its function is called again on every tick.
    per_tick: bool,
    // One lookup serves all ticks, but Go repeats it on every tick (an aggregation parameter).
    reads_per_tick: bool,
}

#[derive(Clone, Copy, PartialEq, Eq)]
enum MatrixCall {
    Window,
    RejectedModifier,
    ExhaustedScalar,
    AbsenceCapacity,
    Generic(RangeFunction),
}

impl MatrixCall {
    fn finish_generic(
        self,
        prepared: &Prepared<'_>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        match self {
            Self::Generic(RangeFunction::Rate(RateFunction::Extrapolated(_))) => {
                let text = crate::model::label_sets::formatted(
                    format_args!(
                        "unexpected error: interface conversion: parser.Expr is *parser.ParenExpr, not *parser.MatrixSelector"
                    ),
                    control,
                    account,
                )?;
                Err(EvaluationError::WrappedRuntime(text).into())
            }
            Self::Generic(RangeFunction::Rate(RateFunction::Instant { .. })) => prepared
                .index_error(0, 0, control, account)
                .map_err(Into::into),
            _ => Ok(()),
        }
    }
}

#[derive(Clone)]
pub(super) struct Plan {
    selector: NodeId,
    argument: NodeId,
    root: SeriesRoot,
    fold: NodeId,
    operator: Operator,
    matrix_call: MatrixCall,
    statistics_only: bool,
    projection: LabelProjection,
    maps: AccountedVec<Map>,
    parameter_nodes: [Option<NodeId>; 2],
    aggregate: Option<NodeId>,
    fixed: Option<FixedRaw>,
    map_grid: Grid,
    schedule: WindowSchedule,
    first: i64,
    last: i64,
}

pub(super) type RangeOperands = AccountedVec<(usize, scalar::OperandPlan)>;

struct FoldRun<'a> {
    plan: &'a Plan,
    compiled: &'a CompiledQuery,
    scope: EvaluationScope<'a>,
    progress: &'a PrimaryProgress<'a>,
    notes: &'a mut AnnotationBuilder,
    map_effects: MapEffects<'a>,
    control: &'a Control,
    account: &'a QueryAccounting,
    work: WindowWork,
    numeric_scratch: AccountedVec<u64>,
    range_failure: Option<AccountedBox<numeric::RangeFailure>>,
    raw_headers: Option<AccountedBox<AccountedVec<crate::eval::series::selector::HeaderValue>>>,
}

impl FoldRun<'_> {
    /// The position of a range function's argument. Go puts a synthetic matrix selector without a
    /// position in place of a subquery (`evalSubquery`), so its annotations point at 1:1.
    fn argument_span(&self, argument: NodeId) -> crate::frontend::Span {
        let node = &self.compiled.expression.arena[argument];
        if argument == self.plan.fold || matches!(node.expression, Expr::Subquery { .. }) {
            crate::frontend::Span::default()
        } else {
            node.span
        }
    }

    fn take_notes(&mut self) -> AnnotationBuilder {
        std::mem::replace(self.notes, AnnotationBuilder::new(self.account))
    }

    fn merge_notes(&mut self, later: AnnotationBuilder) -> Result<(), ExecutionError> {
        self.notes.merge(
            later,
            &self.compiled.expression.source,
            Some(self.control),
            self.account,
        )?;
        Ok(())
    }

    fn window_notes(
        &mut self,
        kinds: &[Option<AnnotationKind>],
        metric: &[u8],
    ) -> Result<(), ExecutionError> {
        let span = self.argument_span(self.plan.argument);
        for kind in kinds.iter().copied().flatten() {
            self.notes.add(
                kind,
                metric,
                span,
                &self.compiled.expression.source,
                self.control,
                self.account,
            )?;
        }
        Ok(())
    }

    /// The metric name that an aggregation sees on a member. A function that drops the name has
    /// removed it, unless the removal is delayed to the end of the query.
    fn member_name<'n>(&self, name: &'n [u8], drop_name: bool) -> &'n [u8] {
        if drop_name && !self.compiled.options.delayed_name_removal {
            b""
        } else {
            name
        }
    }

    fn group_annotation(
        &mut self,
        root: NodeId,
        kind: AnnotationKind,
        metric: &[u8],
    ) -> Result<(), ExecutionError> {
        let expression = &self.compiled.expression;
        let Expr::Aggregate {
            expression: Some(child),
            ..
        } = &expression.arena[root].expression
        else {
            unreachable!("grouped aggregate")
        };
        let child = self.scope.prepared.preprocessing.child(
            expression,
            root,
            *child,
            self.control,
            self.account,
        )?;
        self.notes.add(
            kind,
            metric,
            expression.arena[child].span,
            &expression.source,
            self.control,
            self.account,
        )?;
        Ok(())
    }

    fn annotations(
        &mut self,
        result: &crate::functions::range::step::Output,
        quantile: Option<f64>,
        metric: &[u8],
    ) -> Result<(), ExecutionError> {
        if !result.invalid_quantile && result.annotations.iter().all(Option::is_none) {
            return Ok(());
        }
        let expression = &self.compiled.expression;
        let Expr::Call { arguments, .. } = &expression.arena[self.plan.fold].expression else {
            unreachable!("numeric range call")
        };
        let id = self.scope.prepared.preprocessing.child(
            expression,
            self.plan.fold,
            arguments[0],
            self.control,
            self.account,
        )?;
        let span = self.argument_span(id);
        if result.invalid_quantile {
            self.notes.add_invalid_quantile(
                quantile.expect("ranked quantile parameter"),
                span,
                &expression.source,
                self.control,
                self.account,
            )?;
        }
        for kind in result.annotations.into_iter().flatten() {
            self.notes.add(
                kind,
                metric,
                span,
                &expression.source,
                self.control,
                self.account,
            )?;
        }
        Ok(())
    }

    fn credit_input(
        &self,
        time: i64,
        units: u64,
        present: bool,
        first_label: Option<&[u8]>,
    ) -> Result<(), ExecutionError> {
        self.progress.add(units);
        self.scope.prepared.sample_statistics_time(
            self.plan.fold,
            time,
            self.control,
            self.account,
        )?;
        if present && self.plan.projection != LabelProjection::All {
            crate::plan::rules::check_reserved_name(first_label, self.account, self.control)?;
        }
        Ok(())
    }

    fn value<'v, 'n>(
        &mut self,
        ordinal: usize,
        time: i64,
        value: Option<SampleValueRef<'v>>,
        units: u64,
        name: &[u8],
        first_label: Option<&[u8]>,
        metric_at: impl Fn(NodeId) -> Result<Bytes<'n>, ExecutionError>,
    ) -> Result<Option<SelectorValue<'v>>, ExecutionError> {
        let reached =
            self.value_reaching(ordinal, time, value, units, name, first_label, metric_at)?;
        Ok(reached.0)
    }

    /// Also how many fused maps produced a value; `None` when the function produced none.
    fn value_reaching<'v, 'n>(
        &mut self,
        ordinal: usize,
        time: i64,
        value: Option<SampleValueRef<'v>>,
        units: u64,
        name: &[u8],
        first_label: Option<&[u8]>,
        metric_at: impl Fn(NodeId) -> Result<Bytes<'n>, ExecutionError>,
    ) -> Result<(Option<SelectorValue<'v>>, Option<usize>), ExecutionError> {
        self.credit_input(time, units, value.is_some(), first_label)?;
        let Some(value) = value else {
            return Ok((None, None));
        };
        if let Operator::Window(WindowOperator::Rolling(
            RollingOperator::Extrapolated { kind, .. } | RollingOperator::Extended { kind, .. },
        )) = self.plan.operator
            && RateFunction::Extrapolated(kind).checks_counter_name()
            && matches!(value, SampleValueRef::Float(_))
            && crate::functions::range::rates::possible_non_counter_name(name)
        {
            self.window_notes(&[Some(AnnotationKind::PossibleNonCounter)], name)?;
        }
        if self.map_effects.is_empty() {
            return Ok((Some(SelectorValue::Borrowed(value)), Some(0)));
        }
        let point = SampleRef {
            time_ms: time,
            start_time_ms: 0,
            value,
        };
        let (value, reached) =
            self.map_effects
                .apply_reaching(point.into(), time, ordinal, metric_at)?;
        Ok((
            value.map(|result| match result.as_ref() {
                SampleValueRef::Float(value) => {
                    SelectorValue::Borrowed(SampleValueRef::Float(value))
                }
                _ => result,
            }),
            Some(reached),
        ))
    }
}

impl Plan {
    fn computed_clock(
        selector: NodeId,
        root: NodeId,
        grid: Grid,
        account: &QueryAccounting,
    ) -> Self {
        Self {
            selector,
            argument: root,
            root: SeriesRoot::Values,
            fold: root,
            operator: Operator::Raw,
            matrix_call: MatrixCall::Window,
            statistics_only: false,
            projection: LabelProjection::All,
            maps: AccountedVec::new(account, MemoryKind::Workspace),
            parameter_nodes: [None; 2],
            aggregate: None,
            fixed: None,
            map_grid: grid,
            schedule: WindowSchedule {
                step_ms: grid.interval_ms,
                width: 0,
                range_ns: 0,
                max_windows: 0,
            },
            first: grid.start_ms,
            last: grid.end_ms,
        }
    }

    /// Whether this leaf's rows carry a name removal: its function drops the name, or it still
    /// publishes every label (a nested leaf under delayed removal) and a fused map drops it.
    fn marks_name_drop(&self) -> bool {
        self.operator.labels() != LabelProjection::All
            || (self.projection == LabelProjection::All
                && map_labels(&self.maps, LabelProjection::All, false) != LabelProjection::All)
    }

    fn graph_window_maps(&self, delayed: bool) -> bool {
        self.maps.iter().any(|map| {
            matches!(map, Map::Labels(_))
                || (!delayed && matches!(map, Map::Negate))
                || map.sourced()
                || (self.aggregate.is_none() && matches!(map, Map::Histogram { .. }))
        })
    }

    fn prepare<'q>(
        query: &'q CompiledQuery,
        prepared: &Prepared,
        mut series_root: SeriesRoot,
        input: NodeId,
        root_ast: NodeId,
        force_graph: bool,
        grid_override: Option<Grid>,
        control: &Control,
        account: &'q QueryAccounting,
    ) -> Result<Fragment<'q>, ExecutionError> {
        let unsupported =
            || EvaluationError::Unsupported("streaming evaluator does not cover this expression");
        let requested_grid =
            grid_override.unwrap_or_else(|| Grid::from(prepared.evaluator_header()));
        let instant = grid_override.is_none() && prepared.header.step_ms == 0;
        let reversed = requested_grid.interval_ms < 0;
        // A signed millisecond embedding interval can wrap during conversion to nanoseconds.
        // Only a proved finite first row is executable on a forward clock.
        let grid = if reversed {
            Grid {
                end_ms: requested_grid.start_ms,
                interval_ms: 1,
                ..requested_grid
            }
        } else {
            requested_grid
        };
        if !grid.forward_without_wrap()
            || (grid_override.is_none()
                && !instant
                && (prepared.header.value_type != ValueType::Matrix
                    || requested_grid.interval_ms != prepared.header.step_ms))
        {
            return Err(unsupported().into());
        }
        let arena = &query.expression.arena;
        let root = input;
        let mut node = input;
        let mut inner_grid = grid;
        let map_grid = inner_grid;
        let mut graph_maps =
            AccountedVec::<(NodeId, graph::MapOperator)>::new(account, MemoryKind::Workspace);
        if has_graph_input(query, node, control, account)? {
            while !matches!(
                arena[node].expression,
                Expr::Aggregate { .. } | Expr::Selector(_)
            ) && !vector_vector_binary(query, node)
                && !number_leaf(query, node)
            {
                let ast = node;
                let Some((operator, child)) =
                    graph::MapOperator::parse(ast, query, prepared, control, account)?
                else {
                    return Err(unsupported().into());
                };
                if let Some(operator) = operator {
                    graph_maps.push((ast, operator));
                }
                node = child;
            }
        }
        let aggregate = match &arena[node].expression {
            Expr::Aggregate {
                expression: Some(child),
                ..
            } if graph_aggregate(&arena[node].expression) => {
                let root = node;
                node = arena.unparenthesized(*child, control, account)?;
                Some(root)
            }
            _ => None,
        };
        if matches!(series_root, SeriesRoot::AbsentOverTime(_)) && aggregate.is_some() {
            return Err(unsupported().into());
        }
        let (mut node, graph_leaf) = if vector_vector_binary(query, node)
            || number_leaf(query, node)
            || force_graph
            || aggregate.is_some()
            || !graph_maps.is_empty()
        {
            graph_input(query, node, prepared, control, account)?
        } else {
            (node, None)
        };
        if let Some(node) = graph_leaf {
            if reversed {
                return Err(unsupported().into());
            }
            if number_leaf(query, node) {
                let number =
                    match scalar::OperandPlan::prepare(query, prepared, node, control, account)? {
                        Some(number) => number,
                        None => scalar::prepare_graph_number(
                            query, prepared, node, false, control, account,
                        )?
                        .ok_or_else(unsupported)?,
                    };
                let mut plan = Self::computed_clock(node, root, map_grid, account);
                map_grid
                    .end_ms
                    .checked_sub(map_grid.start_ms)
                    .ok_or_else(unsupported)?;
                plan.last = map_grid.last_or_end();
                plan.aggregate = aggregate;
                plan.root = series_root;
                let graph = graph::Graph::raw(
                    plan,
                    graph_maps,
                    map_grid,
                    query.options.delayed_name_removal,
                    query,
                    prepared,
                    control,
                    root_ast,
                    account,
                    graph::GraphInput::Number(number),
                )?;
                return Ok(Fragment::Ready(graph));
            }
            if vector_vector_binary(query, node) {
                return Ok(Fragment::Binary {
                    ast: node,
                    grid: grid_override,
                    parents: Some(BinaryParents {
                        series_root,
                        aggregate,
                        maps: graph_maps,
                        root_ast,
                    }),
                });
            }
            let Expr::Selector(selector) = &arena[node].expression else {
                unreachable!("raw graph leaf")
            };
            if selector.smoothed
                && aggregate.is_none()
                && force_graph
                && let Some(graph) = graph::Graph::selection(
                    query,
                    prepared,
                    series_root,
                    input,
                    root_ast,
                    grid_override,
                    control,
                    account,
                )?
            {
                return Ok(Fragment::Ready(graph));
            }
            let root = aggregate.unwrap_or(node);
            let lookback_ms = prepared.lookback_ms(query.options.lookback_ms);
            let source = Grid::from(prepared.scope_header(node, prepared.evaluator_header()));
            let reference = prepared.timestamp(node, &selector.modifiers);
            let source_clock = query.timestamp_selectors[node.0];
            // Aggregate parameters skip invariant wrapping. Their numeric @ establishes the
            // initial offset, while a direct timestamp call uses the reference on each tick.
            let fixed = reference.is_some() && (source.start_ms == source.end_ms || source_clock);
            let offset_ns = prepared.selector_lookup_offset(
                node,
                &selector.modifiers,
                source.start_ms,
                source.start_ms,
                source_clock,
            );
            let fixed_lookup = if fixed {
                // Go computes a fixed lookup through a nanosecond duration, even when it wraps.
                let lookup = prepared.selector_lookup_ms(
                    node,
                    &selector.modifiers,
                    source.start_ms,
                    source.start_ms,
                    query.timestamp_selectors[node.0],
                );
                lookup.checked_sub(lookback_ms).map(|_| lookup)
            } else {
                None
            };
            let graph_grid = if fixed {
                map_grid
            } else {
                map_grid
                    .offset(offset_ns / 1_000_000)
                    .ok_or_else(unsupported)?
            };
            let span = graph_grid.end_ms.checked_sub(graph_grid.start_ms);
            if !matches!(series_root, SeriesRoot::Values | SeriesRoot::Absent(_))
                || lookback_ms < 0
                || (!fixed
                    && prepared.preprocessing.visited[node.0]
                    && selector.modifiers.start_or_end.is_some())
                || (fixed && fixed_lookup.is_none())
                || graph_grid.interval_ms <= 0
                || span.is_none()
                || graph_grid.start_ms.checked_sub(lookback_ms).is_none()
                || !graph_grid.steps().is_ok_and(|steps| steps >= 0)
            {
                return Err(unsupported().into());
            }
            let fixed = fixed_lookup.map(|lookup_ms| FixedRaw {
                lookup_ms,
                copies: graph_grid.steps().expect("checked raw selector grid"),
                per_tick: false,
                reads_per_tick: source.start_ms != source.end_ms,
            });
            let last = graph_grid.last_or_end();
            let smooth = if selector.smooths_values(source_clock) {
                let (start_ms, end_ms) = fixed.map_or((graph_grid.start_ms, last), |raw| {
                    (raw.lookup_ms, raw.lookup_ms)
                });
                Some(
                    graph::SmoothSpec::new(
                        crate::eval::series::selector::SelectorSchedule {
                            start_ms,
                            end_ms,
                            step_ms: graph_grid.interval_ms,
                            lookback_ms,
                        },
                        offset_ns / 1_000_000,
                        prepared.lookback_ns(query.options.lookback_ms),
                        fixed.is_none() && !instant,
                        selector.skip_histogram_buckets,
                    )
                    .ok_or_else(unsupported)?,
                )
            } else {
                None
            };
            let plan = Self {
                selector: node,
                argument: node,
                root: series_root,
                fold: root,
                operator: Operator::Raw,
                matrix_call: MatrixCall::Window,
                statistics_only: selector.skip_histogram_buckets,
                projection: Operator::Raw.labels(),
                maps: AccountedVec::new(account, MemoryKind::Workspace),
                parameter_nodes: [None; 2],
                aggregate,
                fixed,
                map_grid,
                schedule: WindowSchedule {
                    step_ms: graph_grid.interval_ms,
                    width: lookback_ms,
                    range_ns: 0,
                    max_windows: 0,
                },
                first: graph_grid.start_ms,
                last,
            };
            if let Some(smooth) = smooth {
                return Ok(Fragment::Ready(graph::Graph::smoothed(
                    plan, smooth, graph_maps, map_grid, query, prepared, control, root_ast, account,
                )?));
            }
            return Ok(Fragment::Ready(graph::Graph::raw(
                plan,
                graph_maps,
                map_grid,
                query.options.delayed_name_removal,
                query,
                prepared,
                control,
                root_ast,
                account,
                graph::GraphInput::Storage,
            )?));
        }
        let mut maps = AccountedVec::new(account, MemoryKind::Workspace);
        let mut window_maps =
            AccountedVec::<(NodeId, graph::MapOperator)>::new(account, MemoryKind::Workspace);
        let mut invariant_depth = None;
        let mut invariant_graph_depth = 0;
        let (function, parameters, parameter_nodes, argument) = loop {
            if invariant_depth.is_none() && prepared.flags().invariants[node.0] {
                invariant_depth = Some(maps.len());
                invariant_graph_depth = window_maps.len();
            }
            let ast = node;
            let previous_maps = maps.len();
            if let Some(child) =
                maps::map_child(query, prepared, node, &mut maps, control, account)?
            {
                node = arena.unparenthesized(child, control, account)?;
                if maps.len() != previous_maps {
                    let Some((Some(operator), parsed_child)) =
                        graph::MapOperator::parse(ast, query, prepared, control, account)?
                    else {
                        return Err(unsupported().into());
                    };
                    if arena.unparenthesized(parsed_child, control, account)? != node {
                        return Err(unsupported().into());
                    }
                    window_maps.push((ast, operator));
                }
                continue;
            }
            let Expr::Call {
                function: Some(function),
                arguments,
            } = &arena[node].expression
            else {
                return Err(unsupported().into());
            };
            if let Some((Some(operator), child)) =
                graph::MapOperator::parse(node, query, prepared, control, account)?
                && operator.requires_vector_input()
            {
                window_maps.push((node, operator));
                node = child;
                continue;
            }
            if function.name == "absent_over_time" {
                let argument = prepared.preprocessing.child(
                    &query.expression,
                    node,
                    arguments[0],
                    control,
                    account,
                )?;
                if node == root && matches!(series_root, SeriesRoot::Values) {
                    series_root = SeriesRoot::AbsentOverTime(argument);
                } else {
                    window_maps.push((node, graph::MapOperator::Absence(argument)));
                }
            }
            let function = RangeFunction::parse(function.name).ok_or_else(unsupported)?;
            let (matrix, parameters) =
                if function == RangeFunction::Numeric(NumericRangeFunction::Quantile) {
                    arguments.split_last()
                } else {
                    arguments.split_first()
                }
                .ok_or_else(unsupported)?;
            let count = match function {
                RangeFunction::Numeric(kind) => kind.parameters(),
                _ => 0,
            };
            if parameters.len() != count {
                return Err(unsupported().into());
            }
            let mut values = [0.; 2];
            let mut nodes = [None; 2];
            for (index, (slot, &parameter)) in values.iter_mut().zip(parameters).enumerate() {
                let id = arena.unparenthesized(parameter, control, account)?;
                if let Some(value) = scalar::parameter(query, prepared, id, control, account)? {
                    *slot = value;
                    continue;
                }
                if scalar::graph_operand(query, prepared, id, control, account)?.is_none() {
                    return Err(unsupported().into());
                }
                nodes[index] = Some(id);
            }
            break (
                function,
                values,
                nodes,
                arena.unparenthesized(*matrix, control, account)?,
            );
        };
        let (_, prepared_argument) = crate::plan::rules::matrix_argument(
            &query.expression,
            prepared,
            node,
            control,
            account,
        )?
        .expect("range function matrix argument");
        let generic = matches!(arena[prepared_argument].expression, Expr::Paren(_));
        if let Expr::Subquery { expression, .. } = arena[argument].expression {
            if reversed {
                return Err(unsupported().into());
            }
            let mut window = subquery::ComputedRange::prepare(
                query,
                prepared,
                grid,
                node,
                series_root,
                argument,
                function,
                parameters,
                parameter_nodes,
                control,
                account,
            )?;
            if generic {
                window.matrix_call = MatrixCall::Generic(function);
            }
            return Ok(Fragment::Subquery {
                expression,
                window,
                aggregate,
                maps: if aggregate.is_some() {
                    graph_maps
                } else {
                    window_maps
                },
                root_ast,
            });
        }
        let Expr::Matrix {
            selector, range, ..
        } = arena[argument].expression
        else {
            return Err(unsupported().into());
        };
        let Expr::Selector(s) = &arena[selector].expression else {
            return Err(unsupported().into());
        };
        let matrix_call = if reversed {
            if requested_grid.start_ms == requested_grid.end_ms
                && function == RangeFunction::Numeric(NumericRangeFunction::PredictLinear)
                && !generic
                && !s.anchored
                && !s.smoothed
            {
                MatrixCall::ExhaustedScalar
            } else if matches!(series_root, SeriesRoot::AbsentOverTime(_))
                && requested_grid.steps().is_ok_and(|steps| steps < 0)
            {
                MatrixCall::AbsenceCapacity
            } else {
                return Err(unsupported().into());
            }
        } else if generic {
            MatrixCall::Generic(function)
        } else if (s.anchored || s.smoothed)
            && crate::plan::rules::matrix_modifier_error(
                &query.expression,
                prepared,
                node,
                control,
                account,
            )?
            .is_some()
        {
            MatrixCall::RejectedModifier
        } else {
            MatrixCall::Window
        };
        if matrix_call != MatrixCall::Window {
            let mut plan = Self::computed_clock(selector, node, map_grid, account);
            plan.argument = argument;
            plan.matrix_call = matrix_call;
            plan.operator = Operator::Window(WindowOperator::Present);
            plan.parameter_nodes = parameter_nodes;
            plan.root = series_root;
            plan.aggregate = aggregate;
            plan.statistics_only = s.skip_histogram_buckets;
            plan.last = map_grid.last_or_end();
            return graph::Graph::raw(
                plan,
                if aggregate.is_some() {
                    graph_maps
                } else {
                    window_maps
                },
                map_grid,
                query.options.delayed_name_removal,
                query,
                prepared,
                control,
                root_ast,
                account,
                graph::GraphInput::Storage,
            )
            .map(Fragment::Ready);
        }
        let range_ns = prepared.range(argument, range);
        let offset_ns = prepared.offset(selector, s.modifiers.original_offset);
        let fixed = prepared.timestamp(selector, &s.modifiers).is_some();
        // Go resolves @ start() and @ end() only where it preprocesses, and so does `timestamp`.
        // Inside an aggregation parameter they stay unresolved and the window moves as if it had
        // no @.
        let extended = s.anchored || s.smoothed;
        let extended_rate = match function {
            RangeFunction::Rate(RateFunction::Extrapolated(kind)) if extended => {
                Some((kind, s.smoothed))
            }
            _ => None,
        };
        let anchored_transition = s.anchored
            && matches!(
                function,
                RangeFunction::Fold(FoldKind::Changes | FoldKind::Resets)
            );
        // An aggregate consumes extended windows through its member states, even on a single
        // instant tick and when @ fixes the window.
        let moving_extension =
            extended && range_ns > 0 && (aggregate.is_some() || (!instant && !fixed));
        let moving_anchor = moving_extension && anchored_transition && !s.smoothed;
        let moving_rate = extended_rate.filter(|_| moving_extension);
        if extended
            && !moving_anchor
            && moving_rate.is_none()
            && (!(instant || fixed) || (extended_rate.is_none() && !anchored_transition))
        {
            return Err(unsupported().into());
        }
        let lookback_ns = if extended {
            let lookback = prepared.lookback_ns(query.options.lookback_ms);
            if lookback < 0
                || lookback / 1_000_000 != prepared.lookback_ms(query.options.lookback_ms)
            {
                return Err(unsupported().into());
            }
            lookback
        } else {
            0
        };
        let fixed_window = if aggregate.is_some() && fixed {
            let header = prepared.evaluator_header();
            let mut source = Grid::from(prepared.scope_header(selector, header));
            // Go reads a matrix fixed with @ only at the first tick. Where it does not wrap the
            // window as step-invariant (an aggregation parameter, or an @-unsafe call such as
            // predict_linear), it calls the function on every tick over that matrix. Operand
            // parameters already take that route through their operands.
            let dynamic_range = parameter_nodes.iter().any(Option::is_some);
            let per_tick = !dynamic_range && source.start_ms != source.end_ms;
            // The matrix selector with @ reuses the first window at every request tick.
            if per_tick || dynamic_range {
                source.end_ms = source.start_ms;
            }
            if !crate::plan::rules::supports_selector_clock(
                selector,
                &s.modifiers,
                prepared,
                false,
                range_ns / 1_000_000,
                source,
            ) {
                return Err(unsupported().into());
            }
            let offset_ns = prepared.adjusted_offset(selector, &s.modifiers, source.start_ms);
            let nominal_end = source.start_ms - offset_ns / 1_000_000;
            let lookup_ms = match moving_rate {
                // A smoothed window reads its physical matrix past the nominal end.
                Some((_, smoothed)) => {
                    stored_window::matrix_interval(nominal_end, range_ns, lookback_ns, smoothed)
                        .ok_or_else(unsupported)?
                        .end_ms
                }
                None => nominal_end,
            };
            Some((lookup_ms, per_tick))
        } else {
            None
        };
        let operator = if (instant || fixed) && aggregate.is_none() {
            // Go evaluates predict_linear, and every node of an aggregate parameter (it never
            // preprocesses one), on each request tick over the matrix read at the first tick.
            let per_tick = fixed
                && (function == RangeFunction::Numeric(NumericRangeFunction::PredictLinear)
                    || !prepared.preprocessing.visited[selector.0]);
            let root_invariant = prepared.flags().invariants[root_ast.0];
            let dynamic_range = parameter_nodes.iter().any(Option::is_some);
            let invariant = fixed && !dynamic_range && (root_invariant || !per_tick);
            // The maps above the invariant part run on every request tick. The graph maps also hold
            // sorts and the other operators that take a whole vector.
            let (request_maps, request_graph_maps) = if invariant && !root_invariant {
                (
                    invariant_depth.ok_or_else(unsupported)?,
                    invariant_graph_depth,
                )
            } else {
                (0, 0)
            };
            if aggregate.is_some() || range_ns <= 0 || !grid.steps().is_ok_and(|steps| steps > 0) {
                return Err(unsupported().into());
            }
            let header = prepared.evaluator_header();
            inner_grid = Grid::from(prepared.scope_header(selector, header));
            if per_tick || dynamic_range {
                // All request ticks evaluate the same physical matrix.
                inner_grid.end_ms = inner_grid.start_ms;
            }
            if inner_grid.start_ms != inner_grid.end_ms
                || !crate::plan::rules::supports_selector_clock(
                    selector,
                    &s.modifiers,
                    prepared,
                    false,
                    range_ns / 1_000_000,
                    inner_grid,
                )
            {
                return Err(unsupported().into());
            }
            let offset_ns = prepared.adjusted_offset(selector, &s.modifiers, inner_grid.start_ms);
            if extended_rate.is_some() && range_ns.checked_add(offset_ns).is_none() {
                return Err(unsupported().into());
            }
            let source_end_ms = inner_grid.start_ms - offset_ns / 1_000_000;
            let matrix =
                stored_window::matrix_interval(source_end_ms, range_ns, lookback_ns, s.smoothed)
                    .ok_or_else(unsupported)?;
            Operator::Single(StoredWindow {
                function,
                parameters,
                output: grid,
                invariant,
                request_maps,
                request_graph_maps,
                value_time_ms: prepared.scope_header(node, header).start_ms,
                source_end_ms,
                matrix,
                anchored_transition,
                extended_rate,
            })
        } else {
            // Checked reset comparisons need the order of the single-series walk.
            if let Some((kind, smoothed)) = moving_rate {
                Operator::Window(WindowOperator::Rolling(RollingOperator::Extended {
                    kind,
                    smoothed,
                }))
            } else {
                Operator::moving(
                    function,
                    parameters,
                    query.options.start_timestamps,
                    aggregate.is_none(),
                    moving_anchor,
                )
            }
        };
        if !fixed && !matches!(operator, Operator::Single(_)) {
            inner_grid = inner_grid
                .offset(offset_ns / 1_000_000)
                .ok_or_else(unsupported)?;
        }
        let extra_lookback_ms = if let Some((_, smoothed)) = moving_rate {
            let interval = |end| {
                stored_window::matrix_interval(end, range_ns, lookback_ns, smoothed)
                    .ok_or_else(unsupported)
            };
            let first = interval(inner_grid.start_ms)?;
            let last = interval(inner_grid.end_ms)?;
            // A fixed window keeps the request clock; its lookup already holds the extension.
            if fixed_window.is_none() {
                inner_grid.start_ms = first.end_ms;
                inner_grid.end_ms = last.end_ms;
            }
            first
                .end_ms
                .checked_sub(first.lower_ms)
                .ok_or_else(unsupported)?
                - range_ns / 1_000_000
        } else if moving_anchor {
            // These transition clocks also require overlapping nominal windows.
            window_schedule(inner_grid, range_ns, 0).ok_or_else(unsupported)?;
            lookback_ns / 1_000_000
        } else {
            0
        };
        let (schedule, last) =
            window_schedule(inner_grid, range_ns, extra_lookback_ms).ok_or_else(unsupported)?;
        let projection = map_labels(&maps, operator.labels(), query.options.delayed_name_removal);
        let mut plan = Self {
            selector,
            argument,
            root: series_root,
            fold: node,
            operator,
            matrix_call: MatrixCall::Window,
            statistics_only: s.skip_histogram_buckets,
            projection,
            maps,
            parameter_nodes,
            aggregate,
            fixed: fixed_window.map(|(lookup_ms, per_tick)| FixedRaw {
                lookup_ms,
                copies: inner_grid.steps().expect("checked grouped window grid"),
                per_tick,
                reads_per_tick: false,
            }),
            map_grid,
            schedule,
            first: inner_grid.start_ms,
            last,
        };
        if plan.aggregate.is_some()
            && matches!(plan.operator, Operator::Window(_) | Operator::Numeric(_))
        {
            return Ok(Fragment::Ready(graph::Graph::raw(
                plan,
                graph_maps,
                map_grid,
                query.options.delayed_name_removal,
                query,
                prepared,
                control,
                root_ast,
                account,
                graph::GraphInput::Storage,
            )?));
        }
        let graph_maps_required = plan.graph_window_maps(query.options.delayed_name_removal)
            || window_maps
                .iter()
                .any(|(_, map)| map.requires_vector_input());
        if let Operator::Single(stored) = plan.operator {
            debug_assert!(graph_maps.is_empty());
            let output = stored.output;
            let request_maps = stored.request_maps;
            if request_maps > plan.maps.len() || request_maps > window_maps.len() {
                return Err(ExecutionError::Internal);
            }
            if !graph_maps_required {
                plan.maps = plan.maps.split_off(request_maps);
                window_maps.truncate(request_maps);
                plan.projection = map_labels(
                    &plan.maps,
                    stored.labels(),
                    query.options.delayed_name_removal,
                );
            }
            plan.fixed = (fixed && !stored.changing()).then(|| FixedRaw {
                lookup_ms: stored.source_end_ms,
                copies: output.steps().expect("validated stored output grid"),
                per_tick: false,
                reads_per_tick: false,
            });
            let mut graph = graph::Graph::raw(
                plan,
                window_maps,
                output,
                query.options.delayed_name_removal,
                query,
                prepared,
                control,
                root_ast,
                account,
                graph::GraphInput::Storage,
            )?;
            graph.request_output(output);
            return Ok(Fragment::Ready(graph));
        }
        if matches!(plan.operator, Operator::Window(_) | Operator::Numeric(_)) {
            if plan.aggregate.is_none() {
                if matches!(plan.root, SeriesRoot::AbsentOverTime(_)) {
                    plan.operator = Operator::Window(WindowOperator::Present);
                }
            }
            if graph_maps_required {
                debug_assert!(graph_maps.is_empty());
                graph_maps = window_maps;
            }
            let graph = graph::Graph::raw(
                plan,
                graph_maps,
                map_grid,
                query.options.delayed_name_removal,
                query,
                prepared,
                control,
                root_ast,
                account,
                graph::GraphInput::Storage,
            )?;
            return Ok(Fragment::Ready(graph));
        }
        Err(unsupported().into())
    }

    fn range_operands(
        &self,
        query: &CompiledQuery,
        prepared: &Prepared<'_>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<RangeOperands, ExecutionError> {
        let mut operands = AccountedVec::new(account, MemoryKind::Workspace);
        for (slot, node) in self.parameter_nodes.iter().enumerate() {
            let Some(node) = *node else {
                continue;
            };
            let plan = scalar::graph_operand(query, prepared, node, control, account)?
                .expect("admitted range scalar operand");
            operands.push((slot, plan));
        }
        Ok(operands)
    }

    fn source_ticks(&self) -> TimeBounds {
        match self.fixed {
            Some(fixed) => TimeBounds {
                start_ms: fixed.lookup_ms,
                end_ms: fixed.lookup_ms,
            },
            None => TimeBounds {
                start_ms: self.first,
                end_ms: self.last,
            },
        }
    }

    fn source_shift_ms(&self) -> i64 {
        if self.fixed.is_some() {
            0
        } else {
            self.first - self.map_grid.start_ms
        }
    }

    fn series_scan(&self) -> MovingScan {
        MovingScan {
            ticks: self.source_ticks(),
            schedule: self.schedule,
            statistics_only: self.statistics_only,
        }
    }
}

#[derive(Clone, Copy)]
struct MovingScan {
    ticks: TimeBounds,
    schedule: WindowSchedule,
    statistics_only: bool,
}

fn vector_vector_binary(query: &CompiledQuery, node: NodeId) -> bool {
    let Expr::Binary { left, right, .. } = &query.expression.arena[node].expression else {
        return false;
    };
    query.expression.arena[*left].value_type == ValueType::Vector
        && query.expression.arena[*right].value_type == ValueType::Vector
}

fn graph_aggregate(expression: &Expr) -> bool {
    match expression {
        Expr::Aggregate {
            operator,
            expression: Some(_),
            parameter,
            ..
        } => {
            (parameter.is_none() && crate::functions::aggregate::aggregation::ordinary(*operator))
                || (parameter.is_some()
                    && matches!(
                        operator,
                        TokenKind::TOPK
                            | TokenKind::BOTTOMK
                            | TokenKind::LIMITK
                            | TokenKind::LIMIT_RATIO
                            | TokenKind::QUANTILE
                            | TokenKind::COUNT_VALUES
                    ))
        }
        _ => false,
    }
}

// scalar(vector) has a vector child in the graph. A nullary date function supplies one
// unlabeled value on the request clock, just like vector(time()).
fn number_leaf(query: &CompiledQuery, node: NodeId) -> bool {
    let node = &query.expression.arena[node];
    match &node.expression {
        Expr::Call {
            function: Some(function),
            arguments,
        } if arguments.is_empty()
            && matches!(
                crate::functions::float::FloatFunction::parse(function.name),
                Some(crate::functions::float::FloatFunction::Calendar(_))
            ) =>
        {
            true
        }
        Expr::Call {
            function: Some(function),
            ..
        } if function.name == "scalar" => false,
        _ => node.value_type == ValueType::Scalar,
    }
}

// Window binding starts at the innermost group's input. Its local maps can be evaluated
// by the window, while maps between groups consume actual grouped rows in the graph.
fn graph_input(
    query: &CompiledQuery,
    mut node: NodeId,
    prepared: &Prepared<'_>,
    control: &Control,
    account: &QueryAccounting,
) -> Result<(NodeId, Option<NodeId>), ExecutionError> {
    let arena = &query.expression.arena;
    let mut group_input = node;
    loop {
        node = arena.unparenthesized(node, control, account)?;
        if vector_vector_binary(query, node) || number_leaf(query, node) {
            return Ok((group_input, Some(node)));
        }
        match &arena[node].expression {
            Expr::Selector(_) => return Ok((group_input, Some(node))),
            Expr::Aggregate {
                expression: Some(child),
                ..
            } if graph_aggregate(&arena[node].expression) => {
                node = arena.unparenthesized(*child, control, account)?;
                group_input = node;
            }
            Expr::Call { .. } | Expr::Binary { .. } | Expr::Unary { .. } => {
                let Some((_, child)) =
                    graph::MapOperator::parse(node, query, prepared, control, account)?
                else {
                    return Ok((group_input, None));
                };
                node = child;
            }
            _ => return Ok((group_input, None)),
        }
    }
}

fn has_graph_input(
    query: &CompiledQuery,
    input: NodeId,
    control: &Control,
    account: &QueryAccounting,
) -> Result<bool, ExecutionError> {
    let arena = &query.expression.arena;
    let mut node = input;
    loop {
        node = arena.unparenthesized(node, control, account)?;
        if vector_vector_binary(query, node) || number_leaf(query, node) {
            return Ok(true);
        }
        match &arena[node].expression {
            Expr::Unary {
                operator: TokenKind::ADD | TokenKind::SUB,
                expression,
            } => node = *expression,
            Expr::Binary {
                left,
                right,
                matching: None,
                ..
            } => {
                let left = arena.unparenthesized(*left, control, account)?;
                let right = arena.unparenthesized(*right, control, account)?;
                node = match (arena[left].value_type, arena[right].value_type) {
                    (ValueType::Scalar, ValueType::Vector) => right,
                    (ValueType::Vector, ValueType::Scalar) => left,
                    _ => return Ok(false),
                };
            }
            Expr::Call {
                function: Some(function),
                arguments,
            } => {
                if matches!(function.name, "scalar" | "vector" | "info" | "absent")
                    || crate::functions::aggregate::vector_sort::is_sort(&arena[node].expression)
                    || crate::functions::label_functions::is_label_call(&arena[node].expression)
                {
                    node = arguments[0];
                } else if let Some(histogram) =
                    crate::histogram::call::Function::parse(function.name)
                {
                    node = arguments[histogram.vector_argument()];
                } else if PointwiseFunction::parse(function.name).is_some()
                    && function.arguments.first() == Some(&ValueType::Vector)
                {
                    node = arguments[0];
                } else {
                    return Ok(false);
                }
            }
            Expr::Aggregate { .. } if graph_aggregate(&arena[node].expression) => return Ok(true),
            Expr::Selector(_) => return Ok(true),
            _ => return Ok(false),
        }
    }
}

fn plain_time(m: &crate::frontend::ast::SelectorModifiers, offset_ns: i64) -> bool {
    offset_ns == 0 && m.timestamp.is_none() && m.start_or_end.is_none()
}

fn computed_ring_capacity(width_ms: i64, inner_step_ms: i64) -> Option<usize> {
    if width_ms <= 0 || inner_step_ms <= 0 {
        return None;
    }
    // Gap ticks are released individually. Only grid points in (T-width, T] can coexist.
    usize::try_from((width_ms - 1) / inner_step_ms + 1).ok()
}

fn window_schedule(grid: Grid, range_ns: i64, lookback_ms: i64) -> Option<(WindowSchedule, i64)> {
    let interior_width = range_ns / 1_000_000;
    let width = interior_width.checked_add(lookback_ms)?;
    grid.end_ms.checked_sub(grid.start_ms)?;
    if !grid.forward_without_wrap() || range_ns <= 0 || grid.start_ms.checked_sub(width).is_none() {
        return None;
    }
    let schedule = WindowSchedule {
        step_ms: grid.interval_ms,
        width,
        range_ns,
        max_windows: usize::try_from(
            width.div_euclid(grid.interval_ms) + i64::from(width % grid.interval_ms != 0),
        )
        .ok()?,
    };
    Some((schedule, grid.last_or_end()))
}

#[derive(Clone, Copy, Eq, PartialEq)]
enum LabelProjection {
    All,
    DropName,
    DropReserved,
}

impl LabelProjection {
    fn keeps(self, name: &[u8]) -> bool {
        match self {
            Self::All => true,
            Self::DropName => name != b"__name__",
            Self::DropReserved => !crate::plan::rules::metadata(name),
        }
    }
}

fn projected_hash(
    series: &impl Series,
    projection: LabelProjection,
    control: &Control,
    account: &QueryAccounting,
) -> Result<u64, EvaluationError> {
    crate::model::label_hash::full_views(
        (0..series.label_count())
            .map(|index| series.label(index))
            .filter(|label| projection.keeps(label.name)),
        control,
        account,
    )
}

// A metadata collision identifies potential contributors. Only productive values can conflict.
fn projected_keys_collide<Q: QueryProvider>(
    catalog: &Catalog<'_, Q>,
    selector: NodeId,
    projection: LabelProjection,
    control: &Control,
    account: &QueryAccounting,
) -> Result<bool, ExecutionError> {
    catalog.with_roster(selector, |roster| {
        label_keys_collide(roster, control, account, |series| {
            projected_hash(&series.value, projection, control, account)
        })
    })
}

fn label_keys_collide<T>(
    members: &[T],
    control: &Control,
    account: &QueryAccounting,
    hash: impl Fn(&T) -> Result<u64, EvaluationError>,
) -> Result<bool, ExecutionError> {
    if members.len() < 2 {
        return Ok(false);
    }
    let mut keys = AccountedVec::new(account, MemoryKind::Workspace);
    for member in members {
        control.check()?;
        account.work(1);
        keys.push(hash(member)?);
    }
    Ok(!MergeGuard::new(keys, control, account)?.is_empty())
}

fn projected_labels<'a>(
    series: &'a impl Series,
    projection: LabelProjection,
    control: &Control,
    account: &QueryAccounting,
) -> Result<(&'a [u8], AccountedVec<crate::storage::LabelRef<'a>>), ExecutionError> {
    let mut labels = AccountedVec::new(account, MemoryKind::Workspace);
    let name = collect_projected_labels(series, projection, &mut labels, control)?;
    Ok((name, labels))
}

fn collect_projected_labels<'a>(
    series: &'a impl Series,
    projection: LabelProjection,
    labels: &mut AccountedVec<crate::storage::LabelRef<'a>>,
    control: &Control,
) -> Result<&'a [u8], ExecutionError> {
    labels.clear();
    let mut name = &[][..];
    let mut project = |label: crate::storage::LabelRef<'a>| {
        if label.name == b"__name__" {
            name = label.value;
        }
        if projection.keeps(label.name) {
            labels.push(label);
        }
    };
    if let Some(view) = series.borrowed_labels() {
        control.check()?;
        let mut stride = crate::storage::ControlStride::new(control);
        for &label in view {
            stride.tick()?;
            project(label);
        }
        control.check()?;
    } else {
        for i in 0..series.label_count() {
            control.check()?;
            project(series.label(i));
        }
    }
    Ok(name)
}
