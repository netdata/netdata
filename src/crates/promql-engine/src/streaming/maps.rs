// SPDX-License-Identifier: GPL-3.0-or-later
//! Evaluate pointwise consumers in expression order on a completed series value.
use super::*;
use crate::{
    pointwise::PointwiseFunction,
    result::OwnedValue,
    statistics::ValueParts,
    streaming::selector::{SelectorPoint, SelectorValue},
};

struct MapFailure {
    order: (usize, i64, usize),
    error: ExecutionError,
}

#[derive(Default)]
pub(super) struct MapEffects {
    failure: Option<MapFailure>,
    // At each tick a vector-scalar operation reports its last incompatible pair.
    binary_note: Option<(NodeId, crate::binary_value::Diagnostic)>,
}

impl MapEffects {
    pub(super) fn finish(
        self,
        query: &CompiledQuery,
        notes: &mut AnnotationBuilder,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        if let Some(failure) = self.failure {
            return Err(failure.error);
        }
        if let Some((node, crate::binary_value::Diagnostic::Annotation(kind))) = self.binary_note {
            notes.add(
                kind,
                b"",
                query.expression.arena[node].span,
                &query.expression.source,
                control,
                account,
            )?;
        }
        Ok(())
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
    Scalar {
        node: NodeId,
        operator: TokenKind,
        literal: f64,
        scalar_left: bool,
        return_bool: bool,
    },
}

pub(super) fn pointwise_call(
    query: &CompiledQuery,
    prepared: &Prepared<'_>,
    node: NodeId,
    control: &Control,
    account: &QueryAccounting,
) -> Result<Option<(PointwiseFunction, NodeId)>, Interrupted> {
    let expression = &query.expression;
    let Expr::Call {
        function: Some(function),
        arguments,
    } = &expression.arena[node].expression
    else {
        return Ok(None);
    };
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
                let Expr::Number { value, .. } = expression.arena[id].expression else {
                    return Ok(None);
                };
                *slot = value;
            }
        }
        _ => {}
    }
    Ok(Some((map, child)))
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

    pub(super) fn scalar_argument(
        query: &CompiledQuery,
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
        let Expr::Number {
            value: literal,
            duration: false,
        } = arena[scalar].expression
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

    fn apply<'a>(
        self,
        value: SelectorValue<'a>,
        time_ms: i64,
        start_time_ms: i64,
        effects: &mut MapEffects,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Option<SelectorValue<'a>>, ExecutionError> {
        match self {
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
                    effects.binary_note = Some((node, diagnostic));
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

pub(super) fn apply_maps<'a>(
    maps: &[Map],
    sample: SelectorPoint<'a>,
    time_ms: i64,
    ordinal: usize,
    effects: &mut MapEffects,
    control: &Control,
    account: &QueryAccounting,
) -> Result<Option<SelectorValue<'a>>, ExecutionError> {
    let mut source_ms = sample.time_ms;
    let mut start_time_ms = sample.start_time_ms;
    let mut value = sample.value;
    for (depth, map) in maps.iter().rev().enumerate() {
        control.check()?;
        account.work(1);
        // Each map's input is evaluated before the map. Errors within it follow tick and roster order.
        let order = (depth, time_ms, ordinal);
        if effects
            .failure
            .as_ref()
            .is_some_and(|earlier| earlier.order <= order)
        {
            return Ok(None);
        }
        value = match map.apply(value, source_ms, start_time_ms, effects, control, account) {
            Ok(Some(value)) => value,
            Ok(None) => return Ok(None),
            Err(
                error @ ExecutionError::Evaluation(
                    EvaluationError::Runtime(_)
                    | EvaluationError::WrappedRuntime(_)
                    | EvaluationError::Storage(StorageError::Runtime { .. }),
                ),
            ) => {
                effects.failure = Some(MapFailure { order, error });
                return Ok(None);
            }
            Err(error) => return Err(error),
        };
        source_ms = time_ms;
        start_time_ms = 0;
    }
    Ok(Some(value))
}
