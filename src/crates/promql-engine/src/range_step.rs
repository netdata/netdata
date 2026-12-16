// SPDX-License-Identifier: GPL-3.0-or-later
//! One evaluation window, independent of the source of its samples.
use crate::{
    accounting::QueryAccounting,
    annotations::AnnotationKind,
    evaluator::EvaluationError,
    histogram_work::HistogramWork,
    mad,
    range_numeric::{NumericRangeFunction, NumericRangeOutput, NumericStep},
    range_rates,
    range_reduce::{FoldError, FoldKind, FoldResult, FoldStep, RangeFunction},
    result::OwnedValue,
    storage::Control,
    temporal_quantile,
    value::SampleRef,
};

#[derive(Default)]
pub(crate) struct Output {
    pub(crate) float_samples: Option<crate::statistics::OwnedSamples>,
    pub(crate) value: Option<OwnedValue>,
    pub(crate) invalid_quantile: bool,
    pub(crate) annotations: [Option<AnnotationKind>; 6],
    pub(crate) nonempty: bool,
}
impl Output {
    pub(crate) fn check_counter_name(&mut self, function: RangeFunction, metric: &[u8]) {
        if let RangeFunction::Rate(kind) = function
            && kind.checks_counter_name()
            && matches!(self.value, Some(OwnedValue::Float(_)))
            && crate::range_rates::possible_non_counter_name(metric)
        {
            *self
                .annotations
                .iter_mut()
                .find(|note| note.is_none())
                .expect("float rate notes") = Some(AnnotationKind::PossibleNonCounter);
        }
    }
}
impl From<range_rates::RateOutput> for Output {
    fn from(result: range_rates::RateOutput) -> Self {
        Self {
            float_samples: result.float_samples,
            value: result.value,
            annotations: result.annotations,
            nonempty: result.nonempty,
            ..Self::default()
        }
    }
}

impl From<FoldResult> for Output {
    fn from(result: FoldResult) -> Self {
        let mut output = Self {
            float_samples: result.float_samples,
            value: result.value,
            nonempty: result.nonempty,
            ..Self::default()
        };
        output.annotations[..2].copy_from_slice(&result.annotations);
        output
    }
}

impl From<NumericRangeOutput> for Output {
    fn from(result: NumericRangeOutput) -> Self {
        Self {
            float_samples: result.float_samples,
            value: result.value.map(OwnedValue::Float),
            invalid_quantile: result.invalid_quantile,
            annotations: [result.annotation, None, None, None, None, None],
            nonempty: result.nonempty,
        }
    }
}

pub(crate) enum Pass {
    Replay,
    Complete(Output),
    Backing(temporal_quantile::Backing),
}
pub(crate) enum Kernel {
    Fold(FoldStep),
    Rate(range_rates::Step),
    Numeric(Option<NumericStep>),
    Mad(mad::Step),
    Quantile(temporal_quantile::Step),
}
impl Kernel {
    pub(crate) fn new(
        function: RangeFunction,
        parameters: [f64; 2],
        time_ms: i64,
        input: crate::range_float::RateInput,
        account: &QueryAccounting,
    ) -> Self {
        match function {
            RangeFunction::Fold(kind) => {
                Self::Fold(FoldStep::new(kind, input.window.start_timestamps))
            }
            RangeFunction::Rate(kind) => Self::Rate(range_rates::Step::new(input, kind)),
            RangeFunction::Numeric(kind) => Self::numeric(kind, parameters, time_ms, account),
        }
    }

    pub(crate) fn numeric(
        function: NumericRangeFunction,
        parameters: [f64; 2],
        time_ms: i64,
        account: &QueryAccounting,
    ) -> Self {
        match function {
            NumericRangeFunction::Mad => Self::Mad(mad::Step::default()),
            NumericRangeFunction::Quantile => {
                Self::Quantile(temporal_quantile::Step::new(parameters[0], account))
            }
            kind => Self::Numeric(Some(NumericStep::new(kind, parameters, time_ms, account))),
        }
    }

    pub(crate) fn numeric_current(
        function: NumericRangeFunction,
        parameters: [f64; 2],
        time_ms: i64,
        account: &QueryAccounting,
    ) -> Self {
        if function == NumericRangeFunction::Mad {
            Self::Mad(mad::Step::new_current())
        } else {
            Self::numeric(function, parameters, time_ms, account)
        }
    }

    pub(crate) fn backed_pass(&mut self, value: f64, account: &QueryAccounting) -> Pass {
        match self {
            Self::Quantile(step) => Pass::Complete(step.backed_output(value, account).into()),
            Self::Mad(step) => match step.backed_output(value, account) {
                crate::temporal_quantile::Pass::Replay => Pass::Replay,
                crate::temporal_quantile::Pass::Complete(output) => Pass::Complete(output.into()),
                crate::temporal_quantile::Pass::Backing(_) => {
                    unreachable!("MAD backing completes one median pass")
                }
            },
            _ => unreachable!("backed numeric continuation"),
        }
    }

    pub(crate) fn backed_output(&self, value: f64, account: &QueryAccounting) -> Output {
        let Self::Quantile(step) = self else {
            unreachable!("backed quantile continuation")
        };
        step.backed_output(value, account).into()
    }
    pub(crate) fn receive(
        &mut self,
        sample: SampleRef<'_>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        self.receive_with(&sample, HistogramWork::new(control, account))
    }

    pub(crate) fn receive_with(
        &mut self,
        sample: &SampleRef<'_>,
        work: HistogramWork<'_>,
    ) -> Result<(), EvaluationError> {
        match self {
            Self::Fold(step) => step.receive_with(*sample, work).map_err(fold_error),
            Self::Rate(step) => step.receive_with(sample, work).map_err(Into::into),
            Self::Numeric(step) => step
                .as_mut()
                .expect("numeric pass")
                .receive_with(*sample, work)
                .map_err(Into::into),
            Self::Mad(step) => step.receive_with(*sample, work).map_err(Into::into),
            Self::Quantile(step) => step.receive_with(*sample, work).map_err(Into::into),
        }
    }

    pub(crate) fn finish_pass(
        &mut self,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Pass, EvaluationError> {
        let mut output = Output::default();
        match self {
            Self::Fold(step) => {
                let Some(result) = step.finish_pass(control, account).map_err(fold_error)? else {
                    return Ok(Pass::Replay);
                };
                output = result.into();
            }
            Self::Rate(step) => {
                let Some(result) = step.finish_pass(control, account)? else {
                    return Ok(Pass::Replay);
                };
                output = result.into();
            }
            Self::Numeric(step) => {
                let result = step
                    .take()
                    .expect("numeric pass")
                    .finish(account)
                    .map_err(|error| crate::evaluator::numeric_range_error(error, account))?;
                output = result.into();
            }
            Self::Mad(step) => {
                let result = match step.finish_pass(control, account)? {
                    crate::temporal_quantile::Pass::Replay => return Ok(Pass::Replay),
                    crate::temporal_quantile::Pass::Backing(backing) => {
                        return Ok(Pass::Backing(backing));
                    }
                    crate::temporal_quantile::Pass::Complete(result) => result,
                };
                output = result.into();
            }
            Self::Quantile(step) => {
                let result = match step.finish_pass(control, account)? {
                    temporal_quantile::Pass::Replay => return Ok(Pass::Replay),
                    temporal_quantile::Pass::Backing(backing) => return Ok(Pass::Backing(backing)),
                    temporal_quantile::Pass::Complete(result) => result,
                };
                output = result.into();
            }
        }
        Ok(Pass::Complete(output))
    }
}

pub(crate) fn fold_error(error: FoldError) -> EvaluationError {
    match error {
        FoldError::Interrupted(error) => error.into(),
        FoldError::Storage(error) => error.into(),
        FoldError::NonAdvancingMerge { kind, .. } => EvaluationError::Invalid(match kind {
            FoldKind::Changes => {
                "changes() cannot advance past equal float and histogram timestamps"
            }
            FoldKind::Resets => "resets() cannot advance past equal float and histogram timestamps",
            _ => unreachable!("typed nonadvancing merge"),
        }),
    }
}
