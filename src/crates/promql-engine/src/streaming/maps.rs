// SPDX-License-Identifier: GPL-3.0-or-later
//! Evaluate pointwise consumers in expression order on a completed series value.
use super::*;
use crate::{
    pointwise::PointwiseFunction,
    result::OwnedValue,
    statistics::ValueParts,
    streaming::selector::{SelectorPoint, SelectorValue},
};

pub(super) struct MapFailure {
    order: (usize, i64, usize),
    pub(super) error: ExecutionError,
}

pub(super) fn map_labels(maps: &[Map], input: LabelProjection, delayed: bool) -> LabelProjection {
    if delayed && !maps.is_empty() {
        return LabelProjection::DropReserved;
    }
    maps.iter()
        .rev()
        .fold(input, |labels, map| map.projects(labels))
}

#[derive(Clone, Copy)]
pub(super) enum Map {
    Negate,
    Function(PointwiseFunction),
}

impl Map {
    pub(super) fn projects(self, input: LabelProjection) -> LabelProjection {
        match self {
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
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Option<SelectorValue<'a>>, ExecutionError> {
        match self {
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
    failure: &mut Option<MapFailure>,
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
        if failure
            .as_ref()
            .is_some_and(|earlier| earlier.order <= order)
        {
            return Ok(None);
        }
        value = match map.apply(value, source_ms, start_time_ms, control, account) {
            Ok(Some(value)) => value,
            Ok(None) => return Ok(None),
            Err(
                error @ ExecutionError::Evaluation(
                    EvaluationError::Runtime(_)
                    | EvaluationError::WrappedRuntime(_)
                    | EvaluationError::Storage(StorageError::Runtime { .. }),
                ),
            ) => {
                *failure = Some(MapFailure { order, error });
                return Ok(None);
            }
            Err(error) => return Err(error),
        };
        source_ms = time_ms;
        start_time_ms = 0;
    }
    Ok(Some(value))
}
