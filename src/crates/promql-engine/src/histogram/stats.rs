// SPDX-License-Identifier: GPL-3.0-or-later
// Statistics decoding and access epochs derive from pinned PromQL/storage; see NOTICE.
use crate::{
    base::accounting::{AccountedVec, MemoryKind, QueryAccounting},
    frontend::{
        ast::{Expr, ParsedExpression},
        token as tokens,
    },
    histogram::counter::detect_reset_with,
    histogram::work::HistogramWork,
    histogram::{COUNTER_RESET, FloatHistogramRef, NOT_RESET},
    model::result::{OwnedHistogram, OwnedValue},
    model::value::SampleValueRef,
    storage::{Control, Interrupted, StorageError},
};
use tokens::TokenKind;

pub(crate) fn timestamp_selectors(
    expression: &ParsedExpression,
    preprocessing: &crate::plan::preprocess::Preprocessing,
    control: &Control,
    account: &QueryAccounting,
) -> Result<AccountedVec<bool>, Interrupted> {
    let mut result = AccountedVec::new(account, MemoryKind::Compiled);
    for _ in &expression.arena.nodes {
        control.check()?;
        account.work(1);
        result.push(false);
    }
    for (index, node) in expression.arena.nodes.iter().enumerate() {
        control.check()?;
        account.work(1);
        if let Expr::Call {
            function: Some(function),
            arguments,
        } = &node.expression
            && matches!(function.name, "timestamp" | "start_timestamp")
            && let Some(&argument) = arguments.first()
        {
            let argument = preprocessing.child(
                expression,
                crate::frontend::ast::NodeId(index),
                argument,
                control,
                account,
            )?;
            if matches!(expression.arena[argument].expression, Expr::Selector(_)) {
                result[argument.0] = true;
            }
        }
    }
    Ok(result)
}

#[derive(Clone, Copy)]
pub(crate) enum Projection {
    Float(f64),
    Histogram {
        hint: u8,
        schema: i32,
        count: f64,
        sum: f64,
    },
}
impl Projection {
    pub(crate) fn as_ref(self) -> SampleValueRef<'static> {
        match self {
            Self::Float(value) => SampleValueRef::Float(value),
            Self::Histogram {
                hint,
                schema,
                count,
                sum,
            } => SampleValueRef::FloatHistogram(FloatHistogramRef {
                reset_hint: hint,
                schema,
                count,
                sum,
                zero_threshold: 0.0,
                zero_count: 0.0,
                positive_spans: None,
                negative_spans: None,
                positive_buckets: None,
                negative_buckets: None,
                custom_values: None,
            }),
        }
    }
    fn histogram(histogram: FloatHistogramRef<'_>, hint: u8) -> Self {
        Self::Histogram {
            hint,
            schema: histogram.schema,
            count: histogram.count,
            sum: histogram.sum,
        }
    }
}

#[derive(Default)]
pub(crate) struct StatisticsDecoder {
    last: Option<OwnedHistogram>,
    last_is_current: bool,
}
impl StatisticsDecoder {
    pub(crate) fn moved(&mut self) {
        self.last_is_current = false;
    }
    pub(crate) fn clear(&mut self) {
        self.last = None;
        self.last_is_current = false;
    }

    pub(crate) fn next_with(
        &mut self,
        value: SampleValueRef<'_>,
        work: HistogramWork<'_>,
    ) -> Result<(Projection, crate::base::statistics::OwnedSamples), StorageError> {
        self.moved();
        let value = self.project_with(value, work)?;
        let samples = crate::base::statistics::OwnedSamples::new(
            work.account(),
            crate::base::statistics::weight(value.as_ref()),
        );
        Ok((value, samples))
    }

    pub(crate) fn project_with(
        &mut self,
        value: SampleValueRef<'_>,
        work: HistogramWork<'_>,
    ) -> Result<Projection, StorageError> {
        work.check()?;
        work.charge(1);
        if let SampleValueRef::Float(value) = value {
            return Ok(Projection::Float(value));
        }
        if self.last_is_current {
            let histogram = self
                .last
                .as_ref()
                .expect("cached current histogram")
                .as_ref();
            return Ok(Projection::histogram(histogram, histogram.reset_hint));
        }
        let converted;
        let histogram = match value {
            SampleValueRef::FloatHistogram(histogram) => histogram,
            SampleValueRef::IntegerHistogram(_) => {
                let OwnedValue::Histogram(histogram) =
                    OwnedValue::copy_from_with(value, work.account(), MemoryKind::Workspace, work)?
                else {
                    unreachable!()
                };
                converted = histogram;
                converted.as_ref()
            }
            SampleValueRef::Float(_) => unreachable!(),
        };
        let mut hint = histogram.reset_hint;
        if !value.is_stale() {
            if hint == 0
                && let Some(previous) = &self.last
            {
                hint = if detect_reset_with(histogram, previous.as_ref(), work)? {
                    COUNTER_RESET
                } else {
                    NOT_RESET
                };
            }
            if let Some(previous) = &mut self.last {
                previous.copy_from_sample_with(SampleValueRef::FloatHistogram(histogram), work)?;
                previous.set_reset_hint(hint);
            } else {
                let OwnedValue::Histogram(mut histogram) = OwnedValue::copy_from_with(
                    SampleValueRef::FloatHistogram(histogram),
                    work.account(),
                    MemoryKind::Workspace,
                    work,
                )?
                else {
                    unreachable!()
                };
                histogram.set_reset_hint(hint);
                self.last = Some(histogram);
            }
            self.last_is_current = true;
        }
        Ok(Projection::histogram(histogram, hint))
    }

    pub(crate) fn project(
        &mut self,
        value: SampleValueRef<'_>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Projection, StorageError> {
        self.project_with(value, HistogramWork::new(control, account))
    }
}

pub(crate) fn configure(
    expression: &mut ParsedExpression,
    control: &Control,
    account: &QueryAccounting,
) -> Result<(), Interrupted> {
    let mut tasks = AccountedVec::new(account, MemoryKind::Workspace);
    tasks.push((expression.root, false, false));
    while let Some((node, mut enabled, mut blocked)) = tasks.pop() {
        control.check()?;
        account.work(1);
        if let Expr::Selector(selector) = &mut expression.arena[node].expression {
            selector.skip_histogram_buckets = enabled && !blocked;
            continue;
        }
        match &expression.arena[node].expression {
            Expr::Call {
                function,
                arguments,
            } => {
                if let Some(function) = function {
                    match function.name {
                        "histogram_count" | "histogram_sum" | "histogram_avg" => enabled = true,
                        "histogram_quantile"
                        | "histogram_quantiles"
                        | "histogram_fraction"
                        | "histogram_stddev"
                        | "histogram_stdvar" => blocked = true,
                        _ => (),
                    }
                }
                for &child in arguments.iter().rev() {
                    control.check()?;
                    account.work(1);
                    tasks.push((child, enabled, blocked));
                }
            }
            Expr::Binary {
                operator,
                left,
                right,
                ..
            } => {
                blocked |= matches!(*operator, TokenKind::TRIM_UPPER | TokenKind::TRIM_LOWER);
                tasks.push((*right, enabled, blocked));
                tasks.push((*left, enabled, blocked));
            }
            Expr::Aggregate {
                parameter,
                expression,
                ..
            }
            | Expr::Duration {
                left: parameter,
                right: expression,
                ..
            } => {
                tasks.extend(
                    parameter
                        .iter()
                        .chain(expression.iter())
                        .map(|&child| (child, enabled, blocked)),
                );
            }
            Expr::Paren(child)
            | Expr::Unary {
                expression: child, ..
            } => tasks.push((*child, enabled, blocked)),
            Expr::Matrix {
                selector,
                range_expression,
                ..
            } => {
                tasks.push((*selector, enabled, blocked));
                tasks.extend(
                    range_expression
                        .iter()
                        .map(|&child| (child, enabled, blocked)),
                );
            }
            Expr::Subquery {
                expression,
                range_expression,
                step_expression,
                ..
            } => {
                tasks.push((*expression, enabled, true));
                tasks.extend(
                    range_expression
                        .iter()
                        .chain(step_expression.iter())
                        .map(|&child| (child, enabled, true)),
                );
            }
            _ => (),
        }
    }
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::testing::samples::{Sample, SampleValue};
    use crate::{
        base::accounting::EngineAccounting, histogram::FloatHistogram, model::value::STALE_NAN_BITS,
    };

    fn histogram(time_ms: i64, count: f64, hint: u8) -> Sample {
        Sample {
            time_ms,
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(FloatHistogram {
                reset_hint: hint,
                count,
                sum: count,
                zero_count: count,
                zero_threshold: 0.001,
                ..FloatHistogram::default()
            }),
        }
    }

    #[test]
    fn floats_and_stale_histograms_preserve_the_last_accessed_histogram() {
        fn sample(index: usize) -> Sample {
            match index {
                0 => histogram(1000, 8.0, NOT_RESET),
                1 => Sample {
                    time_ms: 2000,
                    start_time_ms: 0,
                    value: SampleValue::Float(100.0),
                },
                2 => {
                    let mut sample = histogram(3000, 0.0, 0);
                    let SampleValue::FloatHistogram(histogram) = &mut sample.value else {
                        unreachable!()
                    };
                    histogram.sum = f64::from_bits(STALE_NAN_BITS);
                    sample
                }
                _ => histogram(4000, 4.0, 0),
            }
        }
        // The reader decodes every sample it reads in source order; only 4000 is a member.
        let engine = EngineAccounting::default();
        let account = engine.query();
        let control = Control::default();
        let mut decoder = StatisticsDecoder::default();
        let mut hints = Vec::new();
        for index in 0..4 {
            let sample = sample(index);
            let (projection, _samples) = decoder
                .next_with(
                    sample.as_ref().value,
                    HistogramWork::new(&control, &account),
                )
                .unwrap();
            if sample.time_ms > 3000 {
                let SampleValueRef::FloatHistogram(histogram) = projection.as_ref() else {
                    unreachable!()
                };
                hints.push(histogram.reset_hint);
            }
        }
        drop(decoder);
        assert_eq!(hints, [COUNTER_RESET]);
        account.snapshot().assert_memory_released();
    }
}
