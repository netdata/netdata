// SPDX-License-Identifier: GPL-3.0-or-later
//! Evaluate pointwise consumers in expression order on a completed series value.
use super::*;
use crate::{
    binary_value::Diagnostic,
    histogram_functions::Distribution,
    pointwise::PointwiseFunction,
    result::OwnedValue,
    statistics::ValueParts,
    streaming::selector::{SelectorPoint, SelectorValue},
};

struct MapFailure {
    order: (usize, i64, usize),
    error: ExecutionError,
}

enum MapNotes {
    Scalar(NodeId, Diagnostic),
    Histogram(AnnotationBuilder),
}

pub(super) struct MapEffects<'a> {
    maps: &'a [Map],
    query: &'a CompiledQuery,
    control: &'a Control,
    account: &'a QueryAccounting,
    failure: Option<MapFailure>,
    // Allocate on the first diagnostic. At completion each child merges before its parent.
    by_depth: AccountedVec<Option<MapNotes>>,
}

impl<'a> MapEffects<'a> {
    pub(super) fn new(
        maps: &'a [Map],
        query: &'a CompiledQuery,
        control: &'a Control,
        account: &'a QueryAccounting,
    ) -> Self {
        Self {
            maps,
            query,
            control,
            account,
            failure: None,
            by_depth: AccountedVec::new(account, MemoryKind::Workspace),
        }
    }

    pub(super) fn finish(self, notes: &mut AnnotationBuilder) -> Result<(), ExecutionError> {
        if let Some(failure) = self.failure {
            return Err(failure.error);
        }
        let (query, control, account) = (self.query, self.control, self.account);
        let mut children = self.by_depth.into_iter();
        for map in self.maps.iter().rev() {
            control.check()?;
            if let Map::Histogram {
                operation: Distribution::Quantile(q),
                parameter,
                ..
            } = *map
                && !(0.0..=1.0).contains(&q)
            {
                notes.add_invalid_quantile(
                    q,
                    query.expression.arena[parameter].span,
                    &query.expression.source,
                    control,
                    account,
                )?;
            }
            match children.next().flatten() {
                Some(MapNotes::Scalar(node, Diagnostic::Annotation(kind))) => {
                    notes.add(
                        kind,
                        b"",
                        query.expression.arena[node].span,
                        &query.expression.source,
                        control,
                        account,
                    )?;
                }
                Some(MapNotes::Histogram(child)) => {
                    notes.merge(child, &query.expression.source, Some(control), account)?;
                }
                Some(MapNotes::Scalar(_, Diagnostic::Silent)) | None => {}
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
        vector: NodeId,
        kind: AnnotationKind,
        name: &impl Fn() -> Result<&'n [u8], Interrupted>,
    ) -> Result<(), Interrupted> {
        let (query, control, account) = (self.query, self.control, self.account);
        let metric = if query.options.delayed_name_removal {
            name()?
        } else {
            b""
        };
        let expression = &query.expression;
        let span = expression.arena[vector].span;
        let MapNotes::Histogram(notes) = self
            .notes_at(depth)?
            .get_or_insert_with(|| MapNotes::Histogram(AnnotationBuilder::new(account)))
        else {
            unreachable!("one map per expression depth")
        };
        if kind == AnnotationKind::BadBucketLabel {
            notes.add_bad_bucket(metric, b"", span, &expression.source, control, account)
        } else {
            notes.add(kind, metric, span, &expression.source, control, account)
        }
    }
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
    Function(PointwiseFunction),
    Histogram {
        operation: Distribution,
        parameter: NodeId,
        vector: NodeId,
    },
    Scalar {
        node: NodeId,
        operator: TokenKind,
        literal: f64,
        scalar_left: bool,
        return_bool: bool,
    },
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
        Expr::Call { .. } => pointwise_call(query, prepared, node, control, account)?,
        _ => None,
    };
    Ok(binding.map(|(map, child)| {
        maps.push(map);
        child
    }))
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
        let Some(first) =
            streaming_scalar::parameter(query, prepared, parameter, control, account)?
        else {
            return Ok(None);
        };
        let operation = if function.name == "histogram_quantile" {
            Distribution::Quantile(first)
        } else {
            let Some(last) = streaming_scalar::parameter(
                query,
                prepared,
                child(parameters[1])?,
                control,
                account,
            )?
            else {
                return Ok(None);
            };
            Distribution::Fraction(first, last)
        };
        return Ok(Some((
            Map::Histogram {
                operation,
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
    match &mut map {
        PointwiseFunction::StartTimestamp { propagate } => {
            *propagate = query.options.start_timestamps
                && matches!(expression.arena[child].expression, Expr::Selector(_));
        }
        PointwiseFunction::Float(_, values) => {
            if parameters.len() > values.len() {
                return Ok(None);
            }
            for (&parameter, slot) in parameters.iter().zip(values) {
                let id = prepared
                    .preprocessing
                    .child(expression, node, parameter, control, account)?;
                let Some(value) =
                    streaming_scalar::parameter(query, prepared, id, control, account)?
                else {
                    return Ok(None);
                };
                *slot = value;
            }
        }
        _ => {}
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
                    return Err(EvaluationError::Unsupported(
                        "streaming histogram functions need classic bucket grouping",
                    )
                    .into());
                }
            }
            Ok(())
        })
    } else {
        Ok(())
    }
}

impl Map {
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
        let Some(literal) = streaming_scalar::parameter(query, prepared, scalar, control, account)?
        else {
            return Ok(None);
        };
        Ok(Some((
            Self::Scalar {
                node,
                operator,
                literal,
                scalar_left,
                return_bool,
            },
            vector,
        )))
    }

    pub(super) fn projects(self, input: LabelProjection) -> LabelProjection {
        match self {
            Self::Scalar {
                operator,
                return_bool: false,
                ..
            } if !crate::binary_value::changes_metadata(operator) => input,
            Self::Function(function)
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
        depth: usize,
        name: &impl Fn() -> Result<&'n [u8], Interrupted>,
        effects: &mut MapEffects,
    ) -> Result<Option<SelectorValue<'a>>, ExecutionError> {
        let (control, account) = (effects.control, effects.account);
        match self {
            Self::Histogram {
                operation, vector, ..
            } => {
                let converted;
                let histogram = match value.as_ref() {
                    SampleValueRef::Float(_) => {
                        effects.histogram_note(
                            depth,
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
                    effects.histogram_note(depth, vector, info.annotation(), name)?;
                }
                Ok(Some(SelectorValue::float(result.value, account)))
            }
            Self::Scalar {
                node,
                operator,
                literal,
                scalar_left,
                return_bool,
            } => {
                let pair = crate::binary_value::evaluate_scalar(
                    operator,
                    literal,
                    scalar_left,
                    return_bool,
                    value.into_owned(control, account)?,
                    control,
                    account,
                )?;
                if let Some(diagnostic) = pair.diagnostic {
                    // The last incompatible vector element wins at this binary node.
                    *effects.notes_at(depth)? = Some(MapNotes::Scalar(node, diagnostic));
                }
                Ok(pair
                    .value
                    .map(|v| SelectorValue::Owned(ValueParts::new(v, account))))
            }
            Self::Negate => value.negate(control, account).map(Some),
            Self::Function(function) => {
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
            return Ok(Self::float(crate::numerical::source_neg(value), account));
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
    pub(super) fn apply<'a, 'n>(
        &mut self,
        sample: SelectorPoint<'a>,
        time_ms: i64,
        ordinal: usize,
        name: impl Fn() -> Result<&'n [u8], Interrupted>,
    ) -> Result<Option<SelectorValue<'a>>, ExecutionError> {
        let (control, account) = (self.control, self.account);
        let mut source_ms = sample.time_ms;
        let mut start_time_ms = sample.start_time_ms;
        let mut value = sample.value;
        for (depth, map) in self.maps.iter().rev().enumerate() {
            control.check()?;
            account.work(1);
            // Each map's input is evaluated before the map. Errors within it follow tick and roster order.
            let order = (depth, time_ms, ordinal);
            if self
                .failure
                .as_ref()
                .is_some_and(|earlier| earlier.order <= order)
            {
                return Ok(None);
            }
            value = match map.apply(value, source_ms, start_time_ms, depth, &name, self) {
                Ok(Some(value)) => value,
                Ok(None) => return Ok(None),
                Err(
                    error @ ExecutionError::Evaluation(
                        EvaluationError::Runtime(_)
                        | EvaluationError::WrappedRuntime(_)
                        | EvaluationError::Storage(StorageError::Runtime { .. }),
                    ),
                ) => {
                    self.failure = Some(MapFailure { order, error });
                    return Ok(None);
                }
                Err(error) => return Err(error),
            };
            source_ms = time_ms;
            start_time_ms = 0;
        }
        Ok(Some(value))
    }
}
