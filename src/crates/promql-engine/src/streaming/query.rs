// SPDX-License-Identifier: GPL-3.0-or-later
//! Plan and execute typed operators on the prepared query clock.
use super::*;
use crate::{
    annotations::AnnotationKind,
    frontend::ast::MatchType,
    pointwise::PointwiseFunction,
    query_scopes::Grid,
    range_numeric::NumericRangeFunction,
    range_rates::RateFunction,
    range_reduce::FoldKind,
    range_rolling::{RollingOperator, WindowSchedule, WindowWork},
    range_windows::WindowOperator,
    statistics::{OwnedSamples, PrimaryProgress},
    streaming::selector::SelectorValue,
    value::SampleValueRef,
};
use std::ops::ControlFlow;

#[path = "graph.rs"]
mod graph;
#[path = "group.rs"]
mod group;
#[path = "labels.rs"]
mod labels;
use crate::frontend::bytes::Bytes;
use labels::{OrderedLabels, SeriesLabels, SeriesRoot};
#[path = "maps.rs"]
mod maps;
#[path = "matrix.rs"]
mod matrix;
use maps::{Map, MapEffects, map_labels, projection_collisions};
#[path = "numeric.rs"]
mod numeric;
#[path = "rules.rs"]
mod rules;
use numeric::NumericWindow;
#[path = "stored_window.rs"]
mod stored_window;
use stored_window::StoredWindow;
#[path = "staged.rs"]
mod staged;
use staged::{Absence, ProductiveTick};
#[path = "subquery.rs"]
mod subquery;
#[path = "window.rs"]
mod window;
#[path = "window_members.rs"]
mod window_members;

#[cfg(test)]
#[path = "query_tests.rs"]
mod tests;

pub(super) enum PreparedQuery<'q> {
    Graph(graph::Graph<'q>),
    Scalar(streaming_scalar::ScalarPlan<'q>),
    Matrix(matrix::MatrixPlan),
    Windows(Plan),
    InvalidModifier(crate::evaluator::MatrixModifierError),
}

impl<'q> PreparedQuery<'q> {
    pub(super) fn prepare(
        query: &'q CompiledQuery,
        prepared: &Prepared<'_>,
        control: &Control,
        account: &'q QueryAccounting,
    ) -> Result<Self, ExecutionError> {
        if let Some(plan) =
            streaming_scalar::ScalarPlan::prepare(query, prepared, control, account)?
        {
            return Ok(Self::Scalar(plan));
        }
        let root =
            query
                .expression
                .arena
                .unparenthesized(query.expression.root, control, account)?;
        if matches!(
            query.expression.arena[root].expression,
            Expr::Subquery { .. }
        ) {
            return prepare_bare_subquery(query, prepared, root, control, account).map(Self::Graph);
        }
        let (series_root, input) =
            SeriesRoot::from_expression(query, prepared, root, control, account)?;
        if vector_vector_binary(query, root) {
            return prepare_binary_graph(query, prepared, root, control, account).map(Self::Graph);
        }
        if let Some(graph) =
            graph::Graph::selection(query, prepared, series_root, input, control, account)?
        {
            return Ok(Self::Graph(graph));
        }
        if let Some(plan) = matrix::MatrixPlan::prepare(query, prepared, control, account)? {
            return Ok(Self::Matrix(plan));
        }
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
        )
    }

    #[allow(clippy::too_many_arguments)]
    pub(super) fn run<Q: QueryProvider, S: OutputSink>(
        mut self,
        query: &CompiledQuery,
        catalog: &Catalog<'q, Q>,
        scope: EvaluationScope<'_>,
        control: &Control,
        account: &QueryAccounting,
        sink: &mut S,
        notes: &mut Annotations,
    ) -> Result<(), ExecutionError> {
        let result = match &mut self {
            Self::Graph(plan) => plan.run(query, catalog, scope, control, account, sink, notes),
            Self::Scalar(plan) => plan.run(scope, control, account, sink),
            Self::Matrix(plan) => plan.run(query, catalog, scope, control, account, sink, notes),
            Self::Windows(plan) => plan.run(query, catalog, scope, control, account, sink, notes),
            Self::InvalidModifier(error) => {
                let prepared = scope.prepared;
                prepared.activate(prepared.evaluator_header(), control, account)?;
                Err(error.evaluation_error(control, account).into())
            }
        };
        // A failed sample read discards this evaluation's notes. Expansion errors carry their own.
        if matches!(
            &result,
            Err(ExecutionError::Evaluation(EvaluationError::Storage(
                StorageError::Provider(_)
            )))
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
            Self::Window(WindowOperator::Last) => true,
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
                        && kind != crate::range_float::RateKind::Delta,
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

impl WindowOperator {
    fn can_return_histograms(self) -> bool {
        matches!(
            self,
            Self::Instant { .. }
                | Self::Last
                | Self::Select(FoldKind::First)
                | Self::SmoothedSelector
                | Self::Rolling(
                    RollingOperator::Numeric(FoldKind::Sum | FoldKind::Avg)
                        | RollingOperator::Extrapolated { .. }
                        | RollingOperator::Extended { .. }
                )
        )
    }
}

#[derive(Clone, Copy)]
pub(super) struct FixedRaw {
    lookup_ms: i64,
    copies: i64,
}

#[derive(Clone)]
pub(super) struct Plan {
    selector: NodeId,
    argument: NodeId,
    root: SeriesRoot,
    fold: NodeId,
    operator: Operator,
    statistics_only: bool,
    projection: LabelProjection,
    maps: AccountedVec<Map>,
    parameter_nodes: [Option<NodeId>; 2],
    aggregate: Option<NodeId>,
    fixed: Option<FixedRaw>,
    outer: Option<subquery::Average>,
    map_grid: Grid,
    schedule: WindowSchedule,
    first: i64,
    last: i64,
}

pub(super) type RangeOperands = AccountedVec<(usize, streaming_scalar::OperandPlan)>;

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
    rank_bits: AccountedVec<u64>,
}

impl FoldRun<'_> {
    fn window_notes(
        &mut self,
        kinds: &[Option<AnnotationKind>],
        metric: &[u8],
    ) -> Result<(), ExecutionError> {
        for kind in kinds.iter().copied().flatten() {
            self.notes.add(
                kind,
                metric,
                self.compiled.expression.arena[self.plan.argument].span,
                &self.compiled.expression.source,
                self.control,
                self.account,
            )?;
        }
        Ok(())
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
        result: &crate::range_step::Output,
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
        let span = expression.arena[id].span;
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
        self.progress.add(units);
        self.scope.prepared.sample_statistics_time(
            self.plan.fold,
            time,
            self.control,
            self.account,
        )?;
        let Some(value) = value else {
            return Ok(None);
        };
        if self.plan.projection != LabelProjection::All {
            crate::evaluator::check_reserved_name(first_label, self.account, self.control)?;
        }
        if let Operator::Window(WindowOperator::Rolling(
            RollingOperator::Extrapolated { kind, .. } | RollingOperator::Extended { kind, .. },
        )) = self.plan.operator
            && RateFunction::Extrapolated(kind).checks_counter_name()
            && matches!(value, SampleValueRef::Float(_))
            && crate::range_rates::possible_non_counter_name(name)
        {
            self.window_notes(&[Some(AnnotationKind::PossibleNonCounter)], name)?;
        }
        if self.map_effects.is_empty() {
            return Ok(Some(SelectorValue::Borrowed(value)));
        }
        let point = SampleRef {
            time_ms: time,
            start_time_ms: 0,
            value,
        };
        Ok(self
            .map_effects
            .apply(point.into(), time, ordinal, metric_at)?
            .map(|result| match result.as_ref() {
                SampleValueRef::Float(value) => {
                    SelectorValue::Borrowed(SampleValueRef::Float(value))
                }
                _ => result,
            }))
    }
}

impl Plan {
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
    ) -> Result<PreparedQuery<'q>, ExecutionError> {
        let unsupported =
            || EvaluationError::Unsupported("streaming evaluator does not cover this expression");
        let grid = grid_override.unwrap_or_else(|| Grid::from(prepared.evaluator_header()));
        let instant = grid_override.is_none() && prepared.header.step_ms == 0;
        if !grid.forward_without_wrap()
            || (!instant
                && (prepared.header.value_type != ValueType::Matrix
                    || (grid_override.is_none() && grid.interval_ms != prepared.header.step_ms)))
        {
            return Err(unsupported().into());
        }
        let arena = &query.expression.arena;
        let root = input;
        let mut node = input;
        let mut inner_grid = grid;
        let mut outer = None;
        if let Expr::Call {
            function: Some(function),
            arguments,
        } = &arena[root].expression
            && let Some(range_function) = RangeFunction::parse(function.name)
        {
            let (matrix, parameters) =
                if range_function == RangeFunction::Numeric(NumericRangeFunction::Quantile) {
                    arguments.split_last()
                } else {
                    arguments.split_first()
                }
                .ok_or_else(unsupported)?;
            let arg = arena.unparenthesized(*matrix, control, account)?;
            if let Expr::Subquery {
                expression,
                range,
                range_expression,
                modifiers,
                step_expression,
                ..
            } = &arena[arg].expression
            {
                if range_expression.is_some()
                    || step_expression.is_some()
                    || modifiers.original_offset_expression.is_some()
                    || !plain_time(modifiers, modifiers.original_offset)
                {
                    return Err(unsupported().into());
                }
                let count = match range_function {
                    RangeFunction::Numeric(kind) => kind.parameters(),
                    _ => 0,
                };
                if parameters.len() != count {
                    return Err(unsupported().into());
                }
                let mut values = [0.0; 2];
                let mut parameter_nodes = [None; 2];
                for (index, (slot, parameter)) in values.iter_mut().zip(parameters).enumerate() {
                    let id = arena.unparenthesized(*parameter, control, account)?;
                    if let Some(value) =
                        streaming_scalar::parameter(query, prepared, id, control, account)?
                    {
                        *slot = value;
                        continue;
                    }
                    if !matches!(
                        range_function,
                        RangeFunction::Numeric(
                            NumericRangeFunction::PredictLinear | NumericRangeFunction::Quantile
                        )
                    ) || streaming_scalar::operand(query, prepared, id, control, account)?
                        .is_none()
                    {
                        return Err(unsupported().into());
                    }
                    parameter_nodes[index] = Some(id);
                }
                let (schedule, last) = window_schedule(grid, *range, 0).ok_or_else(unsupported)?;
                inner_grid = prepared.subquery_scope(arg, control, account)?;
                let ring_capacity = computed_ring_capacity(schedule, inner_grid.interval_ms)
                    .ok_or_else(unsupported)?;
                outer = Some(subquery::Average {
                    node: root,
                    function: range_function,
                    parameters: values,
                    parameter_nodes,
                    first: grid.start_ms,
                    last,
                    schedule,
                    ring_capacity,
                });
                node = arena.unparenthesized(*expression, control, account)?;
            }
        }
        let map_grid = inner_grid;
        let mut graph_maps =
            AccountedVec::<(NodeId, graph::MapOperator)>::new(account, MemoryKind::Workspace);
        if raw_graph_candidate(query, node, prepared, control, account)? {
            while !matches!(
                arena[node].expression,
                Expr::Aggregate { .. } | Expr::Selector(_)
            ) && !vector_vector_binary(query, node)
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
        let graph_leaf =
            if outer.is_some() || force_graph || aggregate.is_some() || !graph_maps.is_empty() {
                raw_leaf_node(query, node, prepared, control, account)?
            } else {
                None
            };
        if let Some(node) = graph_leaf {
            if vector_vector_binary(query, node) {
                if !matches!(series_root, SeriesRoot::Values) {
                    return Err(unsupported().into());
                }
                let Expr::Binary {
                    left,
                    right,
                    operator,
                    matching,
                    return_bool,
                } = &arena[node].expression
                else {
                    unreachable!("vector binary graph leaf")
                };
                let left = prepare_binary_graph(query, prepared, *left, control, account)?;
                let right = prepare_binary_graph(query, prepared, *right, control, account)?;
                let graph = graph::Graph::binary_with_parents(
                    left,
                    right,
                    *operator,
                    matching.clone().expect("typed vector matching"),
                    *return_bool,
                    node,
                    aggregate,
                    graph_maps,
                    map_grid,
                    query,
                    prepared,
                    control,
                    root_ast,
                    account,
                )?;
                if let Some(outer) = outer {
                    return Ok(PreparedQuery::Graph(graph::Graph::subquery_graph(
                        graph, outer, query, prepared, control, root_ast, account,
                    )?));
                }
                return Ok(PreparedQuery::Graph(graph));
            }
            let Expr::Selector(selector) = &arena[node].expression else {
                unreachable!("raw graph leaf")
            };
            let root = aggregate.unwrap_or(node);
            let lookback_ms = prepared.lookback_ms(query.options.lookback_ms);
            let offset_ns = prepared.offset(node, selector.modifiers.original_offset);
            let fixed = prepared.timestamp(node, &selector.modifiers).is_some();
            let fixed_lookup = if fixed {
                let source = Grid::from(prepared.scope_header(node, prepared.evaluator_header()));
                if source.start_ms != source.end_ms
                    || !crate::evaluator::supports_selector_clock(
                        node,
                        &selector.modifiers,
                        prepared,
                        false,
                        lookback_ms,
                        source,
                    )
                {
                    return Err(unsupported().into());
                }
                let offset_ms = prepared.selector_lookup_offset(
                    node,
                    &selector.modifiers,
                    source.start_ms,
                    source.start_ms,
                    false,
                ) / 1_000_000;
                source.start_ms.checked_sub(offset_ms)
            } else {
                None
            };
            let graph_grid = if outer.is_some() { inner_grid } else { grid };
            let span = graph_grid.end_ms.checked_sub(graph_grid.start_ms);
            if !matches!(series_root, SeriesRoot::Values | SeriesRoot::Absent(_))
                || lookback_ms < 0
                || offset_ns != 0
                || (fixed_lookup.is_none() && !plain_time(&selector.modifiers, offset_ns))
                || (fixed && fixed_lookup.is_none())
                || selector.modifiers.original_offset_expression.is_some()
                || selector.anchored
                || selector.smoothed
                || graph_grid.interval_ms <= 0
                || span.is_none_or(|span| span < 0)
                || graph_grid.start_ms.checked_sub(lookback_ms).is_none()
                || !graph_grid.steps().is_ok_and(|steps| steps > 0)
            {
                return Err(unsupported().into());
            }
            let fixed = fixed_lookup.map(|lookup_ms| FixedRaw {
                lookup_ms,
                copies: graph_grid.steps().expect("checked raw selector grid"),
            });
            let span = span.expect("checked raw selector grid");
            let last = graph_grid.end_ms - span % graph_grid.interval_ms;
            let plan = Self {
                selector: node,
                argument: node,
                root: series_root,
                fold: root,
                operator: Operator::Raw,
                statistics_only: false,
                projection: Operator::Raw.labels(),
                maps: AccountedVec::new(account, MemoryKind::Workspace),
                parameter_nodes: [None; 2],
                aggregate,
                fixed,
                outer,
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
            if plan.outer.is_some() {
                return Ok(PreparedQuery::Graph(graph::Graph::subquery(
                    plan, graph_maps, map_grid, query, prepared, control, root_ast, account,
                )?));
            }
            return Ok(PreparedQuery::Graph(graph::Graph::raw(
                plan,
                graph_maps,
                map_grid,
                query.options.delayed_name_removal,
                query,
                prepared,
                control,
                root_ast,
                account,
                None,
                None,
            )?));
        }
        let mut maps = AccountedVec::new(account, MemoryKind::Workspace);
        let mut invariant_depth = None;
        let (function, parameters, parameter_nodes, argument) = loop {
            if invariant_depth.is_none() && prepared.flags().invariants[node.0] {
                invariant_depth = Some(maps.len());
            }
            if let Some(child) =
                maps::map_child(query, prepared, node, &mut maps, control, account)?
            {
                if aggregate.is_some()
                    && matches!(
                        maps.last(),
                        Some(Map::Function(
                            PointwiseFunction::Timestamp | PointwiseFunction::StartTimestamp { .. }
                        ))
                    )
                {
                    return Err(unsupported().into());
                }
                node = arena.unparenthesized(child, control, account)?;
                continue;
            }
            let Expr::Call {
                function: Some(function),
                arguments,
            } = &arena[node].expression
            else {
                return Err(unsupported().into());
            };
            if function.name == "absent_over_time" {
                if node != root || !matches!(series_root, SeriesRoot::Values) {
                    return Err(unsupported().into());
                }
                series_root = SeriesRoot::AbsentOverTime(prepared.preprocessing.child(
                    &query.expression,
                    node,
                    arguments[0],
                    control,
                    account,
                )?);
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
                RangeFunction::Numeric(kind) if aggregate.is_none() => kind.parameters(),
                RangeFunction::Numeric(_) => return Err(unsupported().into()),
                _ => 0,
            };
            if parameters.len() != count {
                return Err(unsupported().into());
            }
            let mut values = [0.; 2];
            let mut nodes = [None; 2];
            for (index, (slot, &parameter)) in values.iter_mut().zip(parameters).enumerate() {
                let id = arena.unparenthesized(parameter, control, account)?;
                if let Some(value) =
                    streaming_scalar::parameter(query, prepared, id, control, account)?
                {
                    *slot = value;
                    continue;
                }
                if !matches!(
                    function,
                    RangeFunction::Numeric(
                        NumericRangeFunction::PredictLinear | NumericRangeFunction::Quantile
                    )
                ) || aggregate.is_some()
                {
                    return Err(unsupported().into());
                }
                if streaming_scalar::operand(query, prepared, id, control, account)?.is_none() {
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
        if aggregate.is_some() && maps.iter().any(|map| matches!(map, Map::Labels(_))) {
            return Err(unsupported().into());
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
        let range_ns = prepared.range(argument, range);
        let offset_ns = prepared.offset(selector, s.modifiers.original_offset);
        let fixed = prepared.timestamp(selector, &s.modifiers).is_some();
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
        let moving_extension = extended
            && !instant
            && !fixed
            && aggregate.is_none()
            && outer.is_none()
            && range_ns > 0
            && range_ns % 1_000_000 == 0;
        let moving_anchor =
            moving_extension && anchored_transition && !s.smoothed && !s.skip_histogram_buckets;
        let moving_rate = extended_rate.filter(|_| moving_extension);
        if extended
            && !moving_anchor
            && moving_rate.is_none()
            && (!(instant || fixed) || (extended_rate.is_none() && !anchored_transition))
        {
            // Literal arguments have no source effects. A reached root rejects before expansion.
            if node == root
                && matches!(series_root, SeriesRoot::Values)
                && let Some(error) = crate::evaluator::matrix_modifier_error(
                    &query.expression,
                    prepared,
                    node,
                    control,
                    account,
                )?
            {
                return Ok(PreparedQuery::InvalidModifier(error));
            }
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
            let source = Grid::from(prepared.scope_header(selector, header));
            if source.start_ms != source.end_ms
                || !crate::evaluator::supports_selector_clock(
                    selector,
                    &s.modifiers,
                    prepared,
                    false,
                    range_ns / 1_000_000,
                    source,
                )
            {
                return Err(unsupported().into());
            }
            let offset_ns = prepared.adjusted_offset(selector, &s.modifiers, source.start_ms);
            Some(source.start_ms - offset_ns / 1_000_000)
        } else {
            None
        };
        let operator = if (instant || fixed) && aggregate.is_none() {
            let fixed_prediction =
                fixed && function == RangeFunction::Numeric(NumericRangeFunction::PredictLinear);
            let root_invariant = prepared.flags().invariants[query.expression.root.0];
            let dynamic_range = parameter_nodes.iter().any(Option::is_some);
            let request_maps = if fixed && dynamic_range {
                0
            } else if fixed && !root_invariant && !fixed_prediction {
                maps::request_map_depth(&maps, invariant_depth, series_root)
                    .ok_or_else(unsupported)?
            } else {
                0
            };
            let invariant = fixed && !dynamic_range && (root_invariant || request_maps != 0);
            if aggregate.is_some()
                || outer.is_some()
                || offset_ns % 1_000_000 != 0
                || range_ns <= 0
                || range_ns % 1_000_000 != 0
                || s.modifiers.start_or_end.is_some() && !fixed
                || !grid.steps().is_ok_and(|steps| steps > 0)
            {
                return Err(unsupported().into());
            }
            let header = prepared.evaluator_header();
            inner_grid = Grid::from(prepared.scope_header(selector, header));
            if fixed_prediction || dynamic_range {
                // All request ticks evaluate the same physical matrix.
                inner_grid.end_ms = inner_grid.start_ms;
            }
            if inner_grid.start_ms != inner_grid.end_ms
                || !crate::evaluator::supports_selector_clock(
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
                value_time_ms: prepared.scope_header(node, header).start_ms,
                source_end_ms,
                matrix,
                extended_rate,
            })
        } else {
            // The selector's prepared decode mode applies to the whole map stack.
            let typed_maps = aggregate.is_none()
                && (!s.skip_histogram_buckets
                    || matches!(
                        function,
                        RangeFunction::Rate(_)
                            | RangeFunction::Fold(
                                FoldKind::First | FoldKind::Last | FoldKind::Sum | FoldKind::Avg
                            )
                    ));
            let mapped_profile = node != input
                && (query.options.start_timestamps || query.options.delayed_name_removal);
            let ordinary_maps = Self::supports_float_window_maps(
                &maps,
                aggregate.is_some(),
                s.skip_histogram_buckets,
                mapped_profile,
            );
            if (!typed_maps && !ordinary_maps)
                || (!plain_time(&s.modifiers, offset_ns) && !(aggregate.is_some() && fixed))
                || (aggregate.is_some()
                    && !s.matchers.iter().flatten().any(|m| {
                        m.kind == MatchType::Equal && &*m.name == b"__name__" && !m.value.is_empty()
                    }))
            {
                return Err(unsupported().into());
            }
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
        let extra_lookback_ms = if let Some((_, smoothed)) = moving_rate {
            let interval = |end| {
                stored_window::matrix_interval(end, range_ns, lookback_ns, smoothed)
                    .ok_or_else(unsupported)
            };
            let first = interval(inner_grid.start_ms)?;
            let last = interval(inner_grid.end_ms)?;
            inner_grid.start_ms = first.end_ms;
            inner_grid.end_ms = last.end_ms;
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
            statistics_only: s.skip_histogram_buckets,
            projection,
            maps,
            parameter_nodes,
            aggregate,
            fixed: fixed_window.map(|lookup_ms| FixedRaw {
                lookup_ms,
                copies: inner_grid.steps().expect("checked grouped window grid"),
            }),
            outer,
            map_grid,
            schedule,
            first: inner_grid.start_ms,
            last,
        };
        if plan.aggregate.is_some() && matches!(plan.operator, Operator::Window(_)) {
            if plan.outer.is_some() {
                return Ok(PreparedQuery::Graph(graph::Graph::subquery(
                    plan, graph_maps, map_grid, query, prepared, control, root_ast, account,
                )?));
            }
            return Ok(PreparedQuery::Graph(graph::Graph::raw(
                plan,
                graph_maps,
                map_grid,
                query.options.delayed_name_removal,
                query,
                prepared,
                control,
                root_ast,
                account,
                None,
                None,
            )?));
        }
        if let Operator::Single(stored) = plan.operator {
            let repeat = !plan.parameter_nodes.iter().any(Option::is_some);
            let output = stored.output;
            plan.operator = if let Some((kind, smoothed)) = stored.extended_rate {
                Operator::Window(WindowOperator::Rolling(RollingOperator::Extended {
                    kind,
                    smoothed,
                }))
            } else {
                Operator::moving(
                    stored.function,
                    stored.parameters,
                    query.options.start_timestamps,
                    true,
                    false,
                )
            };
            plan.fixed = Some(FixedRaw {
                lookup_ms: stored.source_end_ms,
                copies: output.steps().expect("validated stored output grid"),
            });
            plan.first = stored.source_end_ms;
            plan.last = stored.source_end_ms;
            plan.projection = plan.operator.labels();
            let mut graph = graph::Graph::raw(
                plan,
                graph_maps,
                map_grid,
                query.options.delayed_name_removal,
                query,
                prepared,
                control,
                root_ast,
                account,
                None,
                None,
            )?;
            graph.repeat_stored(output, repeat);
            return Ok(PreparedQuery::Graph(graph));
        }
        if plan.outer.is_none()
            && matches!(plan.operator, Operator::Window(_) | Operator::Numeric(_))
        {
            if plan.aggregate.is_none() {
                if matches!(plan.root, SeriesRoot::AbsentOverTime(_)) {
                    plan.operator = Operator::Window(WindowOperator::Present);
                }
                plan.projection = plan.operator.labels();
            }
            return Ok(PreparedQuery::Graph(graph::Graph::raw(
                plan,
                graph_maps,
                map_grid,
                query.options.delayed_name_removal,
                query,
                prepared,
                control,
                root_ast,
                account,
                None,
                None,
            )?));
        }
        Ok(PreparedQuery::Windows(plan))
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
            let plan = streaming_scalar::operand(query, prepared, node, control, account)?
                .expect("admitted range scalar operand");
            operands.push((slot, plan));
        }
        Ok(operands)
    }

    #[allow(clippy::too_many_arguments)]
    pub(super) fn run<Q: QueryProvider, S: OutputSink>(
        &self,
        compiled: &CompiledQuery,
        catalog: &Catalog<'_, Q>,
        scope: EvaluationScope<'_>,
        control: &Control,
        account: &QueryAccounting,
        sink: &mut S,
        annotations: &mut Annotations,
    ) -> Result<(), ExecutionError> {
        scope
            .prepared
            .activate(scope.prepared.evaluator_header(), control, account)?;
        let operations = OrderedLabels::prepare(
            &self.maps,
            compiled,
            scope.prepared,
            self.operator.labels(),
            self.root,
            control,
            account,
        )?;
        let mut notes = catalog
            .expand(self.selector, control, account)
            .map_err(|failure| {
                *annotations = failure.annotations.finish();
                failure.error
            })?;
        let result = (|| {
            let rows = catalog.len(self.selector);
            let series_labels = if let Some(calls) = &operations {
                calls.check(catalog, self.selector, control, account)?;
                SeriesLabels::Rewritten(calls)
            } else {
                maps::check_histogram_roster(&self.maps, catalog, self.selector, control, account)?;
                if self.keys_collide(
                    compiled.options.delayed_name_removal,
                    catalog,
                    control,
                    account,
                )? {
                    return Err(EvaluationError::Unsupported(
                        "streaming output has overlapping label keys",
                    )
                    .into());
                }
                SeriesLabels::Projected(self.projection)
            };
            if let Operator::Single(window) = self.operator {
                return self.run_stored_window(
                    window,
                    compiled,
                    catalog,
                    scope,
                    series_labels,
                    control,
                    account,
                    sink,
                    &mut notes,
                );
            }
            let mut map_effects = MapEffects::new_request(
                &self.maps,
                compiled,
                scope.prepared,
                self.map_grid,
                control,
                account,
            )?;
            let mut range_operands =
                self.range_operands(compiled, scope.prepared, control, account)?;
            if self.aggregate.is_none() {
                let single_kind =
                    matches!(self.operator, Operator::Window(op) if !op.can_return_histograms());
                let proven = map_effects.prepare_moving_trim(rows, single_kind)?;
                // Preserve previously admitted float-only windows on multi-member rosters.
                if !proven
                    && !Self::supports_float_window_maps(
                        &self.maps,
                        false,
                        self.statistics_only,
                        compiled.options.start_timestamps || compiled.options.delayed_name_removal,
                    )
                {
                    return Err(maps::tick_wide_trim().into());
                }
            }
            if self.first > self.last {
                return map_effects.finish(&mut notes);
            }
            // A subquery's caller publishes computed memberships on its own clock.
            let progress = PrimaryProgress::new(account, 0, self.outer.is_none());
            let (initial_matrix, future_ms) = match self.operator {
                Operator::Window(WindowOperator::Rolling(RollingOperator::Extended {
                    smoothed,
                    ..
                })) => {
                    let tick = self.schedule.extended_window(self.first, smoothed).end_ms;
                    let matrix = stored_window::matrix_interval(
                        tick,
                        self.schedule.range_ns,
                        scope.prepared.lookback_ns(compiled.options.lookback_ms),
                        smoothed,
                    )
                    .expect("prepared extended matrix");
                    (Some(matrix), self.first - tick)
                }
                Operator::Window(window)
                    if self.statistics_only
                        || matches!(window, WindowOperator::Transitions { anchored: true, .. }) =>
                {
                    (
                        Some(crate::streaming::MatrixInterval::new(
                            self.first - self.schedule.width,
                            self.first,
                        )),
                        0,
                    )
                }
                _ => (None, 0),
            };
            let bounds = TimeBounds {
                start_ms: (self.first - self.schedule.width + 1).max(scope.data_bounds.start_ms),
                end_ms: scope.data_bounds.end_ms,
            };
            let mut missing = self.root.absence().map(|arg| {
                Absence::new(
                    arg,
                    Grid::from(scope.prepared.evaluator_header()),
                    false,
                    account,
                )
            });
            if bounds.start_ms > bounds.end_ms.min(self.last) && missing.is_none() {
                return map_effects.finish(&mut notes);
            }
            let mut run = FoldRun {
                plan: self,
                compiled,
                scope,
                progress: &progress,
                notes: &mut notes,
                control,
                account,
                work: WindowWork::default(),
                rank_bits: AccountedVec::new(account, MemoryKind::Workspace),
                map_effects,
            };
            if let Some(root) = self.aggregate {
                self.run_group(root, catalog, bounds, &mut run, sink)?;
                return run.map_effects.finish(run.notes);
            }
            if let Operator::Numeric(window) = self.operator {
                self.run_numeric_members(
                    window,
                    catalog,
                    bounds,
                    series_labels,
                    &mut missing,
                    &mut range_operands,
                    &mut run,
                    sink,
                )?;
                catalog.query().forward_range_work(
                    run.work.folds,
                    run.work.max_windows,
                    run.work.max_resets,
                );
                run.map_effects.finish(run.notes)?;
                return Ok(());
            }
            if let Operator::Window(window) = self.operator {
                let operator = if matches!(self.root, SeriesRoot::AbsentOverTime(_)) {
                    WindowOperator::Present
                } else {
                    window
                };
                self.run_window_members(
                    operator,
                    catalog,
                    bounds,
                    initial_matrix,
                    future_ms,
                    series_labels,
                    &mut missing,
                    &mut run,
                    sink,
                )?;
                catalog.query().forward_range_work(
                    run.work.folds,
                    run.work.max_windows,
                    run.work.max_resets,
                );
                run.map_effects.finish(run.notes)?;
                return Ok(());
            }
            run.map_effects.finish(run.notes)?;
            if let Some(missing) = missing {
                missing.publish(compiled, false, sink, control, account)?;
            }
            Ok(())
        })();
        if result.is_ok()
            || matches!(&result, Err(ExecutionError::Sink(_)))
            || (!matches!(self.operator, Operator::Single(_)) && operations.is_none())
        {
            *annotations = notes.finish();
        }
        result
    }

    fn keys_collide<Q: QueryProvider>(
        &self,
        delayed: bool,
        catalog: &Catalog<'_, Q>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<bool, ExecutionError> {
        // A direct matrix presence scan has no intermediate vector identities.
        if matches!(self.root, SeriesRoot::AbsentOverTime(_)) {
            return Ok(false);
        }
        let input = self.operator.labels();
        let child =
            (!self.maps.is_empty()).then_some(if delayed { LabelProjection::All } else { input });
        let keys = projection_collisions(
            &self.maps,
            input,
            child,
            self.projection,
            delayed,
            |labels| projected_keys_collide(catalog, self.selector, labels, control, account),
        )?;
        Ok(keys.input || keys.intermediate || keys.output)
    }

    fn tick_bounds(&self) -> TimeBounds {
        TimeBounds {
            start_ms: self.first,
            end_ms: self.last,
        }
    }

    fn series_scan(&self) -> MovingScan {
        MovingScan {
            ticks: self.tick_bounds(),
            schedule: self.schedule,
            statistics_only: self.statistics_only,
        }
    }

    fn supports_float_window_maps(
        maps: &[Map],
        grouped: bool,
        headers: bool,
        mapped_profile: bool,
    ) -> bool {
        (!mapped_profile || (!grouped && !headers))
            && maps.iter().copied().all(|map| match map {
                Map::Labels(_) | Map::Negate => !grouped,
                Map::Function(PointwiseFunction::Float(..))
                | Map::FunctionParameters { .. }
                | Map::Scalar { .. } => !mapped_profile || !map.needs_tick_diagnostics(),
                Map::Histogram { .. } => !mapped_profile,
                _ => false,
            })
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

fn prepare_bare_subquery<'q>(
    query: &'q CompiledQuery,
    prepared: &Prepared<'_>,
    node: NodeId,
    control: &Control,
    account: &'q QueryAccounting,
) -> Result<graph::Graph<'q>, ExecutionError> {
    let Expr::Subquery {
        expression,
        range_expression,
        step_expression,
        modifiers,
        ..
    } = &query.expression.arena[node].expression
    else {
        unreachable!("bare subquery")
    };
    if range_expression.is_some()
        || step_expression.is_some()
        || modifiers.original_offset_expression.is_some()
        || !plain_time(modifiers, modifiers.original_offset)
    {
        return Err(EvaluationError::Unsupported(
            "streaming evaluator does not cover this subquery",
        )
        .into());
    }
    let inner = prepared.subquery_scope(node, control, account)?;
    let expression = query
        .expression
        .arena
        .unparenthesized(*expression, control, account)?;
    let (series_root, input) =
        SeriesRoot::from_expression(query, prepared, expression, control, account)?;
    let child = match Plan::prepare(
        query,
        prepared,
        series_root,
        input,
        expression,
        true,
        Some(inner),
        control,
        account,
    )? {
        PreparedQuery::Graph(graph) => graph,
        _ => {
            return Err(EvaluationError::Unsupported(
                "streaming evaluator does not cover this subquery child",
            )
            .into());
        }
    };
    graph::Graph::bare_subquery(child, inner, query, prepared, control, node, account)
}

fn prepare_binary_graph<'q>(
    query: &'q CompiledQuery,
    prepared: &Prepared<'_>,
    node: NodeId,
    control: &Control,
    account: &'q QueryAccounting,
) -> Result<graph::Graph<'q>, ExecutionError> {
    let node = query
        .expression
        .arena
        .unparenthesized(node, control, account)?;
    if vector_vector_binary(query, node) {
        let Expr::Binary {
            left,
            right,
            operator,
            matching,
            return_bool,
        } = &query.expression.arena[node].expression
        else {
            unreachable!("vector binary expression")
        };
        let left = prepare_binary_graph(query, prepared, *left, control, account)?;
        let right = prepare_binary_graph(query, prepared, *right, control, account)?;
        return Ok(graph::Graph::binary(
            left,
            right,
            *operator,
            matching.clone().expect("typed vector matching"),
            *return_bool,
            Grid::from(prepared.evaluator_header()),
            node,
            prepared,
            account,
        ));
    }
    let (series_root, input) =
        SeriesRoot::from_expression(query, prepared, node, control, account)?;
    match Plan::prepare(
        query,
        prepared,
        series_root,
        input,
        node,
        true,
        None,
        control,
        account,
    )? {
        PreparedQuery::Graph(graph) => Ok(graph),
        _ => Err(EvaluationError::Unsupported(
            "streaming evaluator does not cover this binary operand",
        )
        .into()),
    }
}

fn graph_aggregate(expression: &Expr) -> bool {
    match expression {
        Expr::Aggregate {
            operator,
            expression: Some(_),
            parameter,
            ..
        } => {
            (parameter.is_none() && crate::aggregation::ordinary(*operator))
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

fn raw_leaf_node(
    query: &CompiledQuery,
    mut node: NodeId,
    prepared: &Prepared<'_>,
    control: &Control,
    account: &QueryAccounting,
) -> Result<Option<NodeId>, ExecutionError> {
    let arena = &query.expression.arena;
    loop {
        node = arena.unparenthesized(node, control, account)?;
        if vector_vector_binary(query, node) {
            return Ok(Some(node));
        }
        match &arena[node].expression {
            Expr::Selector(_) => return Ok(Some(node)),
            Expr::Aggregate {
                expression: Some(child),
                ..
            } if graph_aggregate(&arena[node].expression) => node = *child,
            Expr::Call { .. } | Expr::Binary { .. } => {
                let Some((_, child)) =
                    graph::MapOperator::parse(node, query, prepared, control, account)?
                else {
                    return Ok(None);
                };
                node = child;
            }
            _ => return Ok(None),
        }
    }
}

fn raw_graph_candidate(
    query: &CompiledQuery,
    input: NodeId,
    prepared: &Prepared<'_>,
    control: &Control,
    account: &QueryAccounting,
) -> Result<bool, ExecutionError> {
    let arena = &query.expression.arena;
    let mut node = input;
    loop {
        node = arena.unparenthesized(node, control, account)?;
        if vector_vector_binary(query, node) {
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
                if matches!(function.name, "sort" | "sort_desc" | "scalar" | "vector") {
                    node = arguments[0];
                } else if crate::label_functions::is_label_call(&arena[node].expression) {
                    node = arguments[0];
                } else if let Some(histogram) =
                    crate::histogram_call::Function::parse(function.name)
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
            Expr::Aggregate {
                expression: Some(child),
                ..
            } if graph_aggregate(&arena[node].expression) => {
                return raw_leaf_node(query, *child, prepared, control, account)
                    .map(|leaf| leaf.is_some());
            }
            Expr::Selector(_) => return Ok(true),
            _ => return Ok(false),
        }
    }
}

fn plain_time(m: &crate::frontend::ast::SelectorModifiers, offset_ns: i64) -> bool {
    offset_ns == 0 && m.timestamp.is_none() && m.start_or_end.is_none()
}

fn computed_ring_capacity(outer: WindowSchedule, inner_step_ms: i64) -> Option<usize> {
    if inner_step_ms <= 0 {
        return None;
    }
    let inner = i128::from(inner_step_ms);
    // Retain one outer window, points arriving before its next outer settlement, and the current point.
    let span = i128::from(outer.width).checked_add(i128::from(outer.step_ms))?;
    usize::try_from((span + inner - 1) / inner + 1).ok()
}

fn window_schedule(grid: Grid, range_ns: i64, lookback_ms: i64) -> Option<(WindowSchedule, i64)> {
    let interior_width = range_ns / 1_000_000;
    let width = interior_width.checked_add(lookback_ms)?;
    let span = grid.end_ms.checked_sub(grid.start_ms)?;
    if !grid.forward_without_wrap()
        || interior_width <= 0
        || grid.start_ms.checked_sub(width).is_none()
    {
        return None;
    }
    let schedule = WindowSchedule {
        step_ms: grid.interval_ms,
        width,
        range_ns,
        max_windows: usize::try_from((width - 1) / grid.interval_ms + 1).unwrap_or(usize::MAX),
    };
    let last = if span < 0 {
        grid.end_ms
    } else {
        grid.start_ms + (span / grid.interval_ms) * grid.interval_ms
    };
    Some((schedule, last))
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
            Self::DropReserved => !crate::evaluator::metadata(name),
        }
    }
}

fn projected_hash(
    series: &impl Series,
    projection: LabelProjection,
    control: &Control,
    account: &QueryAccounting,
) -> Result<u64, EvaluationError> {
    crate::label_hash::full_views(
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
    let mut name = &[][..];
    for i in 0..series.label_count() {
        control.check()?;
        let label = series.label(i);
        if label.name == b"__name__" {
            name = label.value;
        }
        if projection.keeps(label.name) {
            labels.push(label);
        }
    }
    Ok((name, labels))
}
