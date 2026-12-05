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
    range_rolling::{RollingOperator, WindowSchedule, WindowWork, Windows, first_window_tick},
    range_windows::{HistogramWindow, MovingWindows, WindowOperator},
    statistics::{OwnedSamples, PrimaryProgress},
    streaming::selector::SelectorValue,
    value::SampleValueRef,
};
use std::ops::ControlFlow;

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
use numeric::NumericWindow;
#[path = "selection.rs"]
mod selection;
#[path = "stored_window.rs"]
mod stored_window;
use stored_window::StoredWindow;
#[path = "staged.rs"]
mod staged;
use staged::{MissingTicks, ProductiveTick};
#[path = "subquery.rs"]
mod subquery;

#[cfg(test)]
#[path = "query_tests.rs"]
mod tests;

pub(super) enum PreparedQuery<'q> {
    Scalar(streaming_scalar::ScalarPlan<'q>),
    Selector(selection::SelectionPlan),
    Matrix(matrix::MatrixPlan),
    Windows(Plan),
    InvalidModifier(crate::evaluator::MatrixModifierError),
}

impl<'q> PreparedQuery<'q> {
    pub(super) fn prepare(
        query: &'q CompiledQuery,
        prepared: &Prepared<'_>,
        control: &Control,
        account: &QueryAccounting,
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
        let (series_root, input) =
            SeriesRoot::from_expression(query, prepared, root, control, account)?;
        if let Some(plan) = selection::SelectionPlan::prepare(
            query,
            prepared,
            series_root,
            input,
            control,
            account,
        )? {
            return Ok(Self::Selector(plan));
        }
        if let Some(plan) = matrix::MatrixPlan::prepare(query, prepared, control, account)? {
            return Ok(Self::Matrix(plan));
        }
        Plan::prepare(query, prepared, series_root, input, control, account)
    }

    #[allow(clippy::too_many_arguments)]
    pub(super) fn run<Q: QueryProvider, S: OutputSink>(
        mut self,
        query: &CompiledQuery,
        catalog: &Catalog<'_, Q>,
        scope: EvaluationScope<'_>,
        control: &Control,
        account: &QueryAccounting,
        sink: &mut S,
        notes: &mut Annotations,
    ) -> Result<(), ExecutionError> {
        let result = match &mut self {
            Self::Scalar(plan) => plan.run(scope, control, account, sink),
            Self::Selector(plan) => plan.run(query, catalog, scope, control, account, sink, notes),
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
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<PreparedQuery<'q>, ExecutionError> {
        let unsupported =
            || EvaluationError::Unsupported("streaming evaluator does not cover this expression");
        let grid = Grid::from(prepared.evaluator_header());
        let instant = prepared.header.step_ms == 0;
        if !grid.forward_without_wrap()
            || (!instant
                && (prepared.header.value_type != ValueType::Matrix
                    || grid.interval_ms != prepared.header.step_ms))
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
            && function.name == "avg_over_time"
            && let [arg] = &arguments[..]
        {
            let arg = arena.unparenthesized(*arg, control, account)?;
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
                let (schedule, last) = window_schedule(grid, *range, 0).ok_or_else(unsupported)?;
                outer = Some(subquery::Average {
                    node: root,
                    first: grid.start_ms,
                    last,
                    schedule,
                });
                inner_grid = prepared.subquery_scope(arg, control, account)?;
                node = arena.unparenthesized(*expression, control, account)?;
            }
        }
        let map_grid = inner_grid;
        let mut group_without = false;
        let aggregate = match &arena[node].expression {
            Expr::Aggregate {
                operator: TokenKind::SUM | TokenKind::AVG,
                expression: Some(child),
                parameter: None,
                without,
                ..
            } => {
                let root = node;
                group_without = *without;
                node = arena.unparenthesized(*child, control, account)?;
                Some(root)
            }
            _ => None,
        };
        if (outer.is_some() && aggregate.is_none())
            || (series_root.absence().is_some() && aggregate.is_some())
        {
            return Err(unsupported().into());
        }
        if let Some(root) = aggregate
            && outer.is_none()
            && let Expr::Selector(selector) = &arena[node].expression
        {
            let lookback_ms = prepared.lookback_ms(query.options.lookback_ms);
            let offset_ns = prepared.offset(node, selector.modifiers.original_offset);
            let fixed = prepared.timestamp(node, &selector.modifiers).is_some();
            let named = selector.matchers.iter().flatten().any(|matcher| {
                matcher.kind == MatchType::Equal
                    && &*matcher.name == b"__name__"
                    && !matcher.value.is_empty()
            });
            let span = grid.end_ms.checked_sub(grid.start_ms);
            if !matches!(series_root, SeriesRoot::Values)
                || lookback_ms < 0
                || fixed
                || !plain_time(&selector.modifiers, offset_ns)
                || selector.modifiers.original_offset_expression.is_some()
                || selector.anchored
                || selector.smoothed
                || !named
                || grid.interval_ms <= 0
                || span.is_none_or(|span| span < 0)
                || grid.start_ms.checked_sub(lookback_ms).is_none()
                || !grid.steps().is_ok_and(|steps| steps > 0)
            {
                return Err(unsupported().into());
            }
            let span = span.expect("checked raw selector grid");
            let last = grid.end_ms - span % grid.interval_ms;
            return Ok(PreparedQuery::Windows(Self {
                selector: node,
                argument: node,
                root: series_root,
                fold: root,
                operator: Operator::Raw,
                statistics_only: false,
                projection: Operator::Raw.labels(),
                maps: AccountedVec::new(account, MemoryKind::Workspace),
                parameter_nodes: [None; 2],
                aggregate: Some(root),
                outer: None,
                map_grid,
                schedule: WindowSchedule {
                    step_ms: grid.interval_ms,
                    width: lookback_ms,
                    range_ns: 0,
                    max_windows: 0,
                },
                first: grid.start_ms,
                last,
            }));
        }
        if group_without {
            return Err(unsupported().into());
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
        let operator = if instant || fixed {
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
                || !plain_time(&s.modifiers, offset_ns)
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
        Ok(PreparedQuery::Windows(Self {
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
            outer,
            map_grid,
            schedule,
            first: inner_grid.start_ms,
            last,
        }))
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
            let typed_trim = if self.aggregate.is_none() {
                let single_kind =
                    !matches!(self.operator, Operator::Window(op) if op.can_return_histograms());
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
                proven
            } else {
                false // The grouped reader owns its existing typed admission.
            };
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
            let bounds = if matches!(self.operator, Operator::Raw) {
                scope.data_bounds
            } else {
                TimeBounds {
                    start_ms: (self.first - self.schedule.width + 1)
                        .max(scope.data_bounds.start_ms),
                    end_ms: scope.data_bounds.end_ms,
                }
            };
            if let SeriesRoot::AbsentOverTime(argument) = self.root {
                let grid = Grid::from(scope.prepared.evaluator_header());
                let mut missing = MissingTicks::new(argument, grid, false, account);
                if bounds.start_ms <= bounds.end_ms.min(self.last) {
                    for ordinal in 0..rows {
                        control.check()?;
                        let mut work = WindowWork::default();
                        let result = catalog
                            .with_series(self.selector, ordinal, |series| {
                                self.series_scan().run(
                                    || self.open_windows(WindowOperator::Present, true, account),
                                    series,
                                    bounds,
                                    initial_matrix,
                                    control,
                                    account,
                                    &mut work,
                                    &mut |tick, value, units, _| {
                                        progress.add(units);
                                        scope.prepared.sample_statistics_time(
                                            self.fold, tick, control, account,
                                        )?;
                                        if value.is_some() {
                                            missing.present(tick, control, account)?;
                                        }
                                        Ok(())
                                    },
                                )
                            })
                            .expect("expanded range-function roster");
                        catalog.query().forward_range_work(
                            work.folds,
                            work.max_windows,
                            work.max_resets,
                        );
                        result?;
                        missing.finish_member(control, account)?;
                    }
                }
                return missing.publish(
                    compiled,
                    compiled.options.delayed_name_removal,
                    sink,
                    control,
                    account,
                );
            }
            let mut missing = self.root.absence().map(|arg| {
                MissingTicks::new(
                    arg,
                    Grid::from(scope.prepared.evaluator_header()),
                    false,
                    account,
                )
            });
            let rows = if bounds.start_ms > bounds.end_ms.min(self.last) {
                if missing.is_none() {
                    return map_effects.finish(&mut notes);
                }
                0
            } else {
                rows
            };
            let mut run = FoldRun {
                plan: self,
                compiled,
                scope,
                progress: &progress,
                notes: &mut notes,
                control,
                account,
                work: WindowWork::default(),
                map_effects,
            };
            if let Some(root) = self.aggregate {
                self.run_group(root, catalog, bounds, &mut run, sink)?;
                return run.map_effects.finish(run.notes);
            }
            for ordinal in 0..rows {
                control.check()?;
                catalog
                    .with_series(
                        self.selector,
                        ordinal,
                        |series| -> Result<(), ExecutionError> {
                            let rewritten = std::cell::OnceCell::new();
                            let (name, mut views) = match series_labels {
                                SeriesLabels::Projected(projection) if missing.is_none() => {
                                    let (name, labels) =
                                        projected_labels(series, projection, control, account)?;
                                    (name, Some(labels))
                                }
                                _ => (
                                    maps::series_label(series, b"__name__", control, account)?
                                        .unwrap_or_default(),
                                    None,
                                ),
                            };
                            let first_label =
                                (series.label_count() != 0).then(|| series.label(0).name);
                            let mut output =
                                |run: &mut FoldRun<'_>,
                                 time,
                                 value: Option<SampleValueRef<'_>>,
                                 units,
                                 samples: Option<OwnedSamples>|
                                 -> Result<(), ExecutionError> {
                                    let Some(value) = run.value(
                                        ordinal,
                                        time,
                                        value,
                                        units,
                                        name,
                                        first_label,
                                        |vector| {
                                            series_labels
                                                .metric_at(series, vector, control, account)
                                        },
                                    )?
                                    else {
                                        return Ok(());
                                    };
                                    if let Some(missing) = &mut missing {
                                        return Ok(missing.present(time, control, account)?);
                                    }
                                    let _sample = samples.or_else(|| {
                                        crate::statistics::hold_float(account, value.as_ref())
                                    });
                                    let labels = match &views {
                                        Some(labels) => labels,
                                        None => views.insert(
                                            series_labels
                                                .views(series, &rewritten, control, account)?,
                                        ),
                                    };
                                    scheduled_output::emit_point(
                                        sink,
                                        ordinal,
                                        labels,
                                        SampleRef {
                                            time_ms: time,
                                            start_time_ms: 0,
                                            value: value.as_ref(),
                                        },
                                        control,
                                        account,
                                    )?;
                                    account.output(1);
                                    Ok(())
                                };
                            let mut work = WindowWork::default();
                            let result = match self.operator {
                                Operator::Single(_) | Operator::Raw => {
                                    unreachable!("single window or raw aggregate already evaluated")
                                }
                                Operator::Window(window) => self.series_scan().run(
                                    || self.open_windows(window, typed_trim, account),
                                    series,
                                    bounds,
                                    initial_matrix,
                                    control,
                                    account,
                                    &mut work,
                                    &mut |t, v, units, notes| {
                                        run.window_notes(notes, name)?;
                                        output(&mut run, t - future_ms, v, units, None)
                                    },
                                ),
                                Operator::Numeric(window) => self.scan_numeric(
                                    window,
                                    catalog.query(),
                                    series,
                                    bounds,
                                    control,
                                    account,
                                    &mut range_operands,
                                    &mut work,
                                    &mut |tick, result, units, quantile| {
                                        run.annotations(&result, quantile, name)?;
                                        if result.nonempty {
                                            output(
                                                &mut run,
                                                tick,
                                                result.value.as_ref().map(|value| value.as_ref()),
                                                units,
                                                result.float_samples,
                                            )?;
                                        }
                                        Ok(())
                                    },
                                ),
                            };
                            catalog.query().forward_range_work(
                                work.folds,
                                work.max_windows,
                                work.max_resets,
                            );
                            result
                        },
                    )
                    .expect("expanded roster")?;
                if let Some(missing) = &mut missing {
                    missing.finish_member(control, account)?;
                }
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

    fn open_windows(
        &self,
        operator: WindowOperator,
        typed_trim: bool,
        account: &QueryAccounting,
    ) -> MovingWindows {
        // A grouped consumer can queue floats. A float map removes every histogram before that queue.
        let accepts_histograms = typed_trim
            && operator.can_return_histograms()
            && (self.aggregate.is_none()
                || matches!(
                    operator,
                    WindowOperator::Last | WindowOperator::Select(FoldKind::First)
                ) && self.maps.iter().any(|map| {
                    matches!(
                        map,
                        Map::Function(PointwiseFunction::Float(..))
                            | Map::FunctionParameters { .. }
                            | Map::Histogram { .. }
                    )
                }));
        MovingWindows::new(operator, self.first, account, accepts_histograms)
    }
}

struct MovingScan {
    ticks: TimeBounds,
    schedule: WindowSchedule,
    statistics_only: bool,
}

impl MovingScan {
    #[allow(clippy::too_many_arguments)]
    fn run(
        &self,
        open_windows: impl FnOnce() -> MovingWindows,
        series: &impl Series,
        bounds: TimeBounds,
        initial_matrix: Option<crate::streaming::MatrixInterval>,
        control: &Control,
        account: &QueryAccounting,
        work: &mut WindowWork,
        output: &mut impl FnMut(
            i64,
            Option<SampleValueRef<'_>>,
            u64,
            &[Option<AnnotationKind>],
        ) -> Result<(), ExecutionError>,
    ) -> Result<(), ExecutionError> {
        let Some(mut input) =
            crate::streaming::open_window_cursor(series, bounds, initial_matrix, control, account)?
        else {
            return Ok(());
        };
        if let Some(first) = input.keep_from().filter(|first| *first > self.ticks.end_ms) {
            // Complete the priming read even when the first position is past the last lookup.
            input.advance_window(self.ticks.end_ms, control, |_, _| Ok(()))?;
            input.release_through(first, control)?;
            return Ok(());
        }
        let mut windows = open_windows();
        let mut captures = OwnedSamples::new(account, 0);
        let mut decoder = self
            .statistics_only
            .then(crate::histogram_stats::StatisticsDecoder::default);
        let kind = windows.histogram_operator();
        let mut next_tick = self.ticks.start_ms;
        let end = self.ticks.end_ms.min(bounds.end_ms);
        let scanned = (|| {
            loop {
                let through = input.advance_window_until(
                    self.ticks.end_ms,
                    kind.is_some(),
                    control,
                    |s, _| {
                        // Between evaluation ticks an input can only add to open windows.
                        if next_tick < s.time_ms {
                            if windows
                                .first_histogram_window(self.schedule)
                                .filter(|w| w.needs_replay)
                                .is_some_and(|w| w.tick < s.time_ms)
                            {
                                // This successor proves the gap. Replay before admitting it.
                                return Ok(ControlFlow::Break(s.time_ms - 1));
                            }
                            windows.finish_before(
                                s.time_ms,
                                self.schedule,
                                control,
                                &mut captures,
                                account,
                                output,
                            )?;
                            next_tick = first_window_tick(
                                s.time_ms,
                                self.ticks.start_ms,
                                self.ticks.end_ms,
                                self.schedule.step_ms,
                            );
                        }
                        {
                            let projected = decoder
                                .as_mut()
                                .map(|d| d.next_accounted(s.value, control, account))
                                .transpose()?;
                            let projected_sample = projected.as_ref().map(|(value, _)| SampleRef {
                                value: value.as_ref(),
                                ..*s
                            });
                            windows.receive(
                                projected_sample.as_ref().unwrap_or(s),
                                self.ticks,
                                self.schedule,
                                control,
                                &mut captures,
                                work,
                            )?;
                            if let Some((
                                crate::histogram_stats::Projection::Histogram { hint, .. },
                                _,
                            )) = projected
                            {
                                windows.remember_header_hint(hint, account);
                            }
                        }
                        if s.time_ms == next_tick && next_tick < self.ticks.end_ms {
                            if windows
                                .first_histogram_window(self.schedule)
                                .filter(|w| w.needs_replay)
                                .is_some_and(|w| w.tick == s.time_ms)
                            {
                                return Ok(ControlFlow::Break(s.time_ms));
                            }
                            windows.finish_before(
                                s.time_ms + 1,
                                self.schedule,
                                control,
                                &mut captures,
                                account,
                                output,
                            )?;
                            next_tick += self.schedule.step_ms;
                        }
                        Ok(ControlFlow::Continue(()))
                    },
                )?;
                let pending = windows.first_histogram_window(self.schedule);
                if through == end && pending.filter(|w| w.needs_replay).is_none() {
                    // Finish the remaining ordinary outputs after dropping this member's cursor.
                    return Ok(None);
                }
                let mut replay = |window: HistogramWindow| {
                    self.replay_histogram_window(
                        kind.expect("classified histogram window"),
                        window,
                        &mut input,
                        control,
                        account,
                        work,
                    )
                };
                let settle_before = through.saturating_add(1).min(self.ticks.end_ms);
                if next_tick < settle_before {
                    windows.finish_with_replay(
                        settle_before,
                        self.schedule,
                        control,
                        &mut captures,
                        account,
                        &mut replay,
                        output,
                    )?;
                    next_tick = first_window_tick(
                        settle_before,
                        self.ticks.start_ms,
                        self.ticks.end_ms,
                        self.schedule.step_ms,
                    );
                }
                let pending = windows.first_histogram_window(self.schedule);
                if through == end {
                    return if let Some(w) = pending.filter(|w| w.needs_replay)
                        && w.tick == self.ticks.end_ms
                    {
                        replay(w).map(Some)
                    } else {
                        Ok(None)
                    };
                }
                // A fixed window that contains a float can never require histogram arithmetic.
                let released =
                    pending.map_or(through, |w| (w.tick - self.schedule.width).min(through));
                if input.keep_from().is_some_and(|from| from <= released) {
                    input.release_through(released, control)?;
                }
            }
        })();
        drop(decoder);
        account.samples_read(windows.read_units(account));
        let mut final_histogram = scanned?;
        input.release_through(end, control)?;
        drop(input);
        windows.finish_with_replay(
            self.ticks.end_ms + 1,
            self.schedule,
            control,
            &mut captures,
            account,
            &mut |_| {
                Ok(final_histogram
                    .take()
                    .expect("final histogram arithmetic completed before close"))
            },
            output,
        )
    }

    #[allow(clippy::too_many_arguments)]
    fn replay_histogram_window(
        &self,
        kind: WindowOperator,
        window: HistogramWindow,
        reader: &mut crate::streaming::SeriesReader<'_, impl crate::streaming::SeriesSource>,
        control: &Control,
        account: &QueryAccounting,
        work: &mut WindowWork,
    ) -> Result<crate::range_step::Output, ExecutionError> {
        use crate::range_step::{Kernel, Pass};

        let HistogramWindow {
            tick,
            count: members,
            last_member,
            ..
        } = window;
        let start = (tick - self.schedule.width + 1)
            .max(reader.keep_from().expect("retained histogram window"));
        let grid = Grid {
            start_ms: self.ticks.start_ms,
            end_ms: tick,
            interval_ms: self.schedule.step_ms,
        };
        // An exact stale endpoint is part of the forward cursor position. Revisit it
        // before continuing so a seek cannot skip the next sample or a required EOF.
        let replay_end = if tick < self.ticks.end_ms && reader.scanned_to() == Some(tick) {
            tick
        } else {
            last_member
        };
        let mut visit = |consume: &mut dyn FnMut(
            u64,
            SampleRef<'_>,
        ) -> Result<(), ExecutionError>|
         -> Result<(), ExecutionError> {
            let mut last_seen = None;
            let mut count = 0;
            let mut decoder = window
                .first_hint
                .map(|_| crate::histogram_stats::StatisticsDecoder::default());
            reader.replay_window(start, replay_end, control, |mut sample, _| {
                let mut projected = decoder
                    .as_mut()
                    .map(|d| d.next_accounted(sample.value, control, account))
                    .transpose()?;
                if let Some((projection, _)) = &mut projected {
                    if count == 0
                        && let crate::histogram_stats::Projection::Histogram { hint, .. } =
                            projection
                    {
                        *hint = window.first_hint.expect("forward header hint");
                    }
                    sample.value = projection.as_ref();
                }
                let sample = numeric::first_window_view(sample, grid);
                if !sample.value.is_stale() {
                    if matches!(sample.value, SampleValueRef::Float(_)) {
                        return Err(
                            StorageError::Invalid("histogram window changed on replay").into()
                        );
                    }
                    last_seen = Some(sample.time_ms);
                    work.folds = work.folds.saturating_add(1);
                    consume(count, sample)?;
                    count += 1;
                }
                Ok(())
            })?;
            if count != members || last_seen != Some(last_member) {
                return Err(StorageError::Invalid("histogram window changed on replay").into());
            }
            Ok(())
        };
        let mut kernel = match kind {
            WindowOperator::Rolling(RollingOperator::Numeric(kind)) => {
                Kernel::Fold(crate::range_reduce::FoldStep::for_histogram_window(kind))
            }
            WindowOperator::Rolling(RollingOperator::Extrapolated {
                kind,
                start_timestamps,
            }) => {
                let window = self.schedule.rate_window(tick, start_timestamps);
                Kernel::Rate(crate::range_rates::Step::for_histograms(
                    window.into(),
                    kind,
                ))
            }
            WindowOperator::Rolling(RollingOperator::Extended { kind, smoothed }) => {
                let input = self.schedule.extended_window(tick, smoothed).into();
                let mut rate =
                    crate::range_extended::ForwardRange::new(input, kind, smoothed, account);
                visit(&mut |_, sample| {
                    rate.receive(sample);
                    Ok(())
                })?;
                let output = rate.finish(control, account, |consume| {
                    visit(&mut |i, sample| Ok(consume(i, sample)?))
                })?;
                return Ok(output.into());
            }
            WindowOperator::SmoothedSelector => {
                let center = tick - self.schedule.width / 2;
                let input =
                    crate::range_extended::smooth_input(center, self.schedule.range_ns, None);
                let mut smooth = crate::range_extended::ForwardSmooth::new(input, account);
                visit(&mut |_, sample| {
                    smooth.receive(sample);
                    Ok(())
                })?;
                let output = smooth.finish(control, account, |consume| {
                    visit(&mut |i, sample| Ok(consume(i, sample)?))
                })?;
                return Ok(output.into());
            }
            _ => unreachable!("only histogram arithmetic requests a replay"),
        };
        loop {
            visit(&mut |_, sample| Ok(kernel.receive(sample, control, account)?))?;
            match kernel.finish_pass(control, account)? {
                Pass::Complete(result) => return Ok(result),
                Pass::Replay => {}
                Pass::Backing(_) => unreachable!("histogram folds and rates need no backing store"),
            }
        }
    }
}

fn plain_time(m: &crate::frontend::ast::SelectorModifiers, offset_ns: i64) -> bool {
    offset_ns == 0 && m.timestamp.is_none() && m.start_or_end.is_none()
}

fn window_schedule(grid: Grid, range_ns: i64, lookback_ms: i64) -> Option<(WindowSchedule, i64)> {
    let interior_width = range_ns / 1_000_000;
    let width = interior_width.checked_add(lookback_ms)?;
    let span = grid.end_ms.checked_sub(grid.start_ms)?;
    if !grid.forward_without_wrap()
        || interior_width <= 0
        || grid.start_ms.checked_sub(width).is_none()
        || (span >= grid.interval_ms && grid.interval_ms > width)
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
