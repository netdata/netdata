// SPDX-License-Identifier: GPL-3.0-or-later
//! Pointwise functions over a borrowed PromQL sample.
use crate::{
    base::accounting::{MemoryKind, QueryAccounting},
    functions::float::FloatFunction,
    histogram::stats::Projection,
    histogram::work::HistogramWork,
    model::result::OwnedValue,
    model::value::{SampleRef, SampleValueRef},
    plan::rules::EvaluationError,
    storage::Control,
};

#[derive(Clone, Copy, Debug)]
pub(crate) enum PointwiseFunction {
    /// `source`: the argument is a selector, whose sample keeps its own time (Go's
    /// `rangeEvalTimestampFunctionOverVectorSelector`); any other argument has the step time.
    Timestamp {
        source: bool,
    },
    StartTimestamp {
        propagate: bool,
    },
    HistogramCount,
    HistogramSum,
    HistogramAvg,
    HistogramStdVar,
    HistogramStdDev,
    Float(FloatFunction, [f64; 2]),
}
impl PointwiseFunction {
    pub(crate) fn parse(name: &str) -> Option<Self> {
        Some(match name {
            "timestamp" => Self::Timestamp { source: true },
            "start_timestamp" => Self::StartTimestamp { propagate: false },
            "histogram_count" => Self::HistogramCount,
            "histogram_sum" => Self::HistogramSum,
            "histogram_avg" => Self::HistogramAvg,
            "histogram_stdvar" => Self::HistogramStdVar,
            "histogram_stddev" => Self::HistogramStdDev,
            _ => Self::Float(
                FloatFunction::parse(name)?,
                FloatFunction::DEFAULT_PARAMETERS,
            ),
        })
    }

    /// The caller owns sample admission and the result's labels and evaluation clock.
    pub(crate) fn apply(
        self,
        sample: SampleRef<'_>,
        account: &QueryAccounting,
        control: &Control,
    ) -> Result<Option<f64>, EvaluationError> {
        match self {
            Self::Timestamp { .. } => return Ok(Some(sample.time_ms as f64 / 1000.0)),
            Self::StartTimestamp { propagate } => {
                return Ok(propagate.then_some(sample.start_time_ms as f64 / 1000.0));
            }
            Self::Float(function, parameters) => {
                return Ok(match sample.value {
                    SampleValueRef::Float(value) => function.apply(value, parameters),
                    _ => None,
                });
            }
            _ => (),
        }
        let owned;
        let histogram = match sample.value {
            SampleValueRef::Float(_) => return Ok(None),
            SampleValueRef::FloatHistogram(histogram) => histogram,
            SampleValueRef::IntegerHistogram(_)
                if matches!(self, Self::HistogramStdVar | Self::HistogramStdDev) =>
            {
                let OwnedValue::Histogram(value) = OwnedValue::from_sample_checked(
                    sample.value,
                    control,
                    account,
                    MemoryKind::Workspace,
                )?
                else {
                    unreachable!("integer histogram conversion");
                };
                owned = value;
                owned.as_ref()
            }
            SampleValueRef::IntegerHistogram(histogram) => {
                let projection = Projection::Histogram {
                    hint: histogram.reset_hint,
                    schema: histogram.schema,
                    count: histogram.count as f64,
                    sum: histogram.sum,
                };
                let SampleValueRef::FloatHistogram(value) = projection.as_ref() else {
                    unreachable!("histogram statistics projection");
                };
                value
            }
        };
        Ok(Some(match self {
            Self::HistogramCount => crate::histogram::functions::histogram_count(histogram),
            Self::HistogramSum => crate::histogram::functions::histogram_sum(histogram),
            Self::HistogramAvg => crate::histogram::functions::histogram_avg(histogram),
            Self::HistogramStdVar | Self::HistogramStdDev => {
                let variance = crate::histogram::functions::histogram_stdvar_with(
                    histogram,
                    HistogramWork::new(control, account),
                    || {
                        control.check()?;
                        account.work(1);
                        Ok::<(), EvaluationError>(())
                    },
                )?;
                if matches!(self, Self::HistogramStdDev) {
                    crate::support::numerical::math::sqrt(variance)
                } else {
                    variance
                }
            }
            Self::Timestamp { .. } | Self::StartTimestamp { .. } | Self::Float(..) => {
                unreachable!()
            }
        }))
    }

    pub(crate) fn drops_metadata(self) -> bool {
        matches!(
            self,
            Self::Timestamp { .. } | Self::StartTimestamp { .. } | Self::Float(..)
        )
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::testing::samples::IntegerHistogram;
    use crate::{
        base::accounting::EngineAccounting,
        histogram::{CUSTOM_BUCKETS_SCHEMA, Span},
        storage::{Interrupted, StorageError},
        testing::test_storage::interrupt_after_work,
    };

    fn sample(value: SampleValueRef<'_>) -> SampleRef<'_> {
        SampleRef {
            time_ms: -1234,
            start_time_ms: -2200,
            value,
        }
    }

    #[test]
    fn clocks_and_parameterized_floats_keep_source_values_and_effects() {
        let account = EngineAccounting::default().query();
        let control = Control::default();
        let histogram = IntegerHistogram::default();
        let native = sample(SampleValueRef::IntegerHistogram(histogram.as_ref()));
        let float = sample(SampleValueRef::Float(3.0));
        for (function, source, expected) in [
            (
                PointwiseFunction::Timestamp { source: true },
                native,
                Some(-1.234),
            ),
            (
                PointwiseFunction::StartTimestamp { propagate: true },
                native,
                Some(-2.2),
            ),
            (
                PointwiseFunction::StartTimestamp { propagate: false },
                native,
                None,
            ),
            (
                PointwiseFunction::Float(FloatFunction::Round, [2.0, 0.0]),
                float,
                Some(4.0),
            ),
            (
                PointwiseFunction::Float(FloatFunction::Clamp, [2.0, -2.0]),
                float,
                None,
            ),
            (
                PointwiseFunction::Float(FloatFunction::Abs, FloatFunction::DEFAULT_PARAMETERS),
                native,
                None,
            ),
        ] {
            assert!(function.drops_metadata());
            assert_eq!(
                function.apply(source, &account, &control).unwrap(),
                expected
            );
        }
        let sgn = PointwiseFunction::parse("sgn").unwrap();
        for value in [-0.0, f64::from_bits(0xfff8_0000_0000_0527)] {
            let result = sgn
                .apply(sample(SampleValueRef::Float(value)), &account, &control)
                .unwrap();
            assert_eq!(result.map(f64::to_bits), Some(value.to_bits()));
        }
        account.snapshot().assert_memory_released();
    }

    #[test]
    fn simple_histogram_statistics_use_only_the_borrowed_header() {
        let account = EngineAccounting::default().query();
        let control = Control::default();
        let integer = IntegerHistogram {
            schema: CUSTOM_BUCKETS_SCHEMA,
            count: (1 << 53) + 1,
            sum: -0.0,
            positive_spans: Some(vec![Span {
                offset: 2,
                length: 1,
            }]),
            positive_buckets: Some(vec![1]),
            custom_values: Some(vec![1.0].into()),
            ..Default::default()
        };
        let float = integer.as_ref().to_float();
        for (function, expected) in [
            (PointwiseFunction::HistogramCount, (1u64 << 53) as f64),
            (PointwiseFunction::HistogramSum, -0.0),
            (PointwiseFunction::HistogramAvg, -0.0),
        ] {
            assert!(!function.drops_metadata());
            for value in [
                SampleValueRef::IntegerHistogram(integer.as_ref()),
                SampleValueRef::FloatHistogram(float.as_ref()),
            ] {
                let result = function.apply(sample(value), &account, &control).unwrap();
                assert_eq!(result.map(f64::to_bits), Some(expected.to_bits()));
            }
            assert_eq!(
                function
                    .apply(sample(SampleValueRef::Float(1.0)), &account, &control)
                    .unwrap(),
                None
            );
        }
        let observed = account.snapshot();
        assert_eq!(observed.work, 0);
        assert_eq!(observed.memory[MemoryKind::Workspace as usize].peak, 0);
        observed.assert_memory_released();
    }

    #[test]
    fn borrowed_integer_and_float_buckets_have_the_same_variance() {
        let integer = IntegerHistogram {
            schema: CUSTOM_BUCKETS_SCHEMA,
            count: 3,
            sum: 9.0,
            positive_spans: Some(vec![Span {
                offset: 1,
                length: 2,
            }]),
            positive_buckets: Some(vec![1, 1]),
            custom_values: Some(vec![0.0, 2.0, 6.0].into()),
            ..Default::default()
        };
        let float = integer.as_ref().to_float();
        let control = Control::default();
        for value in [
            SampleValueRef::IntegerHistogram(integer.as_ref()),
            SampleValueRef::FloatHistogram(float.as_ref()),
        ] {
            let account = EngineAccounting::default().query();
            for (function, expected) in [
                (PointwiseFunction::HistogramStdVar, 2.0),
                (PointwiseFunction::HistogramStdDev, std::f64::consts::SQRT_2),
            ] {
                let result = function.apply(sample(value), &account, &control).unwrap();
                assert_eq!(result.map(f64::to_bits), Some(expected.to_bits()));
            }
            let observed = account.snapshot();
            assert_eq!(
                observed.memory[MemoryKind::Workspace as usize].peak > 0,
                matches!(value, SampleValueRef::IntegerHistogram(_))
            );
            observed.assert_memory_released();
        }
    }

    #[test]
    fn variance_reports_bucket_errors_and_closes_interrupted_conversion() {
        let account = EngineAccounting::default().query();
        let control = Control::default();
        let malformed_integer = IntegerHistogram {
            schema: CUSTOM_BUCKETS_SCHEMA,
            count: 1,
            sum: 1.0,
            positive_spans: Some(vec![Span {
                offset: 2,
                length: 1,
            }]),
            positive_buckets: Some(vec![1]),
            custom_values: Some(vec![1.0].into()),
            ..Default::default()
        };
        let malformed_float = malformed_integer.as_ref().to_float();
        let variance = PointwiseFunction::HistogramStdVar;
        for value in [
            SampleValueRef::IntegerHistogram(malformed_integer.as_ref()),
            SampleValueRef::FloatHistogram(malformed_float.as_ref()),
        ] {
            let error = variance
                .apply(sample(value), &account, &control)
                .unwrap_err();
            assert!(
                matches!(&error, EvaluationError::Storage(StorageError::Runtime { wrapped: false, message })
                if &**message == b"index 2 out of bounds for custom bounds of length 1")
            );
        }
        account.snapshot().assert_memory_released();

        let integer = IntegerHistogram {
            count: 128,
            sum: 128.0,
            positive_spans: Some(vec![Span {
                offset: 0,
                length: 128,
            }]),
            positive_buckets: Some(vec![1; 128]),
            ..Default::default()
        };
        let source = sample(SampleValueRef::IntegerHistogram(integer.as_ref()));
        let result = interrupt_after_work(&account, &control, 16, || {
            variance.apply(source, &account, &control)
        });
        assert_eq!(
            result,
            Err(EvaluationError::Interrupted(Interrupted::Cancelled))
        );
        account.snapshot().assert_memory_released();
    }
}
