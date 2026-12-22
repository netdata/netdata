// SPDX-License-Identifier: GPL-3.0-or-later
//! Evaluate pointwise consumers in expression order on a completed series value.
use super::*;
use crate::{
    base::statistics::ValueParts,
    eval::series::selector::{SelectorPoint, SelectorValue},
    frontend::bytes::Bytes,
    functions::binary::value::Diagnostic,
    functions::pointwise::PointwiseFunction,
    histogram::functions::Distribution,
    model::result::OwnedValue,
    plan::scopes::Traversal,
};

struct MapFailure {
    order: (usize, i64, usize),
    error: ExecutionError,
}

enum MapNotes {
    Scalar(NodeId, Diagnostic),
    SingletonTrim(NodeId, [Option<AnnotationKind>; 2]),
    Histogram {
        notes: AnnotationBuilder,
        metric: Option<(usize, AccountedVec<u8>)>,
    },
}

pub(super) struct MapEffects<'a> {
    maps: &'a [Map],
    query: &'a CompiledQuery,
    control: &'a Control,
    account: &'a QueryAccounting,
    failure: Option<MapFailure>,
    // Allocate on the first diagnostic. At completion each child merges before its parent.
    by_depth: AccountedVec<Option<MapNotes>>,
    operands: AccountedVec<(NodeId, scalar::OperandPlan)>,
    grid: Option<Grid>,
    external_scalars: bool,
}

#[derive(Clone, Copy)]
pub(super) enum ScalarParameter {
    Literal(f64),
    Tick(NodeId),
    Vector(NodeId),
}

impl<'a> MapEffects<'a> {
    pub(super) fn new(
        mut maps: &'a [Map],
        query: &'a CompiledQuery,
        control: &'a Control,
        account: &'a QueryAccounting,
    ) -> Self {
        // Label calls outside the value maps require no work on the per-point path.
        while let [Map::Labels(_), rest @ ..] = maps {
            maps = rest;
        }
        while let [rest @ .., Map::Labels(_)] = maps {
            maps = rest;
        }
        Self {
            maps,
            query,
            control,
            account,
            failure: None,
            by_depth: AccountedVec::new(account, MemoryKind::Workspace),
            operands: AccountedVec::new(account, MemoryKind::Workspace),
            grid: None,
            external_scalars: false,
        }
    }

    pub(super) fn new_request(
        maps: &'a [Map],
        query: &'a CompiledQuery,
        prepared: &Prepared<'_>,
        grid: Grid,
        control: &'a Control,
        account: &'a QueryAccounting,
    ) -> Result<Self, ExecutionError> {
        let mut result = Self::new(maps, query, control, account);
        for map in maps {
            let parameters: &[ScalarParameter] = match map {
                Map::Scalar { parameter, .. } => std::slice::from_ref(parameter),
                Map::Histogram { parameters, .. } | Map::FunctionParameters { parameters, .. } => {
                    parameters
                }
                _ => continue,
            };
            for parameter in parameters {
                match *parameter {
                    ScalarParameter::Tick(node) => result.prepare_operand(node, prepared)?,
                    ScalarParameter::Vector(_) => {
                        return Err(EvaluationError::Unsupported(
                            "vector-sourced scalar requires a graph operand",
                        )
                        .into());
                    }
                    ScalarParameter::Literal(_) => {}
                }
            }
        }
        result.grid = Some(grid);
        Ok(result)
    }

    pub(super) fn new_graph_request(
        maps: &'a [Map],
        query: &'a CompiledQuery,
        grid: Grid,
        control: &'a Control,
        account: &'a QueryAccounting,
    ) -> Self {
        let mut result = Self::new(maps, query, control, account);
        result.external_scalars = true;
        result.grid = Some(grid);
        result
    }

    fn prepare_operand(
        &mut self,
        node: NodeId,
        prepared: &Prepared<'_>,
    ) -> Result<(), ExecutionError> {
        if self
            .operands
            .iter()
            .any(|(candidate, _)| *candidate == node)
        {
            return Ok(());
        }
        let plan = scalar::operand(self.query, prepared, node, self.control, self.account)?
            .expect("admitted request scalar operand");
        self.operands.push((node, plan));
        Ok(())
    }

    fn scalar_resolving(
        &mut self,
        parameter: ScalarParameter,
        time_ms: i64,
        resolve: &mut dyn FnMut(NodeId, i64) -> Result<Option<f64>, ExecutionError>,
    ) -> Result<f64, ExecutionError> {
        match parameter {
            ScalarParameter::Literal(value) => Ok(value),
            ScalarParameter::Tick(node) | ScalarParameter::Vector(node) => {
                if let Some(value) = resolve(node, time_ms)? {
                    return Ok(value);
                }
                if self.external_scalars {
                    return Err(ExecutionError::Internal);
                }
                let index = self
                    .operands
                    .iter()
                    .position(|(candidate, _)| *candidate == node)
                    .expect("prepared request scalar operand");
                self.operands[index]
                    .1
                    .evaluate(time_ms, self.control, self.account)
            }
        }
    }

    pub(super) fn is_empty(&self) -> bool {
        self.maps.is_empty()
    }

    /// The maps in application order with their depth, innermost first.
    pub(super) fn applied(&self) -> impl Iterator<Item = (usize, Map)> + '_ {
        self.maps.iter().rev().copied().enumerate()
    }

    /// Raise the earliest failure if it precedes `order` (map depth, tick, ordinal), as Go
    /// evaluates each map over the whole range before the next one.
    pub(super) fn failure_before(&mut self, order: (usize, i64, usize)) -> Option<ExecutionError> {
        if self
            .failure
            .as_ref()
            .is_some_and(|failure| failure.order < order)
        {
            self.failure.take().map(|failure| failure.error)
        } else {
            None
        }
    }

    /// Go keeps the last incompatible operand per tick, then merges the distinct messages.
    pub(super) fn prepare_moving_trim(
        &mut self,
        members: usize,
        mut single_kind: bool,
    ) -> Result<bool, Interrupted> {
        for (depth, map) in self.maps.iter().rev().copied().enumerate() {
            if map.needs_tick_diagnostics() {
                if members == 1 && !single_kind {
                    let Map::Scalar { node, .. } = map else {
                        unreachable!()
                    };
                    let slot = self.notes_at(depth)?;
                    if !matches!(slot, Some(MapNotes::SingletonTrim(n, _)) if *n == node) {
                        *slot = Some(MapNotes::SingletonTrim(node, [None; 2]));
                    }
                }
                // A left scalar trim drops all points. Outer trims have no operands.
                return Ok(members <= 1 || single_kind);
            }
            single_kind |= match map {
                Map::Function(_) | Map::FunctionParameters { .. } | Map::Histogram { .. } => true,
                Map::Scalar {
                    operator,
                    scalar_left,
                    ..
                } => !matches!(
                    (operator, scalar_left),
                    (TokenKind::MUL, _) | (TokenKind::DIV, false)
                ),
                Map::Labels(_) | Map::Negate => false,
            };
        }
        Ok(true)
    }

    pub(super) fn finish(self, notes: &mut AnnotationBuilder) -> Result<(), ExecutionError> {
        let Self {
            maps,
            query,
            control,
            account,
            failure,
            by_depth,
            mut operands,
            grid,
            external_scalars,
        } = self;
        if let Some(failure) = failure {
            return Err(failure.error);
        }
        let mut children = by_depth.into_iter();
        for map in maps.iter().rev() {
            control.check()?;
            if let Map::Histogram {
                operation: Distribution::Quantile(_),
                parameters,
                parameter,
                ..
            } = *map
            {
                let span = query.expression.arena[parameter].span;
                match parameters[0] {
                    ScalarParameter::Literal(q) => {
                        if !(0.0..=1.0).contains(&q) {
                            notes.add_invalid_quantile(
                                q,
                                span,
                                &query.expression.source,
                                control,
                                account,
                            )?;
                        }
                    }
                    ScalarParameter::Tick(node) if !external_scalars => {
                        let index = operands
                            .iter()
                            .position(|(candidate, _)| *candidate == node)
                            .expect("prepared quantile operand");
                        let mut clock =
                            Traversal::new(grid.expect("dynamic quantile request grid"), true);
                        while let Some((time_ms, _)) = clock.current() {
                            let q = operands[index].1.evaluate(time_ms, control, account)?;
                            if !(0.0..=1.0).contains(&q) {
                                notes.add_invalid_quantile(
                                    q,
                                    span,
                                    &query.expression.source,
                                    control,
                                    account,
                                )?;
                            }
                            clock.advance();
                        }
                    }
                    ScalarParameter::Tick(_) | ScalarParameter::Vector(_) => {}
                }
            }
            let scalar = match children.next().flatten() {
                Some(MapNotes::Scalar(node, Diagnostic::Annotation(kind))) => {
                    Some((node, [Some(kind), None]))
                }
                Some(MapNotes::SingletonTrim(node, kinds)) => Some((node, kinds)),
                Some(MapNotes::Histogram { notes: child, .. }) => {
                    notes.merge(child, &query.expression.source, Some(control), account)?;
                    None
                }
                Some(MapNotes::Scalar(_, Diagnostic::Silent)) | None => None,
            };
            if let Some((node, kinds)) = scalar {
                for kind in kinds.into_iter().flatten() {
                    notes.add(
                        kind,
                        b"",
                        query.expression.arena[node].span,
                        &query.expression.source,
                        control,
                        account,
                    )?;
                }
            }
        }
        Ok(())
    }

    fn notes_at(&mut self, depth: usize) -> Result<&mut Option<MapNotes>, Interrupted> {
        while self.by_depth.len() <= depth {
            self.control.check()?;
            self.by_depth.push(None);
        }
        Ok(&mut self.by_depth[depth])
    }

    fn histogram_note<'n>(
        &mut self,
        depth: usize,
        ordinal: usize,
        vector: NodeId,
        kind: AnnotationKind,
        name: &impl Fn(NodeId) -> Result<Bytes<'n>, ExecutionError>,
    ) -> Result<(), ExecutionError> {
        let (query, control, account) = (self.query, self.control, self.account);
        let expression = &query.expression;
        let span = expression.arena[vector].span;
        let MapNotes::Histogram { notes, metric } =
            self.notes_at(depth)?
                .get_or_insert_with(|| MapNotes::Histogram {
                    notes: AnnotationBuilder::new(account),
                    metric: None,
                })
        else {
            unreachable!("one map per expression depth")
        };
        let metric = if query.options.delayed_name_removal {
            note_metric(metric, ordinal, || name(vector))?
        } else {
            &b""[..]
        };
        if kind == AnnotationKind::BadBucketLabel {
            notes.add_bad_bucket(metric, b"", span, &expression.source, control, account)?;
        } else {
            notes.add(kind, metric, span, &expression.source, control, account)?;
        }
        Ok(())
    }

    fn graph_quantile_note(
        &mut self,
        depth: usize,
        parameter: NodeId,
        q: f64,
    ) -> Result<(), ExecutionError> {
        if (0.0..=1.0).contains(&q) {
            return Ok(());
        }
        let (query, control, account) = (self.query, self.control, self.account);
        let span = query.expression.arena[parameter].span;
        let MapNotes::Histogram { notes, .. } =
            self.notes_at(depth)?
                .get_or_insert_with(|| MapNotes::Histogram {
                    notes: AnnotationBuilder::new(account),
                    metric: None,
                })
        else {
            unreachable!("one map per expression depth")
        };
        notes.add_invalid_quantile(q, span, &query.expression.source, control, account)?;
        Ok(())
    }
}

fn note_metric<'a, 'n: 'a>(
    cached: &'a mut Option<(usize, AccountedVec<u8>)>,
    ordinal: usize,
    name: impl FnOnce() -> Result<Bytes<'n>, ExecutionError>,
) -> Result<&'a [u8], ExecutionError> {
    if cached.as_ref().is_none_or(|(member, _)| *member != ordinal) {
        match name()? {
            Bytes::Borrowed(bytes) => {
                *cached = None;
                return Ok(bytes);
            }
            Bytes::Owned(bytes) => *cached = Some((ordinal, bytes)),
        }
    }
    Ok(&cached.as_ref().unwrap().1)
}

pub(super) fn map_labels(maps: &[Map], input: LabelProjection, delayed: bool) -> LabelProjection {
    let projected = maps
        .iter()
        .rev()
        .fold(input, |labels, map| map.projects(labels));
    if delayed && projected == LabelProjection::DropName {
        LabelProjection::DropReserved
    } else {
        projected
    }
}

#[derive(Default)]
pub(super) struct ProjectionCollisions {
    pub(super) input: bool,
    pub(super) intermediate: bool,
    pub(super) output: bool,
}

// Each immediate map checks its productive keys before an outer map may filter them.
pub(super) fn projection_collisions(
    maps: &[Map],
    input: LabelProjection,
    checked_input: Option<LabelProjection>,
    output: LabelProjection,
    delayed: bool,
    mut collides: impl FnMut(LabelProjection) -> Result<bool, ExecutionError>,
) -> Result<ProjectionCollisions, ExecutionError> {
    let mut cached = [None; 3];
    let mut check = |labels: LabelProjection| -> Result<bool, ExecutionError> {
        let entry = &mut cached[labels as usize];
        if let Some(value) = *entry {
            return Ok(value);
        }
        let value = collides(labels)?;
        *entry = Some(value);
        Ok(value)
    };
    let mut collisions = ProjectionCollisions {
        input: checked_input.map(&mut check).transpose()?.unwrap_or(false),
        ..Default::default()
    };
    if !delayed {
        let mut labels = input;
        // The outermost map is checked with the final output projection below.
        for map in maps.iter().skip(1).rev() {
            labels = map.projects(labels);
            if check(labels)? {
                collisions.intermediate = true;
                break;
            }
        }
    }
    collisions.output = check(output)?;
    Ok(collisions)
}

#[derive(Clone, Copy)]
pub(super) enum Map {
    Negate,
    Labels(NodeId),
    Function(PointwiseFunction),
    FunctionParameters {
        function: PointwiseFunction,
        parameters: [ScalarParameter; 2],
    },
    Histogram {
        operation: Distribution,
        parameters: [ScalarParameter; 2],
        parameter: NodeId,
        vector: NodeId,
    },
    Scalar {
        node: NodeId,
        operator: TokenKind,
        parameter: ScalarParameter,
        scalar_left: bool,
        return_bool: bool,
    },
}

/// Outer request maps consume a completed invariant child on its caller's clock.
pub(super) fn request_map_depth(
    maps: &[Map],
    invariant_depth: Option<usize>,
    root: SeriesRoot,
) -> Option<usize> {
    let depth = invariant_depth?;
    let outer = &maps[..depth];
    let dynamic = outer.iter().copied().any(Map::dynamic);
    (matches!(root, SeriesRoot::Values)
        && !outer.iter().copied().any(Map::needs_tick_diagnostics)
        && (dynamic
            || matches!(
                outer.last(),
                Some(Map::Function(
                    PointwiseFunction::Timestamp { .. }
                        | PointwiseFunction::Float(
                            crate::functions::float::FloatFunction::Calendar(_),
                            _
                        )
                ))
            )))
    .then_some(depth)
}

pub(super) fn map_child(
    query: &CompiledQuery,
    prepared: &Prepared<'_>,
    node: NodeId,
    maps: &mut AccountedVec<Map>,
    control: &Control,
    account: &QueryAccounting,
) -> Result<Option<NodeId>, ExecutionError> {
    let binding = match query.expression.arena[node].expression {
        Expr::Paren(inner)
        | Expr::Unary {
            operator: TokenKind::ADD,
            expression: inner,
        } => return Ok(Some(inner)),
        Expr::Unary {
            operator: TokenKind::SUB,
            expression: inner,
        } => Some((Map::Negate, inner)),
        Expr::Binary { .. } => Map::scalar_argument(query, prepared, node, control, account)?,
        Expr::Call { ref arguments, .. }
            if label_functions::is_label_call(&query.expression.arena[node].expression) =>
        {
            let child = prepared.preprocessing.child(
                &query.expression,
                node,
                arguments[0],
                control,
                account,
            )?;
            Some((Map::Labels(node), child))
        }
        Expr::Call { .. } => pointwise_call(query, prepared, node, control, account)?,
        _ => None,
    };
    Ok(binding.map(|(map, child)| {
        maps.push(map);
        child
    }))
}

fn scalar_parameter(
    query: &CompiledQuery,
    prepared: &Prepared<'_>,
    node: NodeId,
    control: &Control,
    account: &QueryAccounting,
) -> Result<Option<ScalarParameter>, ExecutionError> {
    if let Some(value) = scalar::parameter(query, prepared, node, control, account)? {
        return Ok(Some(ScalarParameter::Literal(value)));
    }
    Ok(
        scalar::graph_operand(query, prepared, node, control, account)?.map(|operand| {
            if operand.sourced() {
                ScalarParameter::Vector(node)
            } else {
                ScalarParameter::Tick(node)
            }
        }),
    )
}

fn pointwise_call(
    query: &CompiledQuery,
    prepared: &Prepared<'_>,
    node: NodeId,
    control: &Control,
    account: &QueryAccounting,
) -> Result<Option<(Map, NodeId)>, ExecutionError> {
    let expression = &query.expression;
    let Expr::Call {
        function: Some(function),
        arguments,
    } = &expression.arena[node].expression
    else {
        return Ok(None);
    };
    let child = |id| {
        prepared
            .preprocessing
            .child(expression, node, id, control, account)
    };
    if matches!(function.name, "histogram_quantile" | "histogram_fraction") {
        let Some((&vector, parameters)) = arguments.split_last() else {
            return Ok(None);
        };
        let vector = child(vector)?;
        let parameter = child(parameters[0])?;
        let Some(first) = scalar_parameter(query, prepared, parameter, control, account)? else {
            return Ok(None);
        };
        let literal = |parameter| match parameter {
            ScalarParameter::Literal(value) => value,
            ScalarParameter::Tick(_) | ScalarParameter::Vector(_) => 0.0,
        };
        let mut values = [first, ScalarParameter::Literal(0.0)];
        let operation = if function.name == "histogram_quantile" {
            Distribution::Quantile(literal(first))
        } else {
            let Some(second) =
                scalar_parameter(query, prepared, child(parameters[1])?, control, account)?
            else {
                return Ok(None);
            };
            values[1] = second;
            Distribution::Fraction(literal(first), literal(second))
        };
        return Ok(Some((
            Map::Histogram {
                operation,
                parameters: values,
                parameter,
                vector,
            },
            vector,
        )));
    }
    if function.arguments.first() != Some(&ValueType::Vector) {
        return Ok(None);
    }
    let Some(mut map) = PointwiseFunction::parse(function.name) else {
        return Ok(None);
    };
    let Some((&child, parameters)) = arguments.split_first() else {
        return Ok(None);
    };
    let child = prepared
        .preprocessing
        .child(expression, node, child, control, account)?;
    let mut dynamic = false;
    let mut operand_parameters = [ScalarParameter::Literal(0.0); 2];
    match &mut map {
        PointwiseFunction::Timestamp { source } => {
            // Go reads a sample's own time only for a selector argument (engine.go 2167-2174);
            // a parenthesized selector in an unvisited parameter, or `+X`, has the step time.
            *source = matches!(expression.arena[child].expression, Expr::Selector(_));
        }
        PointwiseFunction::StartTimestamp { propagate } => {
            *propagate = query.options.start_timestamps
                && matches!(expression.arena[child].expression, Expr::Selector(_));
        }
        PointwiseFunction::Float(_, values) => {
            if parameters.len() > values.len() {
                return Ok(None);
            }
            for (index, (&parameter, slot)) in parameters.iter().zip(values).enumerate() {
                let id = prepared
                    .preprocessing
                    .child(expression, node, parameter, control, account)?;
                let Some(value) = scalar_parameter(query, prepared, id, control, account)? else {
                    return Ok(None);
                };
                match value {
                    ScalarParameter::Literal(value) => *slot = value,
                    ScalarParameter::Tick(_) | ScalarParameter::Vector(_) => dynamic = true,
                }
                operand_parameters[index] = value;
            }
        }
        _ => {}
    }
    if dynamic {
        return Ok(Some((
            Map::FunctionParameters {
                function: map,
                parameters: operand_parameters,
            },
            child,
        )));
    }
    Ok(Some((Map::Function(map), child)))
}

pub(super) fn series_label<'a>(
    series: &'a impl Series,
    name: &[u8],
    control: &Control,
    account: &QueryAccounting,
) -> Result<Option<&'a [u8]>, Interrupted> {
    for i in 0..series.label_count() {
        control.check()?;
        account.work(1);
        let label = series.label(i);
        match label.name.cmp(name) {
            std::cmp::Ordering::Less => {}
            std::cmp::Ordering::Equal => return Ok(Some(label.value)),
            std::cmp::Ordering::Greater => break,
        }
    }
    Ok(None)
}

pub(super) fn check_histogram_roster<Q: QueryProvider>(
    maps: &[Map],
    catalog: &Catalog<'_, Q>,
    selector: NodeId,
    control: &Control,
    account: &QueryAccounting,
) -> Result<(), ExecutionError> {
    if maps.iter().any(|map| matches!(map, Map::Histogram { .. })) {
        catalog.with_roster(selector, |roster| {
            for member in roster {
                if series_label(&member.value, b"le", control, account)?.is_some() {
                    return Err(classic_buckets().into());
                }
            }
            Ok(())
        })
    } else {
        Ok(())
    }
}

pub(super) fn classic_buckets() -> EvaluationError {
    EvaluationError::Unsupported("streaming histogram functions need classic bucket grouping")
}

impl Map {
    pub(super) fn sourced(self) -> bool {
        let parameters = match &self {
            Self::Scalar { parameter, .. } => std::slice::from_ref(parameter),
            Self::Histogram { parameters, .. } | Self::FunctionParameters { parameters, .. } => {
                parameters
            }
            _ => return false,
        };
        parameters
            .iter()
            .any(|operand| matches!(operand, ScalarParameter::Vector(_)))
    }

    pub(super) fn dynamic(self) -> bool {
        match self {
            Self::FunctionParameters { .. } => true,
            Self::Histogram { parameters, .. } => parameters
                .iter()
                .any(|parameter| !matches!(parameter, ScalarParameter::Literal(_))),
            Self::Scalar { parameter, .. } => !matches!(parameter, ScalarParameter::Literal(_)),
            _ => false,
        }
    }

    /// Whether Go rewrites the rows of the input matrix in place. It collects the rows of every
    /// other map again, step by step.
    pub(super) fn keeps_matrix(self) -> bool {
        matches!(self, Self::Negate | Self::Labels(_))
    }

    pub(super) fn needs_tick_diagnostics(self) -> bool {
        // A left-hand scalar trim can reject both floats and histograms with different messages.
        matches!(
            self,
            Self::Scalar {
                operator: TokenKind::TRIM_LOWER | TokenKind::TRIM_UPPER,
                scalar_left: true,
                ..
            }
        )
    }

    fn scalar_argument(
        query: &CompiledQuery,
        prepared: &Prepared<'_>,
        node: NodeId,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Option<(Self, NodeId)>, ExecutionError> {
        let arena = &query.expression.arena;
        let Expr::Binary {
            operator,
            left,
            right,
            matching: None,
            return_bool,
        } = arena[node].expression
        else {
            return Ok(None);
        };
        let left = arena.unparenthesized(left, control, account)?;
        let right = arena.unparenthesized(right, control, account)?;
        let (scalar, vector, scalar_left) = match (arena[left].value_type, arena[right].value_type)
        {
            (ValueType::Scalar, ValueType::Vector) => (left, right, true),
            (ValueType::Vector, ValueType::Scalar) => (right, left, false),
            _ => return Ok(None),
        };
        let Some(parameter) = scalar_parameter(query, prepared, scalar, control, account)? else {
            return Ok(None);
        };
        Ok(Some((
            Self::Scalar {
                node,
                operator,
                parameter,
                scalar_left,
                return_bool,
            },
            vector,
        )))
    }

    pub(super) fn projects(self, input: LabelProjection) -> LabelProjection {
        match self {
            Self::Labels(_) => input, // The member's label operation supplies its actual identity.
            Self::Scalar {
                operator,
                return_bool: false,
                ..
            } if !crate::functions::binary::value::changes_metadata(operator) => input,
            Self::Function(function)
                if input != LabelProjection::DropReserved && !function.drops_metadata() =>
            {
                LabelProjection::DropName
            }
            Self::FunctionParameters { function, .. }
                if input != LabelProjection::DropReserved && !function.drops_metadata() =>
            {
                LabelProjection::DropName
            }
            _ => LabelProjection::DropReserved,
        }
    }

    fn apply<'a, 'n>(
        self,
        value: SelectorValue<'a>,
        time_ms: i64,
        start_time_ms: i64,
        (depth, request_time_ms, ordinal): (usize, i64, usize),
        name: &impl Fn(NodeId) -> Result<Bytes<'n>, ExecutionError>,
        effects: &mut MapEffects,
        resolve: &mut dyn FnMut(NodeId, i64) -> Result<Option<f64>, ExecutionError>,
    ) -> Result<Option<SelectorValue<'a>>, ExecutionError> {
        let (control, account) = (effects.control, effects.account);
        match self {
            Self::Labels(_) => {
                unreachable!("label operations are resolved on the member's identity")
            }
            Self::Histogram {
                operation,
                parameters,
                parameter,
                vector,
            } => {
                let operation =
                    match operation {
                        Distribution::Quantile(_) => Distribution::Quantile(
                            effects.scalar_resolving(parameters[0], request_time_ms, resolve)?,
                        ),
                        Distribution::Fraction(_, _) => Distribution::Fraction(
                            effects.scalar_resolving(parameters[0], request_time_ms, resolve)?,
                            effects.scalar_resolving(parameters[1], request_time_ms, resolve)?,
                        ),
                    };
                if effects.external_scalars
                    && let Distribution::Quantile(q) = operation
                {
                    effects.graph_quantile_note(depth, parameter, q)?;
                }
                let converted;
                let histogram = match value.as_ref() {
                    SampleValueRef::Float(_) => {
                        effects.histogram_note(
                            depth,
                            ordinal,
                            vector,
                            AnnotationKind::BadBucketLabel,
                            name,
                        )?;
                        return Ok(None);
                    }
                    SampleValueRef::FloatHistogram(histogram) => histogram,
                    sample @ SampleValueRef::IntegerHistogram(_) => {
                        converted = OwnedValue::from_sample_checked(
                            sample,
                            control,
                            account,
                            MemoryKind::Workspace,
                        )?;
                        let OwnedValue::Histogram(histogram) = &converted else {
                            unreachable!("converted histogram")
                        };
                        histogram.as_ref()
                    }
                };
                let result = operation.native(histogram, control, account)?;
                if let Some(info) = result.info {
                    effects.histogram_note(depth, ordinal, vector, info.annotation(), name)?;
                }
                Ok(Some(SelectorValue::float(result.value, account)))
            }
            Self::Scalar {
                node,
                operator,
                parameter,
                scalar_left,
                return_bool,
            } => {
                let scalar = effects.scalar_resolving(parameter, request_time_ms, resolve)?;
                let pair = crate::functions::binary::value::evaluate_scalar(
                    operator,
                    scalar,
                    scalar_left,
                    return_bool,
                    value.into_owned(control, account)?,
                    control,
                    account,
                )?;
                if let Some(diagnostic) = pair.diagnostic {
                    // The last incompatible vector element wins at this binary node.
                    let slot = effects.notes_at(depth)?;
                    if let Some(MapNotes::SingletonTrim(_, kinds)) = slot {
                        let Diagnostic::Annotation(
                            kind @ AnnotationKind::IncompatibleBinaryTypes {
                                right_histogram, ..
                            },
                        ) = diagnostic
                        else {
                            unreachable!("scalar-left trim rejects both operand kinds")
                        };
                        kinds[usize::from(right_histogram)] = Some(kind);
                    } else {
                        *slot = Some(MapNotes::Scalar(node, diagnostic));
                    }
                }
                Ok(pair
                    .value
                    .map(|v| SelectorValue::Owned(ValueParts::new(v, account))))
            }
            Self::Negate => value.negate(control, account).map(Some),
            Self::FunctionParameters {
                mut function,
                parameters,
            } => {
                let PointwiseFunction::Float(_, values) = &mut function else {
                    unreachable!("only float functions have dynamic parameters")
                };
                for (slot, parameter) in values.iter_mut().zip(parameters) {
                    if !matches!(parameter, ScalarParameter::Literal(_)) {
                        *slot = effects.scalar_resolving(parameter, request_time_ms, resolve)?;
                    }
                }
                let argument = SampleRef {
                    time_ms,
                    start_time_ms,
                    value: value.as_ref(),
                };
                Ok(function
                    .apply(argument, account, control)?
                    .map(|number| SelectorValue::float(number, account)))
            }
            Self::Function(function) => {
                let time_ms = match function {
                    // rangeEval gives every input sample the evaluation time (engine.go 4916, 4922).
                    PointwiseFunction::Timestamp { source: false } => request_time_ms,
                    _ => time_ms,
                };
                let argument = SampleRef {
                    time_ms,
                    start_time_ms,
                    value: value.as_ref(),
                };
                Ok(function
                    .apply(argument, account, control)?
                    .map(|number| SelectorValue::float(number, account)))
            }
        }
    }
}

impl SelectorValue<'_> {
    pub(super) fn into_owned(
        self,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<OwnedValue, ExecutionError> {
        Ok(match self {
            Self::Borrowed(value) => {
                OwnedValue::from_sample_checked(value, control, account, MemoryKind::Workspace)?
            }
            Self::Owned(parts) => parts.value,
        })
    }

    fn negate(self, control: &Control, account: &QueryAccounting) -> Result<Self, ExecutionError> {
        if let SampleValueRef::Float(value) = self.as_ref() {
            return Ok(Self::float(
                crate::support::numerical::source_neg(value),
                account,
            ));
        }
        let value = match self {
            Self::Borrowed(value) => {
                OwnedValue::from_sample_checked(value, control, account, MemoryKind::Workspace)?
            }
            Self::Owned(value) => value.value,
        };
        let OwnedValue::Histogram(mut value) = value else {
            unreachable!("typed histogram negation");
        };
        value.normalize_copy_fields();
        value
            .mul_checked(-1.0, control, account)
            .map_err(EvaluationError::from)?;
        Ok(Self::Owned(ValueParts::new(
            OwnedValue::Histogram(value),
            account,
        )))
    }

    fn float(value: f64, account: &QueryAccounting) -> Self {
        Self::Owned(ValueParts::new(OwnedValue::Float(value), account))
    }
}

impl MapEffects<'_> {
    /// The value and the number of maps, in application order, that produced one.
    pub(super) fn apply_reaching<'a, 'n>(
        &mut self,
        sample: SelectorPoint<'a>,
        time_ms: i64,
        ordinal: usize,
        name: impl Fn(NodeId) -> Result<Bytes<'n>, ExecutionError>,
    ) -> Result<(Option<SelectorValue<'a>>, usize), ExecutionError> {
        self.apply_with(sample, time_ms, ordinal, name, &mut |_, _| Ok(None))
    }

    pub(super) fn apply_resolving<'a, 'n>(
        &mut self,
        sample: SelectorPoint<'a>,
        time_ms: i64,
        ordinal: usize,
        name: impl Fn(NodeId) -> Result<Bytes<'n>, ExecutionError>,
        resolve: &mut dyn FnMut(NodeId, i64) -> Result<Option<f64>, ExecutionError>,
    ) -> Result<Option<SelectorValue<'a>>, ExecutionError> {
        Ok(self.apply_with(sample, time_ms, ordinal, name, resolve)?.0)
    }

    fn apply_with<'a, 'n>(
        &mut self,
        sample: SelectorPoint<'a>,
        time_ms: i64,
        ordinal: usize,
        name: impl Fn(NodeId) -> Result<Bytes<'n>, ExecutionError>,
        resolve: &mut dyn FnMut(NodeId, i64) -> Result<Option<f64>, ExecutionError>,
    ) -> Result<(Option<SelectorValue<'a>>, usize), ExecutionError> {
        let (control, account) = (self.control, self.account);
        let mut source_ms = sample.time_ms;
        let mut start_time_ms = sample.start_time_ms;
        let mut value = sample.value;
        for (depth, map) in self.maps.iter().rev().enumerate() {
            if matches!(map, Map::Labels(_)) {
                continue;
            }
            control.check()?;
            account.work(1);
            // Each map's input is evaluated before the map. Errors within it follow tick and roster order.
            let order = (depth, time_ms, ordinal);
            if self
                .failure
                .as_ref()
                .is_some_and(|earlier| earlier.order <= order)
            {
                return Ok((None, depth));
            }
            value = match map.apply(
                value,
                source_ms,
                start_time_ms,
                (depth, time_ms, ordinal),
                &name,
                self,
                resolve,
            ) {
                Ok(Some(value)) => value,
                Ok(None) => return Ok((None, depth)),
                Err(
                    error @ ExecutionError::Evaluation(
                        EvaluationError::Runtime(_)
                        | EvaluationError::WrappedRuntime(_)
                        | EvaluationError::Storage(StorageError::Runtime { .. }),
                    ),
                ) => {
                    self.failure = Some(MapFailure { order, error });
                    return Ok((None, depth));
                }
                Err(error) => return Err(error),
            };
            source_ms = time_ms;
            start_time_ms = 0;
        }
        Ok((Some(value), self.maps.len()))
    }
}
