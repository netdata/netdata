// SPDX-License-Identifier: GPL-3.0-or-later
// Evaluation mechanics derive from pinned Prometheus promql/engine.go; see NOTICE.
pub(crate) use crate::pointwise::PointwiseFunction;
use crate::{
    accounting::{AccountedVec, QueryAccounting},
    frontend::{
        ast::{Expr, NodeId, ParsedExpression, ValueType},
        token::TokenKind,
    },
    query_preparation::Prepared,
    range_numeric::NumericRangeError,
    result::{OwnedLabels, OwnedValue},
    sample_labels::SampleLabels,
    storage::{Control, Interrupted, StorageError},
};

pub(crate) fn supports_selector_clock(
    selector: NodeId,
    modifiers: &crate::frontend::ast::SelectorModifiers,
    prepared: &Prepared,
    timestamp_selector: bool,
    lookback_ms: i64,
    grid: crate::query_scopes::Grid,
) -> bool {
    if !grid.forward_without_wrap()
        || grid
            .end_ms
            .checked_sub(grid.start_ms)
            .is_none_or(|width| width < 0)
    {
        return false;
    }
    if let Some(reference) = prepared.timestamp(selector, modifiers) {
        let Some(offset) = grid
            .start_ms
            .checked_sub(reference)
            .and_then(|delta| delta.checked_mul(1_000_000))
            .and_then(|delta| {
                delta.checked_add(prepared.offset(selector, modifiers.original_offset))
            })
        else {
            return false;
        };
        if !timestamp_selector
            && offset != prepared.adjusted_offset(selector, modifiers, grid.start_ms)
        {
            return false;
        }
        if timestamp_selector
            && grid
                .end_ms
                .checked_sub(reference)
                .and_then(|delta| delta.checked_mul(1_000_000))
                .is_none()
        {
            return false;
        }
    }
    let offset = prepared.adjusted_offset(selector, modifiers, grid.start_ms) / 1_000_000;
    for time in [grid.start_ms, grid.end_ms] {
        let lookup = if timestamp_selector
            && let Some(reference) = prepared.timestamp(selector, modifiers)
        {
            reference
        } else {
            let Some(lookup) = time.checked_sub(offset) else {
                return false;
            };
            lookup
        };
        if lookup.checked_sub(lookback_ms).is_none() {
            return false;
        }
    }
    true
}

pub(crate) fn matrix_argument(
    expression: &ParsedExpression,
    prepared: &Prepared,
    node: NodeId,
    control: &Control,
    account: &QueryAccounting,
) -> Result<Option<(usize, NodeId)>, Interrupted> {
    let Expr::Call {
        function: Some(function),
        arguments,
    } = &expression.arena[node].expression
    else {
        return Ok(None);
    };
    let Some(position) = function
        .arguments
        .iter()
        .position(|kind| *kind == ValueType::Matrix)
    else {
        return Ok(None);
    };
    Ok(Some((
        position,
        prepared
            .preprocessing
            .child(expression, node, arguments[position], control, account)?,
    )))
}

pub(crate) struct MatrixModifierError {
    modifier: &'static str,
    allowed: &'static str,
    function: &'static str,
}

impl MatrixModifierError {
    pub(crate) fn evaluation_error(
        &self,
        control: &Control,
        account: &QueryAccounting,
    ) -> EvaluationError {
        crate::binary_labels::formatted(
            format_args!(
                "{} modifier can only be used with: {} - not with {}",
                self.modifier, self.allowed, self.function
            ),
            control,
            account,
        )
        .map_or_else(EvaluationError::from, EvaluationError::Runtime)
    }
}

pub(crate) fn matrix_modifier_error(
    expression: &ParsedExpression,
    prepared: &Prepared,
    node: NodeId,
    control: &Control,
    account: &QueryAccounting,
) -> Result<Option<MatrixModifierError>, Interrupted> {
    let Some((_, argument)) = matrix_argument(expression, prepared, node, control, account)? else {
        return Ok(None);
    };
    let Expr::Matrix { selector, .. } = expression.arena[argument].expression else {
        return Ok(None);
    };
    let Expr::Selector(selector) = &expression.arena[selector].expression else {
        unreachable!("typed matrix selector")
    };
    let Expr::Call {
        function: Some(function),
        ..
    } = &expression.arena[node].expression
    else {
        unreachable!("typed matrix call")
    };
    let (modifier, allowed, safe) = if selector.anchored {
        (
            "anchored",
            "changes, delta, increase, rate, resets",
            matches!(
                function.name,
                "changes" | "delta" | "increase" | "rate" | "resets"
            ),
        )
    } else if selector.smoothed {
        (
            "smoothed",
            "delta, increase, rate",
            matches!(function.name, "delta" | "increase" | "rate"),
        )
    } else {
        return Ok(None);
    };
    Ok((!safe).then_some(MatrixModifierError {
        modifier,
        allowed,
        function: function.name,
    }))
}

#[derive(Debug, PartialEq)]
pub enum EvaluationError {
    Interrupted(Interrupted),
    Storage(StorageError),
    Unsupported(&'static str),
    Invalid(&'static str),
    Preparation(AccountedVec<u8>),
    Runtime(AccountedVec<u8>),
    WrappedRuntime(AccountedVec<u8>),
    Regex(AccountedVec<u8>),
    Expansion(AccountedVec<u8>),
}
impl From<Interrupted> for EvaluationError {
    fn from(value: Interrupted) -> Self {
        Self::Interrupted(value)
    }
}
impl From<StorageError> for EvaluationError {
    fn from(value: StorageError) -> Self {
        Self::Storage(value)
    }
}

pub(crate) fn numeric_range_error(
    error: NumericRangeError,
    account: &QueryAccounting,
) -> EvaluationError {
    match error {
        NumericRangeError::Storage(error) => EvaluationError::Storage(error),
        NumericRangeError::Factor { trend, value } => {
            EvaluationError::Runtime(NumericRangeError::message(trend, value, account))
        }
    }
}

#[derive(Clone, Copy, Debug)]
pub struct EvaluationOptions {
    pub time_ms: i64,
    pub start_ms: i64,
    pub end_ms: i64,
    pub step_ms: i64,
    pub lookback_ms: i64,
    pub start_timestamps: bool,
    pub delayed_name_removal: bool,
}

#[derive(Debug)]
pub(crate) struct EvaluatedSample<'a> {
    pub ordinal: usize,
    pub labels: SampleLabels<'a>,
    pub value: OwnedValue,
    pub(crate) float_samples: Option<crate::statistics::OwnedSamples>,
    pub source_time_ms: i64,
    pub source_start_time_ms: i64,
    pub drop_name: bool,
}
impl EvaluatedSample<'_> {
    pub(crate) fn into_parts(self) -> crate::statistics::ValueParts {
        crate::statistics::ValueParts {
            value: self.value,
            float_samples: self.float_samples,
        }
    }
}

pub(crate) fn metadata(name: &[u8]) -> bool {
    matches!(name, b"__name__" | b"__type__" | b"__unit__")
}

pub(crate) fn drop_reserved(
    labels: &mut OwnedLabels,
    name_only: bool,
    account: &QueryAccounting,
    control: &Control,
) -> Result<(), EvaluationError> {
    check_reserved_name(labels.0.first().map(|label| &*label.name), account, control)?;
    labels.retain_labels_checked(account, control, |label| {
        Ok::<_, Interrupted>(if name_only {
            &*label.name != b"__name__"
        } else {
            !metadata(&label.name)
        })
    })?;
    Ok(())
}

pub(crate) fn check_reserved_name(
    first: Option<&[u8]>,
    account: &QueryAccounting,
    control: &Control,
) -> Result<(), EvaluationError> {
    control.check()?;
    account.work(1);
    // Pinned DropReserved indexes the first sorted name before calling its predicate.
    if first.is_some_and(|name| name.is_empty()) {
        return Err(EvaluationError::WrappedRuntime(
            crate::binary_labels::formatted(
                format_args!(
                    "unexpected error: runtime error: index out of range [0] with length 0"
                ),
                control,
                account,
            )?,
        ));
    }
    Ok(())
}

pub(crate) fn scalar_binary(
    operator: TokenKind,
    left: f64,
    right: f64,
    control: &Control,
    account: &QueryAccounting,
) -> Result<f64, EvaluationError> {
    use TokenKind::*;
    Ok(match operator {
        ADD => crate::numerical::source_add(left, right),
        SUB => crate::numerical::source_sub(left, right),
        MUL => crate::numerical::source_mul(left, right),
        DIV => crate::numerical::source_div(left, right),
        ATAN2 => crate::numerical::atan2(left, right),
        MIN => crate::numerical::min(left, right),
        MAX => crate::numerical::max(left, right),
        POW | MOD => {
            let check = || {
                account.work(1);
                control.check()
            };
            if operator == POW {
                crate::numerical::pow_with(left, right, check)?
            } else {
                crate::numerical::modulo_with(left, right, check)?
            }
        }
        EQLC => f64::from(left == right),
        NEQ => f64::from(left != right),
        GTR => f64::from(left > right),
        LSS => f64::from(left < right),
        GTE => f64::from(left >= right),
        LTE => f64::from(left <= right),
        TRIM_LOWER | TRIM_UPPER => {
            return Err(EvaluationError::Runtime(crate::binary_labels::formatted(
                format_args!(
                    "operator {:?} not allowed for Scalar operations",
                    operator.text().expect("typed trim operator")
                ),
                control,
                account,
            )?));
        }
        _ => return Err(EvaluationError::Unsupported("binary numerical kernel")),
    })
}

#[cfg(test)]
mod filter_tests {
    use super::*;
    use crate::accounting::{EngineAccounting, MemoryKind};

    #[test]
    fn native_variance_keeps_bucket_errors_and_interruptions_after_group_done() {
        use crate::{
            execution::{Engine, EngineOptions, ExecutionError, QueryRequest},
            histogram::{CUSTOM_BUCKETS_SCHEMA, FloatHistogram, Span},
            test_storage::FixtureProvider,
            value::{Sample, SampleValue},
        };
        fn point<const BAD: bool>(index: usize) -> Sample {
            Sample {
                time_ms: (index as i64 + 1) * 1000,
                start_time_ms: 0,
                value: SampleValue::FloatHistogram(FloatHistogram {
                    schema: CUSTOM_BUCKETS_SCHEMA,
                    count: 1.0,
                    sum: 1.0,
                    positive_spans: Some(
                        vec![Span {
                            offset: if BAD { 2 } else { 0 },
                            length: 1,
                        }]
                        .into(),
                    ),
                    positive_buckets: Some(vec![1.0].into()),
                    custom_values: Some(vec![1.0].into()),
                    ..FloatHistogram::default()
                }),
            }
        }
        for function in ["histogram_stdvar", "histogram_stddev"] {
            for page in [1, 17, 1024] {
                for delayed in [false, true] {
                    let source = format!("{function}(sum by(instance)(m))");
                    let mut provider = FixtureProvider::new(2, page, 2);
                    for (ordinal, series) in provider.series.iter_mut().enumerate() {
                        series.labels = vec![
                            (b"__name__".to_vec(), b"m".to_vec()),
                            (b"instance".to_vec(), ordinal.to_string().into_bytes()),
                        ];
                        series.source.sample = if ordinal == 0 {
                            point::<true>
                        } else {
                            point::<false>
                        };
                    }
                    // Full Engine preparation evaluates the map and must retain the original failure.
                    let engine = Engine::default();
                    let control = Control::default();
                    let query = engine
                        .compile(
                            source.as_bytes(),
                            EngineOptions {
                                delayed_name_removal: delayed,
                                ..EngineOptions::default()
                            },
                            &control,
                        )
                        .unwrap();
                    let report = query.collect_reported(
                        &provider,
                        QueryRequest::Range {
                            start_ms: 1000,
                            end_ms: 2000,
                            step_ms: 1000,
                        },
                        &control,
                    );
                    let Err(ExecutionError::Evaluation(error)) = &report.result else {
                        panic!("malformed native bucket must fail");
                    };
                    assert!(matches!(error, EvaluationError::Runtime(message)
                        if &**message == b"index 2 out of bounds for custom bounds of length 1"));
                    assert_eq!(report.observations.output_samples, 0);
                    provider.assert_closed();
                    drop((report, query));
                    engine.accounting.snapshot().assert_memory_released();
                }
            }
        }
    }

    #[test]
    fn scalar_trim_errors_keep_source_text_and_release_owned_messages() {
        for (operator, expected) in [
            (
                TokenKind::TRIM_LOWER,
                b"operator \">/\" not allowed for Scalar operations".as_slice(),
            ),
            (
                TokenKind::TRIM_UPPER,
                b"operator \"</\" not allowed for Scalar operations".as_slice(),
            ),
        ] {
            let account = EngineAccounting::default().query();
            let error = scalar_binary(operator, 1.0, 2.0, &Control::default(), &account)
                .expect_err("typed scalar trim is a source execution error");
            let EvaluationError::Runtime(message) = &error else {
                panic!("scalar trim must preserve the plain runtime error");
            };
            assert_eq!(&**message, expected);
            assert!(account.snapshot().memory[MemoryKind::Workspace as usize].current > 0);
            drop(error);
            account.snapshot().assert_memory_released();
        }
    }
}
