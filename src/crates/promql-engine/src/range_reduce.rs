// SPDX-License-Identifier: GPL-3.0-or-later
// Ordinary range reducers derive from pinned promql/functions.go; see NOTICE.
use crate::{
    accounting::{MemoryKind, QueryAccounting},
    annotations::{AnnotationKind, HistogramOperation},
    histogram::{FloatHistogramRef, HistogramError},
    histogram_accumulator::{Finalization, NativeAccumulator},
    histogram_counter::detect_reset_with,
    histogram_work::{HistogramEvaluationError, HistogramWork},
    matrix_reader::{MatrixWindow, Progress, scan as scan_matrix},
    numerical::{compensated_add, source_add, source_div, source_mul, source_sub, sqrt},
    range_float::{Point, RateKind, start_timestamp_reset},
    range_numeric::NumericRangeFunction,
    range_rates::RateFunction,
    result::{OwnedHistogram, OwnedValue},
    storage::{Control, Interrupted, Series, StorageError, TimeBounds},
    value::{SampleRef, SampleValueRef},
};

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(crate) enum RangeFunction {
    Rate(RateFunction),
    Fold(FoldKind),
    Numeric(NumericRangeFunction),
}
impl RangeFunction {
    pub(crate) fn parse(name: &str) -> Option<Self> {
        use FoldKind::*;
        Some(match name {
            "rate" => Self::Rate(RateFunction::Extrapolated(RateKind::Rate)),
            "increase" => Self::Rate(RateFunction::Extrapolated(RateKind::Increase)),
            "delta" => Self::Rate(RateFunction::Extrapolated(RateKind::Delta)),
            "irate" => Self::Rate(RateFunction::Instant { counter: true }),
            "idelta" => Self::Rate(RateFunction::Instant { counter: false }),
            "deriv" => Self::Numeric(NumericRangeFunction::Deriv),
            "predict_linear" => Self::Numeric(NumericRangeFunction::PredictLinear),
            "double_exponential_smoothing" => Self::Numeric(NumericRangeFunction::Smoothing),
            "mad_over_time" => Self::Numeric(NumericRangeFunction::Mad),
            "quantile_over_time" => Self::Numeric(NumericRangeFunction::Quantile),
            "count_over_time" => Self::Fold(Count),
            "present_over_time" | "absent_over_time" => Self::Fold(Present),
            "first_over_time" => Self::Fold(First),
            "last_over_time" => Self::Fold(Last),
            "min_over_time" => Self::Fold(Min),
            "max_over_time" => Self::Fold(Max),
            "sum_over_time" => Self::Fold(Sum),
            "avg_over_time" => Self::Fold(Avg),
            "stdvar_over_time" => Self::Fold(Stdvar),
            "stddev_over_time" => Self::Fold(Stddev),
            "ts_of_first_over_time" => Self::Fold(TsFirst),
            "ts_of_last_over_time" => Self::Fold(TsLast),
            "ts_of_min_over_time" => Self::Fold(TsMin),
            "ts_of_max_over_time" => Self::Fold(TsMax),
            "changes" => Self::Fold(Changes),
            "resets" => Self::Fold(Resets),
            _ => return None,
        })
    }
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(crate) enum FoldKind {
    Count,
    Present,
    First,
    Last,
    Min,
    Max,
    Sum,
    Avg,
    Stdvar,
    Stddev,
    TsFirst,
    TsLast,
    TsMin,
    TsMax,
    Changes,
    Resets,
}
/// Prometheus uses zero for either missing sample kind, including before the epoch.
pub(crate) fn last_timestamp_seconds(float: Option<i64>, histogram: Option<i64>) -> f64 {
    float.unwrap_or(0).max(histogram.unwrap_or(0)) as f64 / 1000.0
}

impl FoldKind {
    pub(crate) fn preserves_name(self) -> bool {
        matches!(self, Self::First | Self::Last)
    }
    fn extrema(self) -> bool {
        matches!(self, Self::Min | Self::Max | Self::TsMin | Self::TsMax)
    }
    pub(crate) fn replaces_extremum(self, current: f64, next: f64) -> bool {
        current.is_nan()
            || match self {
                Self::Min => next < current,
                Self::Max => next > current,
                Self::TsMin => next <= current,
                Self::TsMax => next >= current,
                _ => unreachable!("extrema comparison"),
            }
    }
    pub(crate) fn float_transition(self, previous: Point, current: Point) -> bool {
        match self {
            Self::Changes => {
                current.value != previous.value
                    && !(current.value.is_nan() && previous.value.is_nan())
            }
            Self::Resets => {
                current.value < previous.value
                    || start_timestamp_reset(
                        previous.start,
                        previous.time,
                        current.start,
                        current.time,
                    )
            }
            _ => unreachable!("float transition requires changes or resets"),
        }
    }
    fn previous(self) -> bool {
        matches!(self, Self::Changes | Self::Resets)
    }
    fn variance(self) -> bool {
        matches!(self, Self::Stdvar | Self::Stddev)
    }
}

pub(crate) struct FoldResult {
    pub(crate) float_samples: Option<crate::statistics::OwnedSamples>,
    pub(crate) value: Option<OwnedValue>,
    pub(crate) annotations: [Option<AnnotationKind>; 2],
    pub(crate) nonempty: bool,
    pub(crate) progress: Option<Progress>,
}

struct NativeFold {
    accumulator: NativeAccumulator,
    count: u64,
}
impl NativeFold {
    fn new(kind: FoldKind, sum: OwnedHistogram) -> Self {
        Self {
            accumulator: NativeAccumulator::new(kind == FoldKind::Avg, sum),
            count: 1,
        }
    }
    fn add(
        &mut self,
        value: FloatHistogramRef<'_>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), HistogramEvaluationError> {
        self.count += 1;
        self.accumulator
            .add(value, self.count as f64, control, account)
            .map(|_| ())
    }
    #[cfg(any(test, feature = "qualification"))]
    fn add_unchecked(
        &mut self,
        value: FloatHistogramRef<'_>,
        row: &crate::streaming::Row,
    ) -> Result<(), HistogramEvaluationError> {
        self.count += 1;
        self.accumulator
            .add_unchecked(value, self.count as f64, row)
            .map(|_| ())
    }

    fn finish(
        self,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<FoldResult, HistogramEvaluationError> {
        let result =
            self.accumulator
                .finish(self.count as f64, Finalization::Range, control, account)?;
        Ok(FoldResult {
            float_samples: None,
            progress: None,
            value: Some(OwnedValue::Histogram(result.value)),
            nonempty: true,
            annotations: [
                result
                    .reset_collision
                    .then_some(AnnotationKind::HistogramCounterResetCollision(
                        HistogramOperation::Aggregation,
                    )),
                result
                    .reconciled
                    .then_some(AnnotationKind::MismatchedCustomBuckets(
                        HistogramOperation::Aggregation,
                    )),
            ],
        })
    }
}

fn retain_histogram(
    value: SampleValueRef<'_>,
    control: &Control,
    account: &QueryAccounting,
) -> Result<OwnedHistogram, Interrupted> {
    let OwnedValue::Histogram(value) =
        OwnedValue::copy_from_checked(value, control, account, MemoryKind::Workspace)?
    else {
        unreachable!("classified histogram window")
    };
    Ok(value)
}

#[cfg(any(test, feature = "qualification"))]
fn retain_histogram_unchecked(
    value: SampleValueRef<'_>,
    row: &crate::streaming::Row,
) -> Result<OwnedHistogram, Interrupted> {
    let OwnedValue::Histogram(value) =
        OwnedValue::copy_from_streaming(value, row, MemoryKind::Workspace)?
    else {
        unreachable!("classified histogram window")
    };
    Ok(value)
}

pub(crate) enum NumericalFold {
    Sum {
        sum: f64,
        compensation: f64,
    },
    Average {
        sum: f64,
        compensation: f64,
        mean: f64,
        count: u64,
        incremental: bool,
    },
    Variance {
        count: f64,
        mean: f64,
        mean_compensation: f64,
        auxiliary: f64,
        auxiliary_compensation: f64,
    },
}
impl NumericalFold {
    pub(crate) fn new(kind: FoldKind) -> Option<Self> {
        Some(match kind {
            FoldKind::Sum => Self::Sum {
                sum: 0.0,
                compensation: 0.0,
            },
            FoldKind::Avg => Self::Average {
                sum: 0.0,
                compensation: 0.0,
                mean: 0.0,
                count: 0,
                incremental: false,
            },
            FoldKind::Stdvar | FoldKind::Stddev => Self::Variance {
                count: 0.0,
                mean: 0.0,
                mean_compensation: 0.0,
                auxiliary: 0.0,
                auxiliary_compensation: 0.0,
            },
            _ => return None,
        })
    }
    pub(crate) fn add(&mut self, value: f64) {
        match self {
            Self::Sum { sum, compensation } => {
                (*sum, *compensation) = compensated_add(value, *sum, *compensation);
            }
            Self::Average {
                sum,
                compensation,
                mean,
                count,
                incremental,
            } => {
                *count += 1;
                if *count == 1 {
                    *sum = value;
                    return;
                }
                let count = *count as f64;
                if !*incremental {
                    let (new_sum, new_compensation) = compensated_add(value, *sum, *compensation);
                    if !new_sum.is_infinite() {
                        (*sum, *compensation) = (new_sum, new_compensation);
                        return;
                    }
                    // Discard the overflowing trial before switching algorithms.
                    *incremental = true;
                    *mean = source_div(*sum, count - 1.0);
                    *compensation = source_div(*compensation, count - 1.0);
                }
                let q = source_div(count - 1.0, count);
                (*mean, *compensation) = compensated_add(
                    source_div(value, count),
                    source_mul(*mean, q),
                    source_mul(*compensation, q),
                );
            }
            Self::Variance {
                count,
                mean,
                mean_compensation,
                auxiliary,
                auxiliary_compensation,
            } => {
                *count += 1.0;
                let delta = source_sub(value, source_add(*mean, *mean_compensation));
                (*mean, *mean_compensation) =
                    compensated_add(source_div(delta, *count), *mean, *mean_compensation);
                (*auxiliary, *auxiliary_compensation) = compensated_add(
                    source_mul(
                        delta,
                        source_sub(value, source_add(*mean, *mean_compensation)),
                    ),
                    *auxiliary,
                    *auxiliary_compensation,
                );
            }
        }
    }
    pub(crate) fn finish(self, kind: FoldKind) -> f64 {
        match self {
            Self::Sum { sum, compensation } => {
                if sum.is_infinite() {
                    sum
                } else {
                    source_add(sum, compensation)
                }
            }
            Self::Average {
                sum,
                compensation,
                mean,
                count,
                incremental,
            } => {
                if incremental {
                    source_add(mean, compensation)
                } else {
                    source_add(
                        source_div(sum, count as f64),
                        source_div(compensation, count as f64),
                    )
                }
            }
            Self::Variance {
                count,
                auxiliary,
                auxiliary_compensation,
                ..
            } => {
                let variance = source_div(source_add(auxiliary, auxiliary_compensation), count);
                if kind == FoldKind::Stddev {
                    sqrt(variance)
                } else {
                    variance
                }
            }
        }
    }
}
pub(crate) struct Previous {
    value: OwnedValue,
    time_ms: i64,
    start_time_ms: i64,
    float_samples: Option<crate::statistics::OwnedSamples>,
}
impl Previous {
    pub(crate) fn time_ms(&self) -> i64 {
        self.time_ms
    }

    pub(crate) fn advance(
        slot: &mut Option<Self>,
        sample: SampleRef<'_>,
        kind: FoldKind,
        start_timestamps: bool,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<bool, FoldError> {
        let current = Self::copy(
            sample,
            kind == FoldKind::Resets && start_timestamps,
            control,
            account,
            slot.as_mut(),
        )?;
        let changed = if let Some(previous) = slot.as_ref() {
            let work = HistogramWork::new(control, account);
            match (current.value.as_ref(), previous.value.as_ref()) {
                (SampleValueRef::Float(value), SampleValueRef::Float(old)) => kind
                    .float_transition(
                        Point {
                            time: previous.time_ms,
                            start: previous.start_time_ms,
                            value: old,
                        },
                        Point {
                            time: current.time_ms,
                            start: current.start_time_ms,
                            value,
                        },
                    ),
                (SampleValueRef::FloatHistogram(value), SampleValueRef::FloatHistogram(old)) => {
                    if kind == FoldKind::Changes {
                        !value.equals_with(old, work)?
                    } else {
                        start_timestamp_reset(
                            previous.start_time_ms,
                            previous.time_ms,
                            current.start_time_ms,
                            current.time_ms,
                        ) || detect_reset_with(value, old, work)?
                    }
                }
                _ => true,
            }
        } else {
            false
        };
        let retained = slot.insert(current);
        if let Some(samples) = &mut retained.float_samples {
            // The outgoing predecessor has now released its sample.
            samples.resize(1);
        }
        Ok(changed)
    }

    fn copy(
        sample: SampleRef<'_>,
        use_start: bool,
        control: &Control,
        account: &QueryAccounting,
        previous: Option<&mut Self>,
    ) -> Result<Self, Interrupted> {
        let value =
            OwnedValue::from_sample_checked(sample.value, control, account, MemoryKind::Workspace)?;
        let reused_samples = previous
            .filter(|previous| {
                matches!(value, OwnedValue::Float(_))
                    && matches!(previous.value, OwnedValue::Float(_))
            })
            .and_then(|previous| {
                previous.float_samples.take_if(|samples| {
                    samples.units() == 1 && samples.accounting().same_query(account)
                })
            });
        let value = if let Some(mut samples) = reused_samples {
            // The old Float remains live until the caller commits this predecessor.
            samples.resize(2);
            crate::statistics::ValueParts {
                value,
                float_samples: Some(samples),
            }
        } else {
            crate::statistics::ValueParts::new(value, account)
        };
        Ok(Self {
            float_samples: value.float_samples,
            value: value.value,
            time_ms: sample.time_ms,
            start_time_ms: if use_start { sample.start_time_ms } else { 0 },
        })
    }
    #[cfg(any(test, feature = "qualification"))]
    pub(crate) fn advance_unchecked(
        slot: &mut Option<Self>,
        sample: SampleRef<'_>,
        kind: FoldKind,
        start_timestamps: bool,
        row: &crate::streaming::Row,
    ) -> Result<bool, FoldError> {
        let current = Self::copy_unchecked(
            sample,
            kind == FoldKind::Resets && start_timestamps,
            row,
            slot.as_mut(),
        )?;
        let changed = if let Some(previous) = slot.as_ref() {
            let work = HistogramWork::streaming(row);
            match (current.value.as_ref(), previous.value.as_ref()) {
                (SampleValueRef::Float(value), SampleValueRef::Float(old)) => kind
                    .float_transition(
                        Point {
                            time: previous.time_ms,
                            start: previous.start_time_ms,
                            value: old,
                        },
                        Point {
                            time: current.time_ms,
                            start: current.start_time_ms,
                            value,
                        },
                    ),
                (SampleValueRef::FloatHistogram(value), SampleValueRef::FloatHistogram(old)) => {
                    if kind == FoldKind::Changes {
                        !value.equals_with(old, work)?
                    } else {
                        start_timestamp_reset(
                            previous.start_time_ms,
                            previous.time_ms,
                            current.start_time_ms,
                            current.time_ms,
                        ) || detect_reset_with(value, old, work)?
                    }
                }
                _ => true,
            }
        } else {
            false
        };
        let retained = slot.insert(current);
        if let Some(samples) = &mut retained.float_samples {
            samples.resize(1);
        }
        Ok(changed)
    }

    #[cfg(any(test, feature = "qualification"))]
    fn copy_unchecked(
        sample: SampleRef<'_>,
        use_start: bool,
        row: &crate::streaming::Row,
        previous: Option<&mut Self>,
    ) -> Result<Self, Interrupted> {
        let account = row.account;
        let value = OwnedValue::from_sample_streaming(sample.value, row, MemoryKind::Workspace)?;
        let reused_samples = previous
            .filter(|previous| {
                matches!(value, OwnedValue::Float(_))
                    && matches!(previous.value, OwnedValue::Float(_))
            })
            .and_then(|previous| {
                previous.float_samples.take_if(|samples| {
                    samples.units() == 1 && samples.accounting().same_query(account)
                })
            });
        let value = if let Some(mut samples) = reused_samples {
            samples.resize(2);
            crate::statistics::ValueParts {
                value,
                float_samples: Some(samples),
            }
        } else {
            crate::statistics::ValueParts::new(value, account)
        };
        Ok(Self {
            float_samples: value.float_samples,
            value: value.value,
            time_ms: sample.time_ms,
            start_time_ms: if use_start { sample.start_time_ms } else { 0 },
        })
    }
}

pub(crate) struct FoldOptions {
    pub(crate) start_timestamps: bool,
    pub(crate) matrix: Option<MatrixWindow>,
    pub(crate) anchor_start_ms: Option<i64>,
}

#[derive(Debug, PartialEq)]
pub(crate) enum FoldError {
    Interrupted(Interrupted),
    Storage(StorageError),
    NonAdvancingMerge { kind: FoldKind, time_ms: i64 },
}
impl From<Interrupted> for FoldError {
    fn from(value: Interrupted) -> Self {
        Self::Interrupted(value)
    }
}
impl From<HistogramEvaluationError> for FoldError {
    fn from(error: HistogramEvaluationError) -> Self {
        match error {
            HistogramEvaluationError::Interrupted(error) => error.into(),
            error => Self::Storage(error.into()),
        }
    }
}
impl FoldError {
    fn storage(self) -> StorageError {
        match self {
            Self::Interrupted(error) => error.into(),
            Self::Storage(error) => error,
            Self::NonAdvancingMerge { kind, .. } => StorageError::Invalid(match kind {
                FoldKind::Changes => {
                    "changes() cannot advance past equal float and histogram timestamps"
                }
                FoldKind::Resets => {
                    "resets() cannot advance past equal float and histogram timestamps"
                }
                _ => unreachable!("mixed merge consumer"),
            }),
        }
    }
}

#[derive(Default)]
pub(crate) struct SelectedEndpoint {
    value: Option<OwnedValue>,
    time: Option<i64>,
    samples: Option<crate::statistics::OwnedSamples>,
}

impl SelectedEndpoint {
    pub(crate) fn update(
        &mut self,
        kind: FoldKind,
        sample: SampleRef<'_>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), Interrupted> {
        let is_float = matches!(sample.value, SampleValueRef::Float(_));
        let was_float = matches!(self.value, Some(OwnedValue::Float(_)));
        let same_time = self.time == Some(sample.time_ms);
        // The reference chooses a histogram when both types have the selected timestamp.
        let replace = match kind {
            FoldKind::First => self.time.is_none() || (same_time && !is_float && was_float),
            FoldKind::Last => !same_time || !is_float || was_float,
            _ => unreachable!("first or last endpoint"),
        };
        if replace {
            let value = OwnedValue::copy_from_checked(
                sample.value,
                control,
                account,
                MemoryKind::Workspace,
            )?;
            if let Some(samples) = self
                .samples
                .as_mut()
                .filter(|s| is_float && was_float && s.accounting().same_query(account))
            {
                // Both scalar values are live until the replacement succeeds.
                samples.resize(2);
                self.value = Some(value);
                samples.resize(1);
            } else {
                let parts = crate::statistics::ValueParts::new(value, account);
                self.value = Some(parts.value);
                self.samples = parts.float_samples;
            }
            self.time = Some(sample.time_ms);
        }
        Ok(())
    }
    #[cfg(any(test, feature = "qualification"))]
    pub(crate) fn update_unchecked(
        &mut self,
        kind: FoldKind,
        sample: SampleRef<'_>,
        row: &crate::streaming::Row,
    ) -> Result<(), Interrupted> {
        let account = row.account;
        let is_float = matches!(sample.value, SampleValueRef::Float(_));
        let was_float = matches!(self.value, Some(OwnedValue::Float(_)));
        let same_time = self.time == Some(sample.time_ms);
        let replace = match kind {
            FoldKind::First => self.time.is_none() || (same_time && !is_float && was_float),
            FoldKind::Last => !same_time || !is_float || was_float,
            _ => unreachable!("first or last endpoint"),
        };
        if replace {
            let value = OwnedValue::copy_from_streaming(sample.value, row, MemoryKind::Workspace)?;
            if let Some(samples) = self
                .samples
                .as_mut()
                .filter(|s| is_float && was_float && s.accounting().same_query(account))
            {
                samples.resize(2);
                self.value = Some(value);
                samples.resize(1);
            } else {
                let parts = crate::statistics::ValueParts::new(value, account);
                self.value = Some(parts.value);
                self.samples = parts.float_samples;
            }
            self.time = Some(sample.time_ms);
        }
        Ok(())
    }
}

/// One owned window accumulator; None from finish_pass requests native replay.
pub(crate) struct FoldStep {
    selected: SelectedEndpoint,
    extrema_samples: Option<crate::statistics::OwnedSamples>,
    kind: FoldKind,
    start_timestamps: bool,
    count: u64,
    changes: i64,
    previous: Option<Previous>,
    float: Option<(f64, i64)>,
    float_last: Option<i64>,
    histogram_last: Option<i64>,
    first_time: Option<i64>,
    numerical: Option<NumericalFold>,
    native_pass: bool,
    native: Option<NativeFold>,
    native_error: Option<HistogramError>,
}
impl FoldStep {
    pub(crate) fn new(kind: FoldKind, start_timestamps: bool) -> Self {
        Self {
            selected: SelectedEndpoint::default(),
            extrema_samples: None,
            kind,
            start_timestamps,
            count: 0,
            changes: 0,
            previous: None,
            float: None,
            float_last: None,
            histogram_last: None,
            first_time: None,
            numerical: NumericalFold::new(kind),
            native_pass: false,
            native: None,
            native_error: None,
        }
    }

    #[cfg(any(test, feature = "qualification"))]
    pub(crate) fn replace_transition_anchor(
        &mut self,
        sample: SampleRef<'_>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), Interrupted> {
        debug_assert!(self.kind.previous() && self.count == 0);
        // Only the latest predecessor can pair with the first in-range sample.
        self.previous = None;
        self.previous = Some(Previous::copy(
            sample,
            self.kind == FoldKind::Resets && self.start_timestamps,
            control,
            account,
            None,
        )?);
        Ok(())
    }

    #[cfg(any(test, feature = "qualification"))]
    pub(crate) fn replace_transition_anchor_unchecked(
        &mut self,
        sample: SampleRef<'_>,
        row: &crate::streaming::Row,
    ) -> Result<(), Interrupted> {
        debug_assert!(self.kind.previous() && self.count == 0);
        self.previous = None;
        self.previous = Some(Previous::copy_unchecked(
            sample,
            self.kind == FoldKind::Resets && self.start_timestamps,
            row,
            None,
        )?);
        Ok(())
    }

    #[cfg(any(test, feature = "qualification"))]
    pub(crate) fn receive_unchecked(
        &mut self,
        sample: SampleRef<'_>,
        row: &crate::streaming::Row,
    ) -> Result<(), FoldError> {
        use FoldKind::*;
        if sample.value.is_stale() {
            return Ok(());
        }
        if self.native_pass {
            return self.receive_native_unchecked(sample.value, row);
        }
        let kind = self.kind;
        let is_float = matches!(sample.value, SampleValueRef::Float(_));
        let other_last = if is_float {
            self.histogram_last
        } else {
            self.float_last
        };
        if kind.previous() && other_last == Some(sample.time_ms) {
            return Err(FoldError::NonAdvancingMerge {
                kind,
                time_ms: sample.time_ms,
            });
        }
        self.count += 1;
        self.first_time.get_or_insert(sample.time_ms);
        if let SampleValueRef::Float(value) = sample.value {
            self.float_last = Some(sample.time_ms);
            if let Some(numerical) = &mut self.numerical {
                numerical.add(value);
            }
            if kind.extrema() {
                let replace = self
                    .float
                    .is_none_or(|(old, _)| kind.replaces_extremum(old, value));
                if replace {
                    self.float = Some((value, sample.time_ms));
                    if self.extrema_samples.is_none() {
                        self.extrema_samples =
                            crate::statistics::hold_float(row.account, sample.value);
                    }
                }
            }
        } else {
            self.histogram_last = Some(sample.time_ms);
        }
        if matches!(kind, First | Last) {
            self.selected.update_unchecked(kind, sample, row)?;
        }
        if kind.previous()
            && Previous::advance_unchecked(
                &mut self.previous,
                sample,
                kind,
                self.start_timestamps,
                row,
            )?
        {
            self.changes = self.changes.wrapping_add(1);
        }
        Ok(())
    }

    pub(crate) fn receive(
        &mut self,
        sample: SampleRef<'_>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), FoldError> {
        use FoldKind::*;
        control.check_cancelled()?;
        if sample.value.is_stale() {
            return Ok(());
        }
        if self.native_pass {
            return self.receive_native(sample.value, control, account);
        }
        let kind = self.kind;
        let is_float = matches!(sample.value, SampleValueRef::Float(_));
        let other_last = if is_float {
            self.histogram_last
        } else {
            self.float_last
        };
        if kind.previous() && other_last == Some(sample.time_ms) {
            // Approved11.A: the source's two-head merge has no equal-time branch.
            return Err(FoldError::NonAdvancingMerge {
                kind,
                time_ms: sample.time_ms,
            });
        }
        self.count += 1;
        self.first_time.get_or_insert(sample.time_ms);
        if let SampleValueRef::Float(value) = sample.value {
            self.float_last = Some(sample.time_ms);
            if let Some(numerical) = &mut self.numerical {
                numerical.add(value);
            }
            if kind.extrema() {
                let replace = self
                    .float
                    .is_none_or(|(old, _)| kind.replaces_extremum(old, value));
                if replace {
                    self.float = Some((value, sample.time_ms));
                    if self.extrema_samples.is_none() {
                        self.extrema_samples = crate::statistics::hold_float(account, sample.value);
                    }
                }
            }
        } else {
            self.histogram_last = Some(sample.time_ms);
        }
        if matches!(kind, First | Last) {
            self.selected.update(kind, sample, control, account)?;
        }
        if kind.previous()
            && Previous::advance(
                &mut self.previous,
                sample,
                kind,
                self.start_timestamps,
                control,
                account,
            )?
        {
            self.changes = self.changes.wrapping_add(1);
        }
        Ok(())
    }

    #[cfg(any(test, feature = "qualification"))]
    fn receive_native_unchecked(
        &mut self,
        value: SampleValueRef<'_>,
        row: &crate::streaming::Row,
    ) -> Result<(), FoldError> {
        if self.native_error.is_some() {
            return Ok(());
        }
        let Some(native) = &mut self.native else {
            self.native = Some(NativeFold::new(
                self.kind,
                retain_histogram_unchecked(value, row)?,
            ));
            return Ok(());
        };
        let converted;
        let value = match value {
            SampleValueRef::FloatHistogram(value) => value,
            SampleValueRef::IntegerHistogram(_) => {
                converted = retain_histogram_unchecked(value, row)?;
                converted.as_ref()
            }
            SampleValueRef::Float(_) => unreachable!("classified histogram window"),
        };
        match native.add_unchecked(value, row) {
            Ok(()) => Ok(()),
            Err(HistogramEvaluationError::Arithmetic(error)) => {
                self.native_error = Some(error);
                Ok(())
            }
            Err(HistogramEvaluationError::Interrupted(error)) => Err(error.into()),
            Err(HistogramEvaluationError::Source(error)) => Err(FoldError::Storage(error)),
        }
    }

    fn receive_native(
        &mut self,
        value: SampleValueRef<'_>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), FoldError> {
        if self.native_error.is_some() {
            return Ok(());
        }
        let Some(native) = &mut self.native else {
            self.native = Some(NativeFold::new(
                self.kind,
                retain_histogram(value, control, account)?,
            ));
            return Ok(());
        };
        let converted;
        let value = match value {
            SampleValueRef::FloatHistogram(value) => value,
            SampleValueRef::IntegerHistogram(_) => {
                converted = retain_histogram(value, control, account)?;
                converted.as_ref()
            }
            SampleValueRef::Float(_) => unreachable!("classified histogram window"),
        };
        match native.add(value, control, account) {
            Ok(()) => Ok(()),
            Err(HistogramEvaluationError::Arithmetic(error)) => {
                self.native_error = Some(error);
                Ok(())
            }
            Err(HistogramEvaluationError::Interrupted(error)) => Err(error.into()),
            Err(HistogramEvaluationError::Source(error)) => Err(FoldError::Storage(error)),
        }
    }

    pub(crate) fn finish_pass(
        &mut self,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Option<FoldResult>, FoldError> {
        use FoldKind::*;
        let kind = self.kind;
        let mixed = self.float_last.is_some() && self.histogram_last.is_some();
        if self.native_pass {
            let result = match self.native_error.take() {
                Some(error) => Err(HistogramEvaluationError::Arithmetic(error)),
                None => self
                    .native
                    .take()
                    .expect("nonempty histogram window")
                    .finish(control, account),
            };
            return Ok(Some(match result {
                Ok(result) => result,
                Err(HistogramEvaluationError::Arithmetic(HistogramError::IncompatibleSchema)) => {
                    FoldResult {
                        float_samples: None,
                        progress: None,
                        value: None,
                        nonempty: true,
                        annotations: [Some(AnnotationKind::MixedExponentialCustomHistograms), None],
                    }
                }
                Err(HistogramEvaluationError::Arithmetic(error)) => {
                    return Err(HistogramWork::new(control, account)
                        .source(format_args!("{error}"), false)
                        .into());
                }
                Err(HistogramEvaluationError::Interrupted(error)) => return Err(error.into()),
                Err(HistogramEvaluationError::Source(error)) => {
                    return Err(FoldError::Storage(error));
                }
            }));
        }
        if matches!(kind, Sum | Avg) && self.histogram_last.is_some() {
            if mixed {
                return Ok(Some(FoldResult {
                    float_samples: None,
                    progress: None,
                    value: None,
                    nonempty: true,
                    annotations: [Some(AnnotationKind::MixedFloatsHistograms), None],
                }));
            }
            // Complete membership precedes native arithmetic and its diagnostics.
            self.native_pass = true;
            return Ok(None);
        }
        let value = if self.count == 0 {
            None
        } else {
            match kind {
                Count => Some(OwnedValue::Float(self.count as f64)),
                Present => Some(OwnedValue::Float(1.0)),
                First | Last => self.selected.value.take(),
                Min | Max => self.float.map(|(value, _)| OwnedValue::Float(value)),
                Sum | Avg | Stdvar | Stddev => self.float_last.map(|_| {
                    OwnedValue::Float(
                        self.numerical
                            .take()
                            .expect("numerical fold state")
                            .finish(kind),
                    )
                }),
                TsMin | TsMax => self
                    .float
                    .map(|(_, time)| OwnedValue::Float(time as f64 / 1000.0)),
                TsFirst => Some(OwnedValue::Float(
                    self.first_time.expect("nonempty range") as f64 / 1000.0,
                )),
                TsLast => Some(OwnedValue::Float(last_timestamp_seconds(
                    self.float_last,
                    self.histogram_last,
                ))),
                Changes | Resets => Some(OwnedValue::Float(self.changes as f64)),
            }
        };
        let float_samples = if matches!(kind, First | Last) {
            self.selected.samples.take()
        } else {
            value
                .as_ref()
                .and_then(|value| crate::statistics::hold_float(account, value.as_ref()))
        };
        Ok(Some(FoldResult {
            float_samples,
            progress: None,
            value,
            nonempty: self.count != 0,
            annotations: [
                (mixed && (kind.extrema() || kind.variance()))
                    .then_some(AnnotationKind::HistogramIgnoredInMixedRange),
                None,
            ],
        }))
    }
}

fn present<S: Series>(
    series: &S,
    bounds: Option<TimeBounds>,
    window: MatrixWindow,
    control: &Control,
    account: &QueryAccounting,
) -> Result<FoldResult, StorageError> {
    let acquisition = crate::matrix_reader::probe::<_, StorageError>(
        series,
        bounds,
        window,
        control,
        account,
        crate::matrix_reader::ignore_sample::<StorageError>,
    )?;
    let acquisition = if acquisition.populated && acquisition.histograms_allocated {
        crate::matrix_reader::consume::<_, StorageError>(
            series,
            bounds,
            window.with_progress(Some(acquisition.progress)),
            control,
            account,
            crate::matrix_reader::ignore_sample::<StorageError>,
        )?
    } else {
        account.samples_read(acquisition.progress.sample_units);
        acquisition
    };
    // Completed acquisition proves presence; retain the ordinary result's sample lease.
    let mut step = FoldStep::new(FoldKind::Present, false);
    step.count = u64::from(acquisition.populated);
    let mut result = step
        .finish_pass(control, account)
        .map_err(FoldError::storage)?
        .expect("presence does not require native arithmetic");
    result.progress = Some(acquisition.progress);
    Ok(result)
}

/// Complete an already validated Count acquisition without probing the Float window again.
pub(crate) fn finish_count<S: Series>(
    series: &S,
    bounds: Option<TimeBounds>,
    window: MatrixWindow,
    acquisition: crate::matrix_reader::Acquisition,
    control: &Control,
    account: &QueryAccounting,
) -> Result<FoldResult, StorageError> {
    let mut step = FoldStep::new(FoldKind::Count, false);
    let progress = if acquisition.populated && acquisition.histograms_allocated {
        crate::matrix_reader::consume::<_, StorageError>(
            series,
            bounds,
            window.with_progress(Some(acquisition.progress)),
            control,
            account,
            |sample| {
                step.receive(sample, control, account)
                    .map_err(FoldError::storage)
            },
        )?
        .progress
    } else {
        step.count = acquisition.progress.sample_units;
        account.samples_read(acquisition.progress.sample_units);
        acquisition.progress
    };
    let mut result = step
        .finish_pass(control, account)
        .map_err(FoldError::storage)?
        .expect("Count completes in one pass");
    result.progress = Some(progress);
    Ok(result)
}

pub(crate) fn fold<S: Series>(
    series: &S,
    bounds: impl Into<Option<TimeBounds>>,
    kind: FoldKind,
    mut options: FoldOptions,
    control: &Control,
    account: &QueryAccounting,
) -> Result<FoldResult, StorageError> {
    let bounds = bounds.into();
    if kind == FoldKind::Present
        && options.anchor_start_ms.is_none()
        && let Some(window) = options
            .matrix
            .filter(|window| window.can_reuse_acquisition(bounds))
    {
        return present(series, bounds, window, control, account);
    }
    if kind == FoldKind::Count
        && options.anchor_start_ms.is_none()
        && let Some(window) = options
            .matrix
            .filter(|window| window.can_reuse_acquisition(bounds))
    {
        let acquisition = crate::matrix_reader::probe::<_, StorageError>(
            series,
            bounds,
            window,
            control,
            account,
            crate::matrix_reader::ignore_sample::<StorageError>,
        )?;
        return finish_count(series, bounds, window, acquisition, control, account);
    }
    let mut anchor = None::<(i64, bool, u64)>;
    let mut full_nonempty = false;
    if let Some(start_ms) = options.anchor_start_ms {
        let mut found = false;
        let mut position = 0;
        let progress = scan_matrix::<_, StorageError>(
            series,
            bounds,
            options.matrix,
            control,
            account,
            |sample| {
                control.check_cancelled()?;
                account.work(1);
                full_nonempty = true;
                if sample.time_ms > start_ms {
                    found = true;
                } else {
                    let is_float = matches!(sample.value, SampleValueRef::Float(_));
                    if anchor.is_none_or(|(time, prior_float, _)| {
                        sample.time_ms > time
                            || sample.time_ms == time && (is_float || !prior_float)
                    }) {
                        anchor = Some((sample.time_ms, is_float, position));
                    }
                }
                position += 1;
                Ok(())
            },
        )?;
        if !found {
            return Ok(FoldResult {
                float_samples: None,
                progress,
                value: None,
                nonempty: full_nonempty,
                annotations: [None, None],
            });
        }
        options.matrix = options.matrix.map(|window| window.with_progress(progress));
    }
    let mut step = FoldStep::new(kind, options.start_timestamps);
    let reuse_initial_fold = matches!(
        kind,
        FoldKind::Sum
            | FoldKind::Avg
            | FoldKind::Min
            | FoldKind::Max
            | FoldKind::Stdvar
            | FoldKind::Stddev
            | FoldKind::First
            | FoldKind::Last
            | FoldKind::Changes
    ) && options.anchor_start_ms.is_none()
        && options
            .matrix
            .is_some_and(|window| window.can_reuse_acquisition(bounds));
    loop {
        let mut position = 0u64;
        let progress = if reuse_initial_fold && !step.native_pass {
            let window = options.matrix.expect("certified fold window");
            let acquisition = crate::matrix_reader::probe::<_, StorageError>(
                series,
                bounds,
                window,
                control,
                account,
                |sample| {
                    step.receive(sample, control, account)
                        .map_err(FoldError::storage)
                },
            )?;
            let progress = if acquisition.populated && acquisition.histograms_allocated {
                crate::matrix_reader::consume::<_, StorageError>(
                    series,
                    bounds,
                    window.with_progress(Some(acquisition.progress)),
                    control,
                    account,
                    crate::matrix_reader::ignore_sample::<StorageError>,
                )?
                .progress
            } else {
                account.samples_read(acquisition.progress.sample_units);
                acquisition.progress
            };
            Some(progress)
        } else {
            let visit = |sample: SampleRef<'_>| {
                control.check_cancelled()?;
                let include = options.anchor_start_ms.is_none_or(|start_ms| {
                    sample.time_ms > start_ms
                        || anchor.is_some_and(|(_, _, index)| index == position)
                });
                position += 1;
                if include {
                    step.receive(sample, control, account)
                        .map_err(FoldError::storage)?;
                }
                Ok(())
            };
            scan_matrix::<_, StorageError>(series, bounds, options.matrix, control, account, visit)?
        };
        if let Some(mut result) = step
            .finish_pass(control, account)
            .map_err(FoldError::storage)?
        {
            result.progress = progress;
            if options.anchor_start_ms.is_some() {
                result.nonempty = full_nonempty;
            }
            return Ok(result);
        }
        options.matrix = options.matrix.map(|window| window.with_progress(progress));
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    fn selected_float_bits(value: Option<&OwnedValue>) -> Option<u64> {
        value.map(|value| {
            let OwnedValue::Float(value) = value else {
                panic!("selected Float fixture")
            };
            value.to_bits()
        })
    }

    #[test]
    fn previous_float_owners_preserve_complete_results() {
        let mut guarded = Vec::new();
        for page in [1, 17, 1024] {
            for kind in [FoldKind::Changes, FoldKind::Resets] {
                for start_timestamps in [false, true] {
                    for matrix in [false, true] {
                        for count in [0, 1, 2, 64, 4096] {
                            let account = EngineAccounting::default().query();
                            let control = Control::default();
                            let source = GeneratedSeries::new(count, page, average_pair);
                            let end_ms = count.max(1) as i64 * 1000;
                            let bounds = TimeBounds {
                                start_ms: 1,
                                end_ms,
                            };
                            let (result, owners) = crate::test_storage::observe_sample_owners(
                                &account,
                                &control,
                                false,
                                || {
                                    fold(
                                        &source,
                                        bounds,
                                        kind,
                                        FoldOptions {
                                            start_timestamps,
                                            anchor_start_ms: None,
                                            matrix: matrix.then_some(MatrixWindow {
                                                first_end_ms: end_ms,
                                                end_ms,
                                                range_ms: end_ms,
                                                buffer_ms: None,
                                                step_ms: 0,
                                                data_bounds: bounds,
                                                statistics: false,
                                                reduce_delta: true,
                                                resume: None,
                                            }),
                                        },
                                        &control,
                                        &account,
                                    )
                                },
                            );
                            let output = result.unwrap();
                            let expected = (count != 0).then(|| {
                                let value = if kind == FoldKind::Changes {
                                    (count - 1) as f64
                                } else {
                                    0.0
                                };
                                value.to_bits()
                            });
                            assert_eq!(selected_float_bits(output.value.as_ref()), expected);
                            assert!(output.annotations.iter().all(Option::is_none));
                            assert_eq!(output.nonempty, count != 0);
                            assert_eq!(output.progress.is_some(), matrix);
                            if let Some(progress) = output.progress {
                                assert_eq!(progress.sample_units, count as u64);
                            }
                            assert_eq!(
                                account.snapshot().statistics.samples.samples_read,
                                count as u64
                            );
                            assert_eq!(
                                account.snapshot().statistics.samples.peak_samples,
                                if count == 0 { 0 } else { 2 }
                            );
                            assert_eq!(account.current_samples(), u64::from(count != 0));
                            assert_eq!(source.counters.active.load(Ordering::Relaxed), 0);
                            assert_eq!(
                                source.counters.opened.load(Ordering::Relaxed),
                                source.counters.closed.load(Ordering::Relaxed)
                            );
                            drop(output);
                            assert_eq!(account.current_samples(), 0);
                            let observed = account.snapshot();
                            observed.assert_memory_released();
                            println!(
                                "previous owner outcome page={page} kind={kind:?} start={start_timestamps} matrix={matrix} count={count} fold_bytes={} observations={observed:?}",
                                std::mem::size_of::<FoldStep>()
                            );
                            guarded.push((
                                count,
                                page,
                                kind,
                                start_timestamps,
                                matrix,
                                owners.created,
                            ));
                        }
                    }
                }
            }
        }
        assert_eq!(guarded.len(), 120);
        println!("previous owners complete120-values-annotations-progress-observations-release");
        for (count, page, kind, start, matrix, created) in guarded {
            assert_eq!(
                created,
                if count == 0 { 0 } else { 2 },
                "repeated Float predecessor ownership: count={count} page={page} kind={kind:?} start={start} matrix={matrix}"
            );
        }
    }

    #[test]
    fn previous_copy_keeps_control_and_allocation_phases() {
        for kind in [FoldKind::Changes, FoldKind::Resets] {
            for budget in [1, 8192] {
                let account = EngineAccounting::default().query();
                let control = Control::default();
                let mut step = FoldStep::new(kind, false);
                step.receive(average_pair(0).as_ref(), &control, &account)
                    .unwrap();
                assert_eq!(
                    account.snapshot().memory[MemoryKind::Workspace as usize].peak,
                    0
                );
                let native = large_native_sample(1);
                let (result, owners) =
                    crate::test_storage::observe_sample_owners(&account, &control, false, || {
                        crate::test_storage::interrupt_after_work(
                            &account,
                            &control,
                            budget,
                            || step.receive(native.as_ref(), &control, &account),
                        )
                    });
                assert_eq!(result, Err(FoldError::Interrupted(Interrupted::Cancelled)));
                let previous = step.previous.as_ref().unwrap();
                assert_eq!(
                    selected_float_bits(Some(&previous.value)),
                    Some(1.0f64.to_bits())
                );
                assert_eq!((previous.time_ms, previous.start_time_ms), (1000, 0));
                assert_eq!(account.current_samples(), 1);
                assert_eq!(account.snapshot().statistics.samples.peak_samples, 1);
                assert_eq!((owners.created, owners.released), (0, 0));
                let workspace = account.snapshot().memory[MemoryKind::Workspace as usize];
                assert_eq!(workspace.current, 0);
                if budget == 8192 {
                    assert!(workspace.peak >= (16_384 * std::mem::size_of::<f64>()) as u64);
                }
                account.snapshot().assert_memory_released();
                drop(step);
                assert_eq!(account.current_samples(), 0);
                account.snapshot().assert_memory_released();
            }

            let account = EngineAccounting::default().query();
            let control = Control::default();
            let mut step = FoldStep::new(kind, false);
            step.receive(average_pair(0).as_ref(), &control, &account)
                .unwrap();
            let result = crate::test_storage::interrupt_after_work(&account, &control, 1, || {
                step.receive(average_pair(1).as_ref(), &control, &account)
            });
            assert_eq!(result, Ok(()));
            assert_eq!(control.check(), Err(Interrupted::Cancelled));
            let previous = step.previous.as_ref().unwrap();
            assert_eq!(
                selected_float_bits(Some(&previous.value)),
                Some(2.0f64.to_bits())
            );
            assert_eq!((previous.time_ms, previous.start_time_ms), (2000, 0));
            assert_eq!(step.changes, i64::from(kind == FoldKind::Changes));
            assert_eq!(account.current_samples(), 1);
            assert_eq!(account.snapshot().statistics.samples.peak_samples, 2);
            drop(step);
            assert_eq!(account.current_samples(), 0);
            account.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn previous_float_owners_follow_query_state_and_keep_output() {
        let mut guarded = Vec::new();
        for kind in [FoldKind::Changes, FoldKind::Resets] {
            let engine = EngineAccounting::default();
            let a = engine.query();
            let alias_a = a.clone();
            let b = engine.query();
            let alias_b = b.clone();
            let control = Control::default();
            let mut step = FoldStep::new(kind, false);
            step.receive(average_pair(0).as_ref(), &control, &a)
                .unwrap();
            let (result, cloned_a) =
                crate::test_storage::observe_sample_owners(&a, &control, false, || {
                    step.receive(average_pair(1).as_ref(), &control, &alias_a)
                });
            result.unwrap();
            assert_eq!((a.current_samples(), b.current_samples()), (1, 0));
            let (result, switched_b) =
                crate::test_storage::observe_sample_owners(&b, &control, false, || {
                    step.receive(average_pair(2).as_ref(), &control, &b)
                });
            result.unwrap();
            assert_eq!((a.current_samples(), b.current_samples()), (0, 1));
            let (result, cloned_b) =
                crate::test_storage::observe_sample_owners(&b, &control, false, || {
                    step.receive(average_pair(3).as_ref(), &control, &alias_b)
                });
            result.unwrap();
            assert_eq!((a.current_samples(), b.current_samples()), (0, 1));
            step.receive(average_pair(4).as_ref(), &control, &a)
                .unwrap();
            assert_eq!((a.current_samples(), b.current_samples()), (1, 0));
            assert_eq!(step.previous.as_ref().unwrap().time_ms, 5000);
            let expected = if kind == FoldKind::Changes {
                4.0f64
            } else {
                0.0
            };
            let output = step.finish_pass(&control, &a).unwrap().unwrap();
            assert_eq!(
                selected_float_bits(output.value.as_ref()),
                Some(expected.to_bits())
            );
            assert!(output.annotations.iter().all(Option::is_none));
            assert!(output.nonempty);
            assert_eq!((a.current_samples(), b.current_samples()), (2, 0));
            step.receive(average_pair(5).as_ref(), &control, &a)
                .unwrap();
            assert_eq!(step.previous.as_ref().unwrap().time_ms, 6000);
            assert_eq!(step.changes, if kind == FoldKind::Changes { 5 } else { 0 });
            assert_eq!(
                selected_float_bits(output.value.as_ref()),
                Some(expected.to_bits())
            );
            assert_eq!((a.current_samples(), b.current_samples()), (2, 0));
            assert_eq!(a.snapshot().statistics.samples.peak_samples, 3);
            assert_eq!(b.snapshot().statistics.samples.peak_samples, 2);
            drop(step);
            assert_eq!((a.current_samples(), b.current_samples()), (1, 0));
            assert_eq!(
                selected_float_bits(output.value.as_ref()),
                Some(expected.to_bits())
            );
            drop(output);
            assert_eq!((a.current_samples(), b.current_samples()), (0, 0));
            a.snapshot().assert_memory_released();
            b.snapshot().assert_memory_released();
            println!(
                "previous affinity complete kind={kind:?} cloned_a={cloned_a:?} cloned_b={cloned_b:?}"
            );
            guarded.push((kind, cloned_a.created, cloned_b.created, switched_b.created));
        }
        for (kind, cloned_a, cloned_b, switched_b) in guarded {
            assert_eq!(switched_b, 1);
            assert_eq!(
                cloned_a, 0,
                "cloned A constructed a new predecessor owner for {kind:?}"
            );
            assert_eq!(
                cloned_b, 0,
                "cloned B constructed a new predecessor owner for {kind:?}"
            );
        }
    }

    #[test]
    fn previous_float_owners_preserve_special_values_and_saturation() {
        let nan = f64::from_bits(0x7ff8_0000_0000_1234);
        let other_nan = f64::from_bits(0x7ff8_0000_0000_4321);
        for kind in [FoldKind::Changes, FoldKind::Resets] {
            for start_timestamps in [false, true] {
                for (first, last, changed, reset) in [
                    (-0.0, 0.0, false, false),
                    (nan, other_nan, false, false),
                    (1.0, nan, true, false),
                    (nan, 1.0, true, false),
                    (f64::INFINITY, f64::NEG_INFINITY, true, true),
                    (f64::NEG_INFINITY, f64::INFINITY, true, false),
                ] {
                    let account = EngineAccounting::default().query();
                    let control = Control::default();
                    let mut step = FoldStep::new(kind, start_timestamps);
                    for (time_ms, start_time_ms, value) in [
                        (1000, 100, first),
                        (2000, 1500, last),
                        (3000, 2500, f64::from_bits(crate::value::STALE_NAN_BITS)),
                    ] {
                        step.receive(
                            SampleRef {
                                time_ms,
                                start_time_ms,
                                value: SampleValueRef::Float(value),
                            },
                            &control,
                            &account,
                        )
                        .unwrap();
                    }
                    let previous = step.previous.as_ref().unwrap();
                    assert_eq!(
                        selected_float_bits(Some(&previous.value)),
                        Some(last.to_bits())
                    );
                    assert_eq!(previous.time_ms, 2000);
                    assert_eq!(
                        previous.start_time_ms,
                        if kind == FoldKind::Resets && start_timestamps {
                            1500
                        } else {
                            0
                        }
                    );
                    assert_eq!(step.count, 2);
                    let expected = if kind == FoldKind::Changes {
                        changed
                    } else {
                        reset || start_timestamps
                    };
                    let output = step.finish_pass(&control, &account).unwrap().unwrap();
                    assert_eq!(
                        selected_float_bits(output.value.as_ref()),
                        Some(f64::from(u8::from(expected)).to_bits())
                    );
                    assert!(output.annotations.iter().all(Option::is_none));
                    assert!(output.nonempty);
                    assert_eq!(account.current_samples(), 2);
                    assert_eq!(account.snapshot().statistics.samples.peak_samples, 2);
                    drop(step);
                    assert_eq!(account.current_samples(), 1);
                    drop(output);
                    assert_eq!(account.current_samples(), 0);
                    account.snapshot().assert_memory_released();
                }
            }

            let account = EngineAccounting::default().query();
            let control = Control::default();
            let held = crate::statistics::OwnedSamples::new(&account, u64::MAX - 1);
            let mut step = FoldStep::new(kind, false);
            step.receive(average_pair(0).as_ref(), &control, &account)
                .unwrap();
            assert_eq!(account.current_samples(), u64::MAX);
            assert!(!account.snapshot().counter_overflowed);
            step.receive(average_pair(1).as_ref(), &control, &account)
                .unwrap();
            assert_eq!(account.current_samples(), u64::MAX - 1);
            assert_eq!(account.snapshot().statistics.samples.peak_samples, u64::MAX);
            assert!(account.snapshot().counter_overflowed);
            assert_eq!(
                selected_float_bits(Some(&step.previous.as_ref().unwrap().value)),
                Some(2.0f64.to_bits())
            );
            drop((step, held));
            assert_eq!(account.current_samples(), 0);
            account.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn last_float_owners_preserve_complete_results_before_acquisition_guard() {
        let mut guarded = Vec::new();
        for page in [1, 17, 1024] {
            for kind in [FoldKind::First, FoldKind::Last] {
                for start_timestamps in [false, true] {
                    for matrix in [false, true] {
                        for count in [0, 1, 2, 64, 4096] {
                            let account = EngineAccounting::default().query();
                            let control = Control::default();
                            let source = GeneratedSeries::new(count, page, average_pair);
                            let end_ms = count.max(1) as i64 * 1000;
                            let bounds = TimeBounds {
                                start_ms: 1,
                                end_ms,
                            };
                            let (result, owners) = crate::test_storage::observe_sample_owners(
                                &account,
                                &control,
                                false,
                                || {
                                    fold(
                                        &source,
                                        bounds,
                                        kind,
                                        FoldOptions {
                                            start_timestamps,
                                            anchor_start_ms: None,
                                            matrix: matrix.then_some(MatrixWindow {
                                                first_end_ms: end_ms,
                                                end_ms,
                                                range_ms: end_ms,
                                                buffer_ms: None,
                                                step_ms: 0,
                                                data_bounds: bounds,
                                                statistics: false,
                                                reduce_delta: true,
                                                resume: None,
                                            }),
                                        },
                                        &control,
                                        &account,
                                    )
                                },
                            );
                            let output = result.unwrap();
                            let expected = (count != 0).then(|| {
                                if kind == FoldKind::First {
                                    1.0f64.to_bits()
                                } else {
                                    (count as f64).to_bits()
                                }
                            });
                            assert_eq!(selected_float_bits(output.value.as_ref()), expected);
                            assert!(output.annotations.iter().all(Option::is_none));
                            assert_eq!(output.nonempty, count != 0);
                            assert_eq!(output.progress.is_some(), matrix);
                            if let Some(progress) = output.progress {
                                assert_eq!(progress.sample_units, count as u64);
                            }
                            assert_eq!(
                                account.snapshot().statistics.samples.samples_read,
                                count as u64
                            );
                            let peak = if kind == FoldKind::First {
                                u64::from(count != 0)
                            } else {
                                count.min(2) as u64
                            };
                            assert_eq!(account.snapshot().statistics.samples.peak_samples, peak);
                            assert_eq!(account.current_samples(), u64::from(count != 0));
                            assert_eq!(source.counters.active.load(Ordering::Relaxed), 0);
                            assert_eq!(
                                source.counters.opened.load(Ordering::Relaxed),
                                source.counters.closed.load(Ordering::Relaxed)
                            );
                            drop(output);
                            assert_eq!(account.current_samples(), 0);
                            let observed = account.snapshot();
                            observed.assert_memory_released();
                            println!(
                                "last owner outcome page={page} kind={kind:?} start={start_timestamps} matrix={matrix} count={count} fold_bytes={} observations={observed:?}",
                                std::mem::size_of::<FoldStep>()
                            );
                            guarded.push((
                                count,
                                page,
                                kind,
                                start_timestamps,
                                matrix,
                                owners.created,
                            ));
                        }
                    }
                }
            }
        }
        assert_eq!(guarded.len(), 120);
        println!("last owners complete120-values-annotations-progress-observations-release");
        for (count, page, kind, start, matrix, created) in guarded {
            assert_eq!(
                created,
                u64::from(count != 0),
                "repeated selected Float ownership: count={count} page={page} kind={kind:?} start={start} matrix={matrix}"
            );
        }
    }

    #[test]
    fn selected_float_replacement_preserves_checked_copy_control_phases() {
        for budget in [1, 8192] {
            let account = EngineAccounting::default().query();
            let control = Control::default();
            let mut step = FoldStep::new(FoldKind::Last, false);
            step.receive(average_pair(0).as_ref(), &control, &account)
                .unwrap();
            let native = large_native_sample(1);
            let (result, owners) =
                crate::test_storage::observe_sample_owners(&account, &control, false, || {
                    crate::test_storage::interrupt_after_work(&account, &control, budget, || {
                        step.receive(native.as_ref(), &control, &account)
                    })
                });
            assert_eq!(result, Err(FoldError::Interrupted(Interrupted::Cancelled)));
            assert_eq!(
                selected_float_bits(step.selected.value.as_ref()),
                Some(1.0f64.to_bits())
            );
            assert_eq!(step.selected.time, Some(1000));
            assert_eq!(step.selected.samples.as_ref().unwrap().units(), 1);
            assert_eq!(account.current_samples(), 1);
            assert_eq!(account.snapshot().statistics.samples.peak_samples, 1);
            assert_eq!(owners.created, 0);
            assert_eq!(owners.released, 0);
            if budget == 8192 {
                assert!(account.snapshot().memory.iter().any(|kind| kind.peak != 0));
            }
            account.snapshot().assert_memory_released();
            drop(step);
            assert_eq!(account.current_samples(), 0);
            account.snapshot().assert_memory_released();
        }

        let account = EngineAccounting::default().query();
        let control = Control::default();
        let mut step = FoldStep::new(FoldKind::Last, false);
        step.receive(average_pair(0).as_ref(), &control, &account)
            .unwrap();
        let result = crate::test_storage::interrupt_after_work(&account, &control, 1, || {
            step.receive(average_pair(1).as_ref(), &control, &account)
        });
        assert_eq!(result, Ok(()));
        assert_eq!(control.check(), Err(Interrupted::Cancelled));
        assert_eq!(
            selected_float_bits(step.selected.value.as_ref()),
            Some(2.0f64.to_bits())
        );
        assert_eq!(step.selected.time, Some(2000));
        assert_eq!(account.current_samples(), 1);
        assert_eq!(account.snapshot().statistics.samples.peak_samples, 2);
        drop(step);
        assert_eq!(account.current_samples(), 0);
        account.snapshot().assert_memory_released();
    }

    #[test]
    fn last_float_owners_follow_query_state_and_transfer_output() {
        let engine = EngineAccounting::default();
        let a = engine.query();
        let alias_a = a.clone();
        let b = engine.query();
        let alias_b = b.clone();
        let control = Control::default();
        let mut step = FoldStep::new(FoldKind::Last, false);
        step.receive(average_pair(0).as_ref(), &control, &a)
            .unwrap();
        let (result, cloned_a) =
            crate::test_storage::observe_sample_owners(&a, &control, false, || {
                step.receive(average_pair(1).as_ref(), &control, &alias_a)
            });
        result.unwrap();
        assert_eq!((a.current_samples(), b.current_samples()), (1, 0));
        let (result, switched_b) =
            crate::test_storage::observe_sample_owners(&b, &control, false, || {
                step.receive(average_pair(2).as_ref(), &control, &b)
            });
        result.unwrap();
        assert_eq!((a.current_samples(), b.current_samples()), (0, 1));
        assert_eq!(switched_b.created, 1);
        let (result, cloned_b) =
            crate::test_storage::observe_sample_owners(&b, &control, false, || {
                step.receive(average_pair(3).as_ref(), &control, &alias_b)
            });
        result.unwrap();
        assert_eq!((a.current_samples(), b.current_samples()), (0, 1));
        step.receive(average_pair(4).as_ref(), &control, &a)
            .unwrap();
        assert_eq!((a.current_samples(), b.current_samples()), (1, 0));
        assert_eq!(step.selected.time, Some(5000));
        let output = step.finish_pass(&control, &a).unwrap().unwrap();
        assert_eq!(
            selected_float_bits(output.value.as_ref()),
            Some(5.0f64.to_bits())
        );
        assert!(output.annotations.iter().all(Option::is_none));
        drop(step);
        assert_eq!((a.current_samples(), b.current_samples()), (1, 0));
        assert_eq!(a.snapshot().statistics.samples.peak_samples, 2);
        assert_eq!(b.snapshot().statistics.samples.peak_samples, 2);
        drop(output);
        assert_eq!((a.current_samples(), b.current_samples()), (0, 0));
        a.snapshot().assert_memory_released();
        b.snapshot().assert_memory_released();
        println!("last affinity complete cloned_a={cloned_a:?} cloned_b={cloned_b:?}");
        assert_eq!(
            cloned_a.created, 0,
            "cloned A constructed a new selected owner"
        );
        assert_eq!(
            cloned_b.created, 0,
            "cloned B constructed a new selected owner"
        );
    }

    #[test]
    fn selected_float_owners_preserve_special_values_and_saturation() {
        let nan = f64::from_bits(0x7ff8_0000_0000_1234);
        for kind in [FoldKind::First, FoldKind::Last] {
            for (first, last) in [
                (1.0, -0.0),
                (nan, f64::INFINITY),
                (f64::INFINITY, f64::NEG_INFINITY),
                (-0.0, nan),
            ] {
                let account = EngineAccounting::default().query();
                let control = Control::default();
                let mut step = FoldStep::new(kind, false);
                for (time_ms, value) in [
                    (1000, first),
                    (2000, last),
                    (3000, f64::from_bits(crate::value::STALE_NAN_BITS)),
                ] {
                    step.receive(
                        SampleRef {
                            time_ms,
                            start_time_ms: 0,
                            value: SampleValueRef::Float(value),
                        },
                        &control,
                        &account,
                    )
                    .unwrap();
                }
                let (expected, time) = if kind == FoldKind::First {
                    (first, 1000)
                } else {
                    (last, 2000)
                };
                assert_eq!(step.selected.time, Some(time));
                assert_eq!(step.count, 2);
                let output = step.finish_pass(&control, &account).unwrap().unwrap();
                assert_eq!(
                    selected_float_bits(output.value.as_ref()),
                    Some(expected.to_bits())
                );
                assert!(output.annotations.iter().all(Option::is_none));
                assert!(output.nonempty);
                drop(step);
                assert_eq!(account.current_samples(), 1);
                assert_eq!(
                    account.snapshot().statistics.samples.peak_samples,
                    if kind == FoldKind::First { 1 } else { 2 }
                );
                drop(output);
                assert_eq!(account.current_samples(), 0);
                account.snapshot().assert_memory_released();
            }
        }

        let account = EngineAccounting::default().query();
        let control = Control::default();
        let held = crate::statistics::OwnedSamples::new(&account, u64::MAX - 1);
        let mut step = FoldStep::new(FoldKind::Last, false);
        step.receive(average_pair(0).as_ref(), &control, &account)
            .unwrap();
        assert_eq!(account.current_samples(), u64::MAX);
        assert!(!account.snapshot().counter_overflowed);
        step.receive(average_pair(1).as_ref(), &control, &account)
            .unwrap();
        assert_eq!(account.current_samples(), u64::MAX - 1);
        assert_eq!(account.snapshot().statistics.samples.peak_samples, u64::MAX);
        assert!(account.snapshot().counter_overflowed);
        assert_eq!(
            selected_float_bits(step.selected.value.as_ref()),
            Some(2.0f64.to_bits())
        );
        drop((step, held));
        assert_eq!(account.current_samples(), 0);
        account.snapshot().assert_memory_released();
    }

    #[test]
    fn selected_value_replacement_counts_both_initialized_owners() {
        let histogram = crate::histogram::FloatHistogram::default();
        for (first, last, expected) in [
            (SampleValueRef::Float(1.0), SampleValueRef::Float(2.0), 2),
            (
                SampleValueRef::Float(1.0),
                SampleValueRef::FloatHistogram(histogram.as_ref()),
                12,
            ),
            (
                SampleValueRef::FloatHistogram(histogram.as_ref()),
                SampleValueRef::Float(2.0),
                12,
            ),
            (
                SampleValueRef::FloatHistogram(histogram.as_ref()),
                SampleValueRef::FloatHistogram(histogram.as_ref()),
                22,
            ),
        ] {
            let account = crate::accounting::EngineAccounting::default().query();
            let control = Control::default();
            let mut step = FoldStep::new(FoldKind::Last, false);
            for (time, value) in [(1000, first), (2000, last)] {
                step.receive(
                    SampleRef {
                        time_ms: time,
                        start_time_ms: 0,
                        value,
                    },
                    &control,
                    &account,
                )
                .unwrap();
            }
            assert_eq!(account.snapshot().statistics.samples.peak_samples, expected);
            let output = step.finish_pass(&control, &account).unwrap().unwrap();
            drop((output, step));
            assert_eq!(account.current_samples(), 0);
        }
    }

    #[test]
    fn failed_float_predecessor_construction_does_not_raise_sample_peak() {
        let account = crate::accounting::EngineAccounting::default().query();
        let control = Control::default();
        control.cancellation.cancel();
        let outcome = Previous::copy(
            SampleRef {
                time_ms: 1000,
                start_time_ms: 0,
                value: SampleValueRef::Float(1.0),
            },
            false,
            &control,
            &account,
            None,
        );
        assert!(matches!(outcome, Err(Interrupted::Cancelled)));
        assert_eq!(account.snapshot().statistics.samples.peak_samples, 0);
        assert_eq!(account.current_samples(), 0);
    }
    use crate::{
        accounting::{EngineAccounting, MemoryKind},
        histogram::{FloatHistogram, Span},
        storage::{Cancellation, LabelRef, ProviderResources, SampleCursor, SamplePage},
        test_storage::{GeneratedCursor, GeneratedSeries, interrupt_during},
        value::{Sample, SampleValue},
    };
    use std::{cell::RefCell, sync::atomic::Ordering};

    fn average_options() -> FoldOptions {
        FoldOptions {
            start_timestamps: false,
            anchor_start_ms: None,
            matrix: Some(MatrixWindow {
                first_end_ms: 2000,
                end_ms: 2000,
                range_ms: 2000,
                buffer_ms: None,
                step_ms: 0,
                data_bounds: TimeBounds {
                    start_ms: 1,
                    end_ms: 2000,
                },
                statistics: false,
                reduce_delta: true,
                resume: None,
            }),
        }
    }

    fn average_pair(index: usize) -> Sample {
        Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(index as f64 + 1.0),
        }
    }
    fn average_native(index: usize) -> Sample {
        Sample {
            value: SampleValue::FloatHistogram(FloatHistogram {
                count: (index + 1) as f64,
                sum: (index + 1) as f64,
                ..FloatHistogram::default()
            }),
            ..average_pair(index)
        }
    }
    fn average_mixed(index: usize) -> Sample {
        if index == 0 {
            average_pair(index)
        } else {
            average_native(index)
        }
    }
    fn average_stale_histogram(index: usize) -> Sample {
        if index == 0 {
            average_pair(index)
        } else {
            let mut sample = average_native(index);
            let SampleValue::FloatHistogram(histogram) = &mut sample.value else {
                unreachable!()
            };
            histogram.sum = f64::from_bits(crate::value::STALE_NAN_BITS);
            sample
        }
    }

    #[derive(Clone, Copy, Debug, Eq, PartialEq)]
    enum AverageOperation {
        Next(usize, usize),
        Seek(usize, i64),
        Close(usize),
    }
    struct AverageSeries {
        source: GeneratedSeries,
        failure: Option<AverageOperation>,
        cancel_at: Option<AverageOperation>,
        cancellation: Cancellation,
        operations: RefCell<Vec<AverageOperation>>,
    }
    impl AverageSeries {
        fn observe(&self, operation: AverageOperation) -> Result<(), StorageError> {
            self.operations.borrow_mut().push(operation);
            if self.cancel_at == Some(operation) {
                self.cancellation.cancel();
            }
            if self.failure == Some(operation) {
                return Err(StorageError::Provider(
                    b"average operation failed".to_vec().into(),
                ));
            }
            Ok(())
        }
    }
    struct AverageCursor<'a> {
        inner: GeneratedCursor<'a>,
        source: &'a AverageSeries,
        ordinal: usize,
        next_calls: usize,
    }
    impl Series for AverageSeries {
        type Owner = crate::storage::TrackResources;
        type Cursor<'a> = AverageCursor<'a>;
        fn label_count(&self) -> usize {
            0
        }
        fn label(&self, _: usize) -> LabelRef<'_> {
            panic!("unlabelled average fixture")
        }
        fn resources(&self) -> ProviderResources {
            ProviderResources::default()
        }
        fn cursor(
            &self,
            bounds: TimeBounds,
            control: &Control,
        ) -> Result<Self::Cursor<'_>, StorageError> {
            let inner = self.source.cursor(bounds, control)?;
            Ok(AverageCursor {
                inner,
                source: self,
                ordinal: self.source.counters.opened.load(Ordering::Relaxed),
                next_calls: 0,
            })
        }
    }
    impl SampleCursor for AverageCursor<'_> {
        type Owner = crate::storage::TrackResources;
        fn resources(&self) -> ProviderResources {
            self.inner.resources()
        }
        fn max_page_samples(&self) -> usize {
            self.inner.max_page_samples()
        }
        fn seek(&mut self, target: i64, control: &Control) -> Result<(), StorageError> {
            self.source
                .observe(AverageOperation::Seek(self.ordinal, target))?;
            self.inner.seek(target, control)
        }
        fn next(
            &mut self,
            control: &Control,
            resources: &mut ProviderResources,
        ) -> Result<Option<SamplePage<'_>>, StorageError> {
            let call = self.next_calls;
            self.next_calls += 1;
            self.source
                .observe(AverageOperation::Next(self.ordinal, call))?;
            self.inner.next(control, resources)
        }
    }
    impl Drop for AverageCursor<'_> {
        fn drop(&mut self) {
            self.source
                .observe(AverageOperation::Close(self.ordinal))
                .unwrap();
        }
    }
    fn assert_average_closed(source: &GeneratedSeries, account: &QueryAccounting) {
        assert_eq!(
            source.counters.opened.load(Ordering::Relaxed),
            source.counters.closed.load(Ordering::Relaxed)
        );
        assert_eq!(source.counters.active.load(Ordering::Relaxed), 0);
        assert_eq!(account.current_samples(), 0);
        account.snapshot().assert_memory_released();
    }

    #[test]
    fn extrema_acquisition_preserves_results_and_value_order() {
        for kind in [FoldKind::Min, FoldKind::Max] {
            check_fold_complete_acquisition(kind);
            check_entirely_stale_histograms(kind);
            check_extrema_and_changes_acquisition_values(kind);
        }
    }

    // Original Prometheus outcomes for ascending 1..=count inputs, including final sqrt bits.
    fn expected_counter_variance(kind: FoldKind, count: usize) -> f64 {
        let (variance, deviation): (u64, u64) = match count {
            0 => (0, 0),
            1 => (0x0000000000000000, 0x0000000000000000),
            2 => (0x3fd0000000000000, 0x3fe0000000000000),
            128 => (0x4095550000000000, 0x40427982521cb463),
            1024 => (0x40f5555400000000, 0x407279a6b1c2f6a1),
            2048 => (0x4115555500000000, 0x408279a7209ce46c),
            100000 => (0x41c8d5d42aa00000, 0x40dc30e0dc7f1a2d),
            _ => panic!("uncaptured counter extent"),
        };
        f64::from_bits(if kind == FoldKind::Stdvar {
            variance
        } else {
            assert_eq!(kind, FoldKind::Stddev);
            deviation
        })
    }

    #[test]
    fn variance_acquisition_preserves_complete_results() {
        for kind in [FoldKind::Stdvar, FoldKind::Stddev] {
            check_fold_complete_acquisition(kind);
            check_entirely_stale_histograms(kind);
        }
    }

    #[test]
    fn variance_acquisition_failures_and_cancellation_release_owners() {
        for kind in [FoldKind::Stdvar, FoldKind::Stddev] {
            check_fold_acquisition_failures(kind);
            check_fold_acquisition_cancellation(kind);
            check_histogram_consumption_cancellation(kind);
        }
    }

    #[test]
    fn variance_acquisition_keeps_fallback_geometry() {
        for kind in [FoldKind::Stdvar, FoldKind::Stddev] {
            check_wider_fold_bounds(kind);
            check_anchored_fold(kind);
            check_fold_fallbacks(kind);
        }
    }

    #[test]
    fn variance_acquisition_keeps_long_histories_page_bounded() {
        for kind in [FoldKind::Stdvar, FoldKind::Stddev] {
            check_fold_bounded_history(kind);
        }
    }

    fn check_endpoint_value(value: Option<&OwnedValue>, histogram: bool, expected: f64) {
        match (histogram, value) {
            (false, Some(OwnedValue::Float(value))) => {
                assert_eq!(value.to_bits(), expected.to_bits());
            }
            (true, Some(OwnedValue::Histogram(value))) => {
                assert_eq!(value.as_ref().count.to_bits(), expected.to_bits());
                assert_eq!(value.as_ref().sum.to_bits(), expected.to_bits());
            }
            _ => panic!("endpoint output kind"),
        }
    }

    #[test]
    fn endpoint_acquisition_preserves_complete_results() {
        for kind in [FoldKind::First, FoldKind::Last] {
            check_fold_complete_acquisition(kind);
            check_entirely_stale_histograms(kind);
        }
    }

    #[test]
    fn endpoint_acquisition_failures_and_cancellation_release_owners() {
        for kind in [FoldKind::First, FoldKind::Last] {
            check_fold_acquisition_failures(kind);
            check_fold_acquisition_cancellation(kind);
            check_histogram_consumption_cancellation(kind);
        }
    }

    #[test]
    fn endpoint_acquisition_keeps_fallback_geometry() {
        for kind in [FoldKind::First, FoldKind::Last] {
            check_wider_fold_bounds(kind);
            check_anchored_fold(kind);
            check_fold_fallbacks(kind);
        }
    }

    #[test]
    fn endpoint_acquisition_keeps_long_histories_page_bounded() {
        for kind in [FoldKind::First, FoldKind::Last] {
            check_fold_bounded_history(kind);
        }
    }

    #[test]
    fn endpoint_acquisition_discards_partial_native_copies_and_late_failures() {
        fn float_then_large(index: usize) -> Sample {
            if index == 0 {
                average_pair(index)
            } else {
                large_native_sample(index)
            }
        }
        for kind in [FoldKind::First, FoldKind::Last] {
            let account = EngineAccounting::default().query();
            let control = Control::default();
            let sample = if kind == FoldKind::First {
                large_native_sample as fn(usize) -> Sample
            } else {
                float_then_large
            };
            let source = GeneratedSeries::new(2, 1, sample);
            let result = interrupt_during(&account, &control, || {
                fold(
                    &source,
                    TimeBounds {
                        start_ms: 1,
                        end_ms: 2000,
                    },
                    kind,
                    average_options(),
                    &control,
                    &account,
                )
            });
            assert!(matches!(
                result,
                Err(StorageError::Interrupted(Interrupted::Cancelled))
            ));
            assert_eq!(source.counters.opened.load(Ordering::Relaxed), 1);
            assert_eq!(account.snapshot().statistics.samples.samples_read, 0);
            // Page bookkeeping is small; the reserved bucket destination proves copy progress.
            assert!(
                account.snapshot().memory[MemoryKind::Workspace as usize].peak
                    >= (16_384 * std::mem::size_of::<f64>()) as u64
            );
            assert_eq!(
                account.snapshot().statistics.samples.peak_samples,
                u64::from(kind == FoldKind::Last)
            );
            drop(result);
            assert_average_closed(&source, &account);

            let account = EngineAccounting::default().query();
            let control = Control::default();
            let source = AverageSeries {
                source: GeneratedSeries::new(2, 1, average_native),
                failure: Some(AverageOperation::Next(1, 2)),
                cancel_at: None,
                cancellation: control.cancellation.clone(),
                operations: RefCell::new(Vec::new()),
            };
            let result = fold(
                &source,
                TimeBounds {
                    start_ms: 1,
                    end_ms: 2000,
                },
                kind,
                average_options(),
                &control,
                &account,
            );
            assert!(matches!(&result, Err(StorageError::Provider(message))
                if message.as_ref() == b"average operation failed"));
            assert_eq!(account.snapshot().statistics.samples.peak_samples, 11);
            assert_eq!(account.snapshot().statistics.samples.samples_read, 0);
            drop(result);
            assert_average_closed(&source.source, &account);
        }
    }

    #[test]
    fn changes_acquisition_preserves_complete_results_and_special_values() {
        check_fold_complete_acquisition(FoldKind::Changes);
        check_entirely_stale_histograms(FoldKind::Changes);
        check_extrema_and_changes_acquisition_values(FoldKind::Changes);
    }

    #[test]
    fn changes_acquisition_failures_and_cancellation_release_owners() {
        check_fold_acquisition_failures(FoldKind::Changes);
        check_fold_acquisition_cancellation(FoldKind::Changes);
        check_histogram_consumption_cancellation(FoldKind::Changes);
    }

    #[test]
    fn changes_acquisition_keeps_fallback_geometry() {
        check_wider_fold_bounds(FoldKind::Changes);
        check_anchored_fold(FoldKind::Changes);
        check_fold_fallbacks(FoldKind::Changes);
    }

    #[test]
    fn changes_acquisition_keeps_long_histories_page_bounded() {
        check_fold_bounded_history(FoldKind::Changes);
    }

    #[test]
    fn changes_acquisition_discards_partial_previous_copies_and_late_failures() {
        fn float_then_large(index: usize) -> Sample {
            if index == 0 {
                average_pair(index)
            } else {
                large_native_sample(index)
            }
        }
        for first_float in [false, true] {
            let sample = if first_float {
                float_then_large as fn(usize) -> Sample
            } else {
                large_native_sample
            };
            let account = EngineAccounting::default().query();
            let control = Control::default();
            let source = GeneratedSeries::new(2, 1, sample);
            let result = interrupt_during(&account, &control, || {
                fold(
                    &source,
                    TimeBounds {
                        start_ms: 1,
                        end_ms: 2000,
                    },
                    FoldKind::Changes,
                    average_options(),
                    &control,
                    &account,
                )
            });
            assert!(matches!(
                result,
                Err(StorageError::Interrupted(Interrupted::Cancelled))
            ));
            assert_eq!(source.counters.opened.load(Ordering::Relaxed), 1);
            assert_eq!(account.snapshot().statistics.samples.samples_read, 0);
            // A reserved bucket destination proves cancellation reached the owned copy.
            assert!(
                account.snapshot().memory[MemoryKind::Workspace as usize].peak
                    >= (16_384 * std::mem::size_of::<f64>()) as u64
            );
            assert_eq!(
                account.snapshot().statistics.samples.peak_samples,
                u64::from(first_float)
            );
            drop(result);
            assert_average_closed(&source, &account);
        }
        let account = EngineAccounting::default().query();
        let control = Control::default();
        let source = AverageSeries {
            source: GeneratedSeries::new(2, 1, average_native),
            failure: Some(AverageOperation::Next(1, 2)),
            cancel_at: None,
            cancellation: control.cancellation.clone(),
            operations: RefCell::new(Vec::new()),
        };
        let result = fold(
            &source,
            TimeBounds {
                start_ms: 1,
                end_ms: 2000,
            },
            FoldKind::Changes,
            average_options(),
            &control,
            &account,
        );
        assert!(matches!(&result, Err(StorageError::Provider(message))
            if message.as_ref() == b"average operation failed"));
        assert_eq!(account.snapshot().statistics.samples.peak_samples, 11);
        assert_eq!(account.snapshot().statistics.samples.samples_read, 0);
        drop(result);
        assert_average_closed(&source.source, &account);
    }

    #[test]
    fn changes_acquisition_raw_ties_keep_storage_validation() {
        fn tied_float(index: usize) -> Sample {
            Sample {
                time_ms: 1000,
                ..average_pair(index)
            }
        }
        fn tied_mixed(index: usize) -> Sample {
            let mut sample = if index == 0 {
                average_pair(index)
            } else {
                average_native(index)
            };
            sample.time_ms = 1000;
            sample
        }
        for page in [1, 17, 1024] {
            for sample in [tied_float as fn(usize) -> Sample, tied_mixed] {
                let source = GeneratedSeries::new(2, page, sample);
                let account = EngineAccounting::default().query();
                let result = fold(
                    &source,
                    TimeBounds {
                        start_ms: 1,
                        end_ms: 2000,
                    },
                    FoldKind::Changes,
                    average_options(),
                    &Control::default(),
                    &account,
                );
                assert!(matches!(
                    result,
                    Err(StorageError::Invalid(
                        "sample timestamps are not strictly increasing"
                    ))
                ));
                assert_eq!(account.snapshot().statistics.samples.samples_read, 0);
                drop(result);
                assert_average_closed(&source, &account);
            }
        }
    }

    fn check_extrema_and_changes_acquisition_values(kind: FoldKind) {
        const STALE: u64 = crate::value::STALE_NAN_BITS;
        const NAN1: u64 = 0x7ff8_0000_0000_1234;
        const NAN2: u64 = 0x7ff8_0000_0000_5678;
        const INPUTS: [[u64; 2]; 12] = [
            [f64::MAX.to_bits(), f64::MAX.to_bits()],
            [(-0.0f64).to_bits(), (-0.0f64).to_bits()],
            [0.0f64.to_bits(), (-0.0f64).to_bits()],
            [(-0.0f64).to_bits(), 0.0f64.to_bits()],
            [NAN1, 1.0f64.to_bits()],
            [1.0f64.to_bits(), NAN2],
            [NAN1, NAN2],
            [f64::INFINITY.to_bits(), f64::NEG_INFINITY.to_bits()],
            [STALE, 1.0f64.to_bits()],
            [STALE, STALE],
            [0x7ff0_0000_0000_1234, 1.0f64.to_bits()],
            [(-1.0f64).to_bits(), 1.0f64.to_bits()],
        ];
        fn sample<const CASE: usize>(index: usize) -> Sample {
            Sample {
                value: SampleValue::Float(f64::from_bits(INPUTS[CASE][index])),
                ..average_pair(index)
            }
        }
        let samples: [fn(usize) -> Sample; 12] = [
            sample::<0>,
            sample::<1>,
            sample::<2>,
            sample::<3>,
            sample::<4>,
            sample::<5>,
            sample::<6>,
            sample::<7>,
            sample::<8>,
            sample::<9>,
            sample::<10>,
            sample::<11>,
        ];
        let expected = if kind == FoldKind::Changes {
            [
                Some(0.0f64),
                Some(0.0),
                Some(0.0),
                Some(0.0),
                Some(1.0),
                Some(1.0),
                Some(0.0),
                Some(1.0),
                Some(0.0),
                None,
                Some(1.0),
                Some(1.0),
            ]
            .map(|value| value.map(f64::to_bits))
        } else {
            [
                Some(f64::MAX.to_bits()),
                Some((-0.0f64).to_bits()),
                Some(0.0f64.to_bits()),
                Some((-0.0f64).to_bits()),
                Some(1.0f64.to_bits()),
                Some(1.0f64.to_bits()),
                Some(NAN2),
                Some(
                    if kind == FoldKind::Min {
                        f64::NEG_INFINITY
                    } else {
                        f64::INFINITY
                    }
                    .to_bits(),
                ),
                Some(1.0f64.to_bits()),
                None,
                Some(1.0f64.to_bits()),
                Some(
                    if kind == FoldKind::Min {
                        -1.0f64
                    } else {
                        1.0f64
                    }
                    .to_bits(),
                ),
            ]
        };
        for page in [1, 17, 1024] {
            for (index, sample) in samples.into_iter().enumerate() {
                let source = GeneratedSeries::new(2, page, sample);
                let account = EngineAccounting::default().query();
                let output = fold(
                    &source,
                    TimeBounds {
                        start_ms: 1,
                        end_ms: 2000,
                    },
                    kind,
                    average_options(),
                    &Control::default(),
                    &account,
                )
                .unwrap();
                assert_eq!(selected_float_bits(output.value.as_ref()), expected[index]);
                assert_eq!(output.nonempty, expected[index].is_some());
                assert_eq!(output.annotations, [None, None]);
                assert!(output.progress.is_some());
                assert_eq!(
                    account.snapshot().statistics.samples.samples_read,
                    if index == 8 {
                        1
                    } else if index == 9 {
                        0
                    } else {
                        2
                    }
                );
                assert_eq!(
                    account.current_samples(),
                    u64::from(expected[index].is_some())
                );
                assert_eq!(source.counters.opened.load(Ordering::Relaxed), 1);
                drop(output);
                assert_average_closed(&source, &account);
            }
        }
    }

    #[test]
    fn extrema_acquisition_failures_cancel_and_release_early_values() {
        for kind in [FoldKind::Min, FoldKind::Max] {
            check_fold_acquisition_failures(kind);
            check_fold_acquisition_cancellation(kind);
            check_histogram_consumption_cancellation(kind);
            let control = Control::default();
            let source = AverageSeries {
                source: GeneratedSeries::new(2, 1, average_pair),
                failure: Some(AverageOperation::Next(1, 2)),
                cancel_at: None,
                cancellation: control.cancellation.clone(),
                operations: RefCell::new(Vec::new()),
            };
            let account = EngineAccounting::default().query();
            let output = fold(
                &source,
                TimeBounds {
                    start_ms: 1,
                    end_ms: 2000,
                },
                kind,
                average_options(),
                &control,
                &account,
            );
            assert!(matches!(&output, Err(StorageError::Provider(message))
                if message.as_ref() == b"average operation failed"));
            // The first value was held, but acquisition never completed.
            assert_eq!(account.snapshot().statistics.samples.peak_samples, 1);
            assert_eq!(account.snapshot().statistics.samples.samples_read, 0);
            drop(output);
            assert_average_closed(&source.source, &account);
        }
    }

    #[test]
    fn extrema_acquisition_keeps_fallback_geometry() {
        for kind in [FoldKind::Min, FoldKind::Max] {
            check_wider_fold_bounds(kind);
            check_anchored_fold(kind);
            check_fold_fallbacks(kind);
        }
    }

    #[test]
    fn extrema_acquisition_keeps_long_histories_page_bounded() {
        for kind in [FoldKind::Min, FoldKind::Max] {
            check_fold_bounded_history(kind);
        }
    }

    #[test]
    fn sum_acquisition_preserves_complete_results_before_cursor_guard() {
        check_fold_complete_acquisition(FoldKind::Sum);
    }

    #[test]
    fn present_histogram_consumption_keeps_reached_credits_on_cancellation() {
        check_histogram_consumption_cancellation(FoldKind::Present);
    }

    #[test]
    fn count_histogram_consumption_keeps_reached_credits_on_cancellation() {
        check_histogram_consumption_cancellation(FoldKind::Count);
    }

    fn check_histogram_consumption_cancellation(kind: FoldKind) {
        for page in [1, 17, 1024] {
            for (sample, read) in [
                (average_native as fn(usize) -> Sample, 22),
                (average_stale_histogram, 1),
            ] {
                for (cancel_at, expected_read) in [
                    (AverageOperation::Next(2, 0), 0),
                    (AverageOperation::Close(2), read),
                ] {
                    let control = Control::default();
                    let source = AverageSeries {
                        source: GeneratedSeries::new(2, page, sample),
                        failure: None,
                        cancel_at: Some(cancel_at),
                        cancellation: control.cancellation.clone(),
                        operations: RefCell::new(Vec::new()),
                    };
                    let account = EngineAccounting::default().query();
                    let output = fold(
                        &source,
                        TimeBounds {
                            start_ms: 1,
                            end_ms: 2000,
                        },
                        kind,
                        average_options(),
                        &control,
                        &account,
                    );
                    assert!(matches!(
                        output,
                        Err(StorageError::Interrupted(Interrupted::Cancelled))
                    ));
                    assert_eq!(
                        account.snapshot().statistics.samples.samples_read,
                        expected_read
                    );
                    assert_eq!(account.current_samples(), 0);
                    drop(output);
                    assert_average_closed(&source.source, &account);
                }
            }
        }
    }

    #[test]
    fn present_entirely_stale_histograms_do_not_force_consumption() {
        check_entirely_stale_histograms(FoldKind::Present);
    }

    #[test]
    fn count_entirely_stale_histograms_do_not_force_consumption() {
        check_entirely_stale_histograms(FoldKind::Count);
    }

    fn check_entirely_stale_histograms(kind: FoldKind) {
        fn stale(index: usize) -> Sample {
            let mut sample = average_native(index);
            let SampleValue::FloatHistogram(histogram) = &mut sample.value else {
                unreachable!()
            };
            histogram.sum = f64::from_bits(crate::value::STALE_NAN_BITS);
            sample
        }
        for page in [1, 17, 1024] {
            let source = GeneratedSeries::new(2, page, stale);
            let account = EngineAccounting::default().query();
            let output = fold(
                &source,
                TimeBounds {
                    start_ms: 1,
                    end_ms: 2000,
                },
                kind,
                average_options(),
                &Control::default(),
                &account,
            )
            .unwrap();
            assert!(output.value.is_none() && !output.nonempty);
            assert_eq!(output.annotations, [None, None]);
            assert_eq!(account.snapshot().statistics.samples.samples_read, 0);
            assert_eq!(account.current_samples(), 0);
            assert_eq!(source.counters.opened.load(Ordering::Relaxed), 1);
            drop(output);
            assert_average_closed(&source, &account);
        }
    }

    #[test]
    fn present_histogram_replay_uses_completed_membership() {
        check_histogram_replay_membership(FoldKind::Present);
    }

    #[test]
    fn count_histogram_replay_uses_completed_membership() {
        check_histogram_replay_membership(FoldKind::Count);
    }

    fn check_histogram_replay_membership(kind: FoldKind) {
        struct Changing {
            first: GeneratedSeries,
            second: GeneratedSeries,
            opened: std::cell::Cell<usize>,
        }
        impl Series for Changing {
            type Owner = crate::storage::TrackResources;
            type Cursor<'a> = GeneratedCursor<'a>;
            fn label_count(&self) -> usize {
                0
            }
            fn label(&self, _: usize) -> LabelRef<'_> {
                panic!("unlabelled presence fixture")
            }
            fn resources(&self) -> ProviderResources {
                ProviderResources::default()
            }
            fn cursor(
                &self,
                bounds: TimeBounds,
                control: &Control,
            ) -> Result<Self::Cursor<'_>, StorageError> {
                let opened = self.opened.get();
                self.opened.set(opened + 1);
                if opened == 0 {
                    self.first.cursor(bounds, control)
                } else {
                    self.second.cursor(bounds, control)
                }
            }
        }
        for page in [1, 17, 1024] {
            for count in [0, 2] {
                let source = Changing {
                    first: GeneratedSeries::new(2, page, average_native),
                    second: GeneratedSeries::new(count, page, average_pair),
                    opened: std::cell::Cell::new(0),
                };
                let account = EngineAccounting::default().query();
                let output = fold(
                    &source,
                    TimeBounds {
                        start_ms: 1,
                        end_ms: 2000,
                    },
                    kind,
                    average_options(),
                    &Control::default(),
                    &account,
                )
                .unwrap();
                assert_eq!(
                    selected_float_bits(output.value.as_ref()),
                    (count != 0).then_some(
                        (if kind == FoldKind::Count {
                            count as f64
                        } else {
                            1.0f64
                        })
                        .to_bits()
                    )
                );
                assert_eq!(output.nonempty, count != 0);
                assert_eq!(output.annotations, [None, None]);
                assert_eq!(account.current_samples(), u64::from(count != 0));
                assert_eq!(
                    account.snapshot().statistics.samples.samples_read,
                    count as u64
                );
                assert_eq!(source.opened.get(), 2);
                drop(output);
                assert_average_closed(&source.first, &account);
                assert_average_closed(&source.second, &account);
            }
        }
    }

    #[test]
    fn present_acquisition_preserves_complete_results_before_cursor_guard() {
        check_fold_complete_acquisition(FoldKind::Present);
    }

    #[test]
    fn count_acquisition_preserves_complete_results_before_cursor_guard() {
        check_fold_complete_acquisition(FoldKind::Count);
    }

    #[test]
    fn count_anchored_window_keeps_only_anchor_and_later_values() {
        check_anchored_fold(FoldKind::Count);
    }

    fn check_anchored_fold(kind: FoldKind) {
        for page in [1, 17, 1024] {
            for matrix in [false, true] {
                let source = GeneratedSeries::new(3, page, average_pair);
                let account = EngineAccounting::default().query();
                let bounds = TimeBounds {
                    start_ms: 1,
                    end_ms: 3000,
                };
                let mut options = average_options();
                options.anchor_start_ms = Some(2000);
                options.matrix = matrix.then_some(MatrixWindow {
                    first_end_ms: 3000,
                    end_ms: 3000,
                    range_ms: 3000,
                    data_bounds: bounds,
                    ..options.matrix.unwrap()
                });
                let output = fold(
                    &source,
                    bounds,
                    kind,
                    options,
                    &Control::default(),
                    &account,
                )
                .unwrap();
                assert_eq!(
                    selected_float_bits(output.value.as_ref()),
                    Some(
                        (match kind {
                            FoldKind::Max | FoldKind::Last => 3.0f64,
                            FoldKind::Stdvar => 0.25,
                            FoldKind::Stddev => 0.5,
                            FoldKind::Changes => 1.0,
                            _ => 2.0,
                        })
                        .to_bits()
                    )
                );
                assert!(output.nonempty);
                assert_eq!(output.annotations, [None, None]);
                assert_eq!(account.current_samples(), 1);
                assert_eq!(account.snapshot().statistics.samples.samples_read, 6);
                assert_eq!(
                    source.counters.opened.load(Ordering::Relaxed),
                    if matrix { 4 } else { 2 }
                );
                drop(output);
                assert_average_closed(&source, &account);
            }
        }
    }

    #[test]
    fn count_fallbacks_preserve_consumed_values_and_credits() {
        check_fold_fallbacks(FoldKind::Count);
    }

    fn check_fold_fallbacks(kind: FoldKind) {
        for page in [1, 17, 1024] {
            for mode in 0..5 {
                let (sample, expected_read) = match mode {
                    3 => (average_mixed as fn(usize) -> Sample, 12),
                    4 => (average_native as fn(usize) -> Sample, 22),
                    _ => (average_pair as fn(usize) -> Sample, 2),
                };
                let source = GeneratedSeries::new(2, page, sample);
                let account = EngineAccounting::default().query();
                let mut options = average_options();
                match mode {
                    0 => options.matrix.as_mut().unwrap().statistics = true,
                    1 => options.matrix.as_mut().unwrap().buffer_ms = Some(2000),
                    2 => options.matrix.as_mut().unwrap().reduce_delta = false,
                    _ => options.matrix = None,
                }
                let output = fold(
                    &source,
                    TimeBounds {
                        start_ms: 1,
                        end_ms: 2000,
                    },
                    kind,
                    options,
                    &Control::default(),
                    &account,
                )
                .unwrap();
                let float_only = matches!(
                    kind,
                    FoldKind::Min | FoldKind::Max | FoldKind::Stdvar | FoldKind::Stddev
                );
                let native_endpoint = matches!(kind, FoldKind::First | FoldKind::Last)
                    && (mode == 4 || mode == 3 && kind == FoldKind::Last);
                let expected = if native_endpoint || float_only && mode == 4 {
                    None
                } else {
                    Some(
                        (match kind {
                            FoldKind::Stdvar | FoldKind::Stddev if mode == 3 => 0.0f64,
                            FoldKind::Stdvar => 0.25,
                            FoldKind::Stddev => 0.5,
                            FoldKind::Min | FoldKind::First | FoldKind::Changes => 1.0,
                            FoldKind::Max if mode == 3 => 1.0,
                            _ => 2.0,
                        })
                        .to_bits(),
                    )
                };
                if native_endpoint {
                    check_endpoint_value(
                        output.value.as_ref(),
                        true,
                        if kind == FoldKind::First { 1.0 } else { 2.0 },
                    );
                } else {
                    assert_eq!(selected_float_bits(output.value.as_ref()), expected);
                }
                assert!(output.nonempty);
                assert_eq!(
                    output.annotations,
                    [
                        (float_only && mode == 3)
                            .then_some(AnnotationKind::HistogramIgnoredInMixedRange),
                        None,
                    ]
                );
                assert_eq!(output.progress.is_some(), mode < 3);
                assert_eq!(
                    account.current_samples(),
                    if native_endpoint {
                        11
                    } else {
                        u64::from(expected.is_some())
                    }
                );
                assert_eq!(
                    account.snapshot().statistics.samples.samples_read,
                    expected_read
                );
                assert_eq!(
                    source.counters.opened.load(Ordering::Relaxed),
                    if mode < 3 { 2 } else { 1 }
                );
                drop(output);
                assert_average_closed(&source, &account);
            }
        }
    }

    fn check_fold_complete_acquisition(kind: FoldKind) {
        let mut opened = Vec::new();
        for page in [1, 17, 1024] {
            for count in [0, 1, 2, 128, 1024] {
                for start_timestamps in [false, true] {
                    let bounds = TimeBounds {
                        start_ms: 1,
                        end_ms: (count.max(1) as i64) * 1000,
                    };
                    let mut options = average_options();
                    options.start_timestamps = start_timestamps;
                    options.matrix = Some(MatrixWindow {
                        first_end_ms: bounds.end_ms,
                        end_ms: bounds.end_ms,
                        range_ms: bounds.end_ms,
                        data_bounds: bounds,
                        ..options.matrix.unwrap()
                    });
                    let reference = GeneratedSeries::new(count, page, average_pair);
                    let reference_account = EngineAccounting::default().query();
                    let progress = crate::matrix_reader::probe::<_, StorageError>(
                        &reference,
                        Some(bounds),
                        options.matrix.unwrap(),
                        &Control::default(),
                        &reference_account,
                        |_| Ok(()),
                    )
                    .unwrap()
                    .progress;
                    assert_average_closed(&reference, &reference_account);
                    let source = GeneratedSeries::new(count, page, average_pair);
                    let account = EngineAccounting::default().query();
                    let result = fold(
                        &source,
                        bounds,
                        kind,
                        options,
                        &Control::default(),
                        &account,
                    )
                    .unwrap();
                    assert_eq!(
                        selected_float_bits(result.value.as_ref()),
                        (count != 0).then_some(
                            (match kind {
                                FoldKind::Sum => (count * (count + 1) / 2) as f64,
                                FoldKind::Present => 1.0,
                                FoldKind::Count => count as f64,
                                FoldKind::Changes => count.saturating_sub(1) as f64,
                                FoldKind::Min | FoldKind::First => 1.0,
                                FoldKind::Max | FoldKind::Last => count as f64,
                                FoldKind::Stdvar | FoldKind::Stddev => {
                                    expected_counter_variance(kind, count)
                                }
                                _ => unreachable!(),
                            })
                            .to_bits()
                        )
                    );
                    assert_eq!(result.nonempty, count != 0);
                    assert_eq!(result.annotations, [None, None]);
                    assert_eq!(result.progress, Some(progress));
                    assert_eq!(
                        account.snapshot().statistics.samples.samples_read,
                        count as u64
                    );
                    assert_eq!(account.current_samples(), u64::from(count != 0));
                    drop(result);
                    assert_eq!(account.current_samples(), 0);
                    assert_average_closed(&source, &account);
                    let cursors = source.counters.opened.load(Ordering::Relaxed);
                    println!(
                        "{kind:?} acquisition case: page={page} count={count} start={start_timestamps} cursors={cursors}"
                    );
                    opened.push(cursors);
                }
            }
        }
        assert_eq!(opened.len(), 30);
        assert!(
            opened.iter().all(|&count| count == 1),
            "eligible folds must not repeat completed acquisition"
        );
    }

    #[test]
    fn average_acquisition_failures_and_native_consumption_keep_their_phases() {
        check_fold_acquisition_failures(FoldKind::Avg);
    }

    #[test]
    fn sum_acquisition_failures_and_native_consumption_keep_their_phases() {
        check_fold_acquisition_failures(FoldKind::Sum);
    }

    #[test]
    fn present_acquisition_failures_and_native_consumption_keep_their_phases() {
        check_fold_acquisition_failures(FoldKind::Present);
    }

    #[test]
    fn count_acquisition_failures_and_native_consumption_keep_their_phases() {
        check_fold_acquisition_failures(FoldKind::Count);
    }

    fn check_fold_acquisition_failures(kind: FoldKind) {
        let mut failures = 0;
        for page in [1, 17, 1024] {
            for (sample, expected_cursors, expected_read, expected_kind) in [
                (average_pair as fn(usize) -> Sample, 1, 2, 0),
                (average_stale_histogram, 2, 1, 1),
                (average_mixed, 2, 12, 2),
                (average_native, 4, 44, 3),
            ] {
                let control = Control::default();
                let normal = AverageSeries {
                    source: GeneratedSeries::new(2, page, sample),
                    failure: None,
                    cancel_at: None,
                    cancellation: control.cancellation.clone(),
                    operations: RefCell::new(Vec::new()),
                };
                let account = EngineAccounting::default().query();
                let output = fold(
                    &normal,
                    TimeBounds {
                        start_ms: 1,
                        end_ms: 2000,
                    },
                    kind,
                    average_options(),
                    &control,
                    &account,
                )
                .unwrap();
                assert!(output.nonempty);
                let (expected_cursors, expected_read) = if matches!(
                    kind,
                    FoldKind::Count
                        | FoldKind::Present
                        | FoldKind::Min
                        | FoldKind::Max
                        | FoldKind::Stdvar
                        | FoldKind::Stddev
                        | FoldKind::First
                        | FoldKind::Last
                        | FoldKind::Changes
                ) && expected_kind == 3
                {
                    (2, 22)
                } else {
                    (expected_cursors, expected_read)
                };
                if kind == FoldKind::Changes {
                    assert_eq!(
                        selected_float_bits(output.value.as_ref()),
                        Some((if expected_kind == 1 { 0.0f64 } else { 1.0f64 }).to_bits())
                    );
                    assert_eq!(output.annotations, [None, None]);
                } else if matches!(kind, FoldKind::First | FoldKind::Last) {
                    let native = expected_kind == 3 || expected_kind == 2 && kind == FoldKind::Last;
                    let expected = if kind == FoldKind::First || expected_kind == 1 {
                        1.0
                    } else {
                        2.0
                    };
                    check_endpoint_value(output.value.as_ref(), native, expected);
                    assert_eq!(output.annotations, [None, None]);
                } else if matches!(
                    kind,
                    FoldKind::Min | FoldKind::Max | FoldKind::Stdvar | FoldKind::Stddev
                ) {
                    let expected = (expected_kind != 3).then_some(
                        (match kind {
                            FoldKind::Stdvar | FoldKind::Stddev if expected_kind != 0 => 0.0f64,
                            FoldKind::Stdvar => 0.25,
                            FoldKind::Stddev => 0.5,
                            FoldKind::Max if expected_kind == 0 => 2.0,
                            _ => 1.0,
                        })
                        .to_bits(),
                    );
                    assert_eq!(selected_float_bits(output.value.as_ref()), expected);
                    assert_eq!(
                        output.annotations,
                        [
                            (expected_kind == 2)
                                .then_some(AnnotationKind::HistogramIgnoredInMixedRange),
                            None,
                        ]
                    );
                } else if matches!(kind, FoldKind::Count | FoldKind::Present) {
                    assert_eq!(
                        selected_float_bits(output.value.as_ref()),
                        Some(
                            (if kind == FoldKind::Present || expected_kind == 1 {
                                1.0f64
                            } else {
                                2.0f64
                            })
                            .to_bits()
                        )
                    );
                    assert_eq!(output.annotations, [None, None]);
                } else {
                    match (expected_kind, &output.value) {
                        (0, Some(OwnedValue::Float(value))) => {
                            assert_eq!(
                                value.to_bits(),
                                (if kind == FoldKind::Sum {
                                    3.0f64
                                } else {
                                    1.5f64
                                })
                                .to_bits()
                            )
                        }
                        (1, Some(OwnedValue::Float(value))) => {
                            assert_eq!(value.to_bits(), 1.0f64.to_bits())
                        }
                        (2, None) => assert_eq!(
                            output.annotations,
                            [Some(AnnotationKind::MixedFloatsHistograms), None]
                        ),
                        (3, Some(OwnedValue::Histogram(value))) => {
                            assert_eq!(
                                value.as_ref().count.to_bits(),
                                (if kind == FoldKind::Sum {
                                    3.0f64
                                } else {
                                    1.5f64
                                })
                                .to_bits()
                            );
                            assert_eq!(
                                value.as_ref().sum.to_bits(),
                                (if kind == FoldKind::Sum {
                                    3.0f64
                                } else {
                                    1.5f64
                                })
                                .to_bits()
                            );
                        }
                        _ => panic!("complete fold output kind"),
                    }
                }
                if expected_kind != 2 {
                    assert_eq!(output.annotations, [None, None]);
                }
                assert_eq!(
                    normal.source.counters.opened.load(Ordering::Relaxed),
                    expected_cursors
                );
                assert_eq!(
                    account.snapshot().statistics.samples.samples_read,
                    expected_read
                );
                drop(output);
                assert_average_closed(&normal.source, &account);
                let operations = normal.operations.into_inner();
                for operation in operations
                    .into_iter()
                    .filter(|op| !matches!(op, AverageOperation::Close(_)))
                {
                    let control = Control::default();
                    let source = AverageSeries {
                        source: GeneratedSeries::new(2, page, sample),
                        failure: Some(operation),
                        cancel_at: None,
                        cancellation: control.cancellation.clone(),
                        operations: RefCell::new(Vec::new()),
                    };
                    let account = EngineAccounting::default().query();
                    let output = fold(
                        &source,
                        TimeBounds {
                            start_ms: 1,
                            end_ms: 2000,
                        },
                        kind,
                        average_options(),
                        &control,
                        &account,
                    );
                    assert!(
                        matches!(&output, Err(StorageError::Provider(message)) if message.as_ref() == b"average operation failed"),
                        "{operation:?}"
                    );
                    if matches!(
                        operation,
                        AverageOperation::Next(1, _) | AverageOperation::Seek(1, _)
                    ) {
                        assert_eq!(account.snapshot().statistics.samples.samples_read, 0);
                    }
                    drop(output);
                    assert_average_closed(&source.source, &account);
                    failures += 1;
                }
            }
        }
        println!("{kind:?} acquisition operation failures: {failures}");
        assert!(
            failures
                >= if matches!(
                    kind,
                    FoldKind::Count
                        | FoldKind::Present
                        | FoldKind::Min
                        | FoldKind::Max
                        | FoldKind::Stdvar
                        | FoldKind::Stddev
                        | FoldKind::First
                        | FoldKind::Last
                        | FoldKind::Changes
                ) {
                    48
                } else {
                    72
                }
        );
    }

    #[test]
    fn average_reuse_cancellation_discards_provisional_credits_and_result() {
        check_fold_acquisition_cancellation(FoldKind::Avg);
    }

    #[test]
    fn sum_reuse_cancellation_discards_provisional_credits_and_result() {
        check_fold_acquisition_cancellation(FoldKind::Sum);
    }

    #[test]
    fn present_reuse_cancellation_discards_provisional_credits_and_result() {
        check_fold_acquisition_cancellation(FoldKind::Present);
    }

    #[test]
    fn count_reuse_cancellation_discards_provisional_credits_and_result() {
        check_fold_acquisition_cancellation(FoldKind::Count);
    }

    fn check_fold_acquisition_cancellation(kind: FoldKind) {
        for page in [1, 17, 1024] {
            for sample in [
                average_pair as fn(usize) -> Sample,
                average_stale_histogram,
                average_native,
            ] {
                for cancel_at in [AverageOperation::Next(1, 0), AverageOperation::Close(1)] {
                    let control = Control::default();
                    let source = AverageSeries {
                        source: GeneratedSeries::new(2, page, sample),
                        failure: None,
                        cancel_at: Some(cancel_at),
                        cancellation: control.cancellation.clone(),
                        operations: RefCell::new(Vec::new()),
                    };
                    let account = EngineAccounting::default().query();
                    let output = fold(
                        &source,
                        TimeBounds {
                            start_ms: 1,
                            end_ms: 2000,
                        },
                        kind,
                        average_options(),
                        &control,
                        &account,
                    );
                    assert!(matches!(
                        output,
                        Err(StorageError::Interrupted(Interrupted::Cancelled))
                    ));
                    assert_eq!(account.snapshot().statistics.samples.samples_read, 0);
                    drop(output);
                    assert_average_closed(&source.source, &account);
                }
            }
        }
    }

    #[test]
    fn wider_average_bounds_keep_the_consuming_window() {
        check_wider_fold_bounds(FoldKind::Avg);
    }

    #[test]
    fn wider_sum_bounds_keep_the_consuming_window() {
        check_wider_fold_bounds(FoldKind::Sum);
    }

    #[test]
    fn wider_present_bounds_keep_the_consuming_window() {
        check_wider_fold_bounds(FoldKind::Present);
    }

    #[test]
    fn wider_count_bounds_keep_the_consuming_window() {
        check_wider_fold_bounds(FoldKind::Count);
    }

    fn check_wider_fold_bounds(kind: FoldKind) {
        fn sample(index: usize) -> Sample {
            Sample {
                time_ms: [1200, 1800, 2100, 3200, 3800][index],
                value: SampleValue::Float([1.0, 2.0, 9.0, 3.0, 4.0][index]),
                start_time_ms: 0,
            }
        }
        for page in [1, 17, 1024] {
            let source = GeneratedSeries::new(5, page, sample);
            let account = EngineAccounting::default().query();
            let bounds = TimeBounds {
                start_ms: 0,
                end_ms: 10_000,
            };
            let mut options = average_options();
            options.matrix = Some(MatrixWindow {
                first_end_ms: 2000,
                end_ms: 4000,
                range_ms: 1000,
                step_ms: 2000,
                data_bounds: bounds,
                ..options.matrix.unwrap()
            });
            let output = fold(
                &source,
                bounds,
                kind,
                options,
                &Control::default(),
                &account,
            )
            .unwrap();
            let Some(OwnedValue::Float(value)) = &output.value else {
                panic!("float average")
            };
            assert_eq!(
                value.to_bits(),
                (if matches!(kind, FoldKind::Present | FoldKind::Changes) {
                    1.0f64
                } else if kind == FoldKind::Count {
                    2.0f64
                } else if kind == FoldKind::Sum {
                    7.0f64
                } else if matches!(kind, FoldKind::Min | FoldKind::First) {
                    3.0f64
                } else if matches!(kind, FoldKind::Max | FoldKind::Last) {
                    4.0f64
                } else if kind == FoldKind::Stdvar {
                    0.25f64
                } else if kind == FoldKind::Stddev {
                    0.5f64
                } else {
                    3.5f64
                })
                .to_bits()
            );
            assert_eq!(output.annotations, [None, None]);
            assert_eq!(account.snapshot().statistics.samples.samples_read, 2);
            assert_eq!(source.counters.opened.load(Ordering::Relaxed), 2);
            drop(output);
            assert_average_closed(&source, &account);
        }
    }

    #[test]
    fn average_reuse_preserves_overflow_nan_zero_and_stale_values() {
        check_fold_acquisition_values(FoldKind::Avg);
    }

    #[test]
    fn sum_reuse_preserves_overflow_nan_zero_and_stale_values() {
        check_fold_acquisition_values(FoldKind::Sum);
    }

    #[test]
    fn present_reuse_counts_special_values_and_excludes_staleness() {
        check_fold_acquisition_values(FoldKind::Present);
    }

    #[test]
    fn count_reuse_counts_special_values_and_excludes_staleness() {
        check_fold_acquisition_values(FoldKind::Count);
    }

    fn check_fold_acquisition_values(kind: FoldKind) {
        fn overflow(index: usize) -> Sample {
            Sample {
                value: SampleValue::Float(f64::MAX),
                ..average_pair(index)
            }
        }
        fn negative_zero(index: usize) -> Sample {
            Sample {
                value: SampleValue::Float(-0.0),
                ..average_pair(index)
            }
        }
        fn nan(index: usize) -> Sample {
            Sample {
                value: SampleValue::Float(if index == 0 {
                    f64::from_bits(0x7ff8_0000_0000_1234)
                } else {
                    1.0
                }),
                ..average_pair(index)
            }
        }
        fn stale(index: usize) -> Sample {
            Sample {
                value: SampleValue::Float(if index == 0 {
                    1.0
                } else {
                    f64::from_bits(crate::value::STALE_NAN_BITS)
                }),
                ..average_pair(index)
            }
        }
        fn empty(index: usize) -> Sample {
            Sample {
                value: SampleValue::Float(f64::from_bits(crate::value::STALE_NAN_BITS)),
                ..average_pair(index)
            }
        }
        for page in [1, 17, 1024] {
            for (sample, expected, read) in [
                (
                    overflow as fn(usize) -> Sample,
                    Some(if kind == FoldKind::Sum {
                        f64::INFINITY.to_bits()
                    } else {
                        f64::MAX.to_bits()
                    }),
                    2,
                ),
                (negative_zero, Some(0.0f64.to_bits()), 2),
                (nan, Some(0x7ff8_0000_0000_1234), 2),
                (stale, Some(1.0f64.to_bits()), 1),
                (empty, None, 0),
            ] {
                let expected = if kind == FoldKind::Present {
                    (read != 0).then_some(1.0f64.to_bits())
                } else if kind == FoldKind::Count {
                    (read != 0).then_some((read as f64).to_bits())
                } else {
                    expected
                };
                let source = GeneratedSeries::new(2, page, sample);
                let account = EngineAccounting::default().query();
                let output = fold(
                    &source,
                    TimeBounds {
                        start_ms: 1,
                        end_ms: 2000,
                    },
                    kind,
                    average_options(),
                    &Control::default(),
                    &account,
                )
                .unwrap();
                assert_eq!(output.nonempty, expected.is_some());
                assert_eq!(output.annotations, [None, None]);
                assert_eq!(
                    output.value.as_ref().map(|value| match value {
                        OwnedValue::Float(value) => value.to_bits(),
                        _ => panic!("float average"),
                    }),
                    expected
                );
                assert_eq!(account.snapshot().statistics.samples.samples_read, read);
                assert_eq!(source.counters.opened.load(Ordering::Relaxed), 1);
                drop(output);
                assert_average_closed(&source, &account);
            }
        }
    }

    #[test]
    fn average_reuse_keeps_long_histories_page_bounded_and_interruptible() {
        check_fold_bounded_history(FoldKind::Avg);
    }

    #[test]
    fn present_reuse_keeps_long_histories_page_bounded_and_interruptible() {
        check_fold_bounded_history(FoldKind::Present);
    }

    #[test]
    fn count_reuse_keeps_long_histories_page_bounded_and_interruptible() {
        check_fold_bounded_history(FoldKind::Count);
    }

    fn check_fold_bounded_history(kind: FoldKind) {
        for page in [1, 17, 1024] {
            let mut previous_peaks = None;
            for count in [2048, 100_000] {
                let source = GeneratedSeries::new(count, page, crate::test_storage::counter);
                let mut options = average_options();
                let bounds = TimeBounds {
                    start_ms: 1,
                    end_ms: count as i64 * 1000,
                };
                options.matrix = Some(MatrixWindow {
                    first_end_ms: bounds.end_ms,
                    end_ms: bounds.end_ms,
                    range_ms: bounds.end_ms,
                    data_bounds: bounds,
                    ..options.matrix.unwrap()
                });
                let account = EngineAccounting::default().query();
                let output = fold(
                    &source,
                    bounds,
                    kind,
                    options,
                    &Control::default(),
                    &account,
                )
                .unwrap();
                let Some(OwnedValue::Float(value)) = &output.value else {
                    panic!("float average")
                };
                assert_eq!(
                    value.to_bits(),
                    (if matches!(kind, FoldKind::Stdvar | FoldKind::Stddev) {
                        expected_counter_variance(kind, count)
                    } else if kind == FoldKind::Changes {
                        (count - 1) as f64
                    } else if kind == FoldKind::Present {
                        1.0f64
                    } else if matches!(kind, FoldKind::Count | FoldKind::Max | FoldKind::Last) {
                        count as f64
                    } else if matches!(kind, FoldKind::Min | FoldKind::First) {
                        1.0f64
                    } else {
                        (count as f64 + 1.0) / 2.0
                    })
                    .to_bits()
                );
                assert_eq!(output.annotations, [None, None]);
                assert_eq!(
                    account.snapshot().statistics.samples.samples_read,
                    count as u64
                );
                assert_eq!(source.counters.opened.load(Ordering::Relaxed), 1);
                drop(output);
                assert_average_closed(&source, &account);
                let snapshot = account.snapshot();
                let peaks = [
                    MemoryKind::Workspace,
                    MemoryKind::ProviderHeld,
                    MemoryKind::BorrowedView,
                ]
                .map(|kind| snapshot.memory[kind as usize].peak);
                if let Some(previous) = previous_peaks {
                    assert_eq!(peaks, previous);
                }
                previous_peaks = Some(peaks);
            }
            let source = GeneratedSeries::new(100_000, page, crate::test_storage::counter);
            let account = EngineAccounting::default().query();
            let control = Control::default();
            let bounds = TimeBounds {
                start_ms: 1,
                end_ms: 100_000_000,
            };
            let mut options = average_options();
            options.matrix = Some(MatrixWindow {
                first_end_ms: bounds.end_ms,
                end_ms: bounds.end_ms,
                range_ms: bounds.end_ms,
                data_bounds: bounds,
                ..options.matrix.unwrap()
            });
            let output = interrupt_during(&account, &control, || {
                fold(&source, bounds, kind, options, &control, &account)
            });
            assert!(matches!(
                output,
                Err(StorageError::Interrupted(Interrupted::Cancelled))
            ));
            assert!(source.counters.samples_returned.load(Ordering::Relaxed) > 0);
            assert_eq!(account.snapshot().statistics.samples.samples_read, 0);
            drop(output);
            assert_average_closed(&source, &account);
        }
    }

    #[test]
    fn streamed_membership_and_average_counts_preserve_u32_rollover() {
        let account = EngineAccounting::default().query();
        let control = Control::default();
        let prefix = u64::from(u32::MAX);
        let sample = SampleRef {
            time_ms: (prefix + 1) as i64,
            start_time_ms: 0,
            value: SampleValueRef::Float(1.0),
        };
        let mut count = FoldStep::new(FoldKind::Count, false);
        count.count = prefix;
        count.receive(sample, &control, &account).unwrap();
        let result = count.finish_pass(&control, &account).unwrap().unwrap();
        assert!(result.nonempty);
        let Some(OwnedValue::Float(value)) = result.value else {
            panic!("count result");
        };
        assert_eq!(value.to_bits(), 4_294_967_296.0f64.to_bits());

        let mut average = NumericalFold::new(FoldKind::Avg).unwrap();
        if let NumericalFold::Average { count, sum, .. } = &mut average {
            // Compress a prefix of identical values into its sufficient state.
            *count = prefix;
            *sum = prefix as f64;
        }
        average.add(1.0);
        assert_eq!(average.finish(FoldKind::Avg).to_bits(), 1.0f64.to_bits());

        let histogram = FloatHistogram {
            count: prefix as f64,
            sum: prefix as f64,
            zero_count: prefix as f64,
            ..FloatHistogram::default()
        };
        let mut average = NativeFold::new(
            FoldKind::Avg,
            retain_histogram(
                SampleValueRef::FloatHistogram(histogram.as_ref()),
                &control,
                &account,
            )
            .unwrap(),
        );
        average.count = prefix;
        let next = FloatHistogram {
            count: 1.0,
            sum: 1.0,
            zero_count: 1.0,
            ..FloatHistogram::default()
        };
        average.add(next.as_ref(), &control, &account).unwrap();
        let result = average.finish(&control, &account).unwrap();
        let Some(OwnedValue::Histogram(value)) = result.value else {
            panic!("native average");
        };
        assert_eq!(value.as_ref().count.to_bits(), 1.0f64.to_bits());
        assert_eq!(value.as_ref().sum.to_bits(), 1.0f64.to_bits());
        assert_eq!(value.as_ref().zero_count.to_bits(), 1.0f64.to_bits());
        drop(value);
        account.snapshot().assert_memory_released();
    }

    #[test]
    fn owned_fold_ties_preserve_finite_consumers_and_reject_only_nonadvancing_merges() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let control = Control::default();
        let histogram = FloatHistogram {
            count: 7.0,
            ..FloatHistogram::default()
        };
        let points = [
            SampleRef {
                time_ms: 1000,
                start_time_ms: 0,
                value: SampleValueRef::Float(2.0),
            },
            SampleRef {
                time_ms: 1000,
                start_time_ms: 0,
                value: SampleValueRef::FloatHistogram(histogram.as_ref()),
            },
        ];
        for kind in [
            FoldKind::First,
            FoldKind::Last,
            FoldKind::Count,
            FoldKind::Changes,
            FoldKind::Resets,
        ] {
            let mut step = FoldStep::new(kind, true);
            step.receive(points[0], &control, &account).unwrap();
            let received = step.receive(points[1], &control, &account);
            if matches!(kind, FoldKind::Changes | FoldKind::Resets) {
                assert_eq!(
                    received,
                    Err(FoldError::NonAdvancingMerge {
                        kind,
                        time_ms: 1000
                    })
                );
            } else {
                received.unwrap();
                let result = step.finish_pass(&control, &account).unwrap().unwrap();
                match (kind, result.value.unwrap()) {
                    (FoldKind::First | FoldKind::Last, OwnedValue::Histogram(value)) => {
                        assert_eq!(value.as_ref().count, 7.0)
                    }
                    (FoldKind::Count, OwnedValue::Float(value)) => assert_eq!(value, 2.0),
                    _ => panic!("typed fold output"),
                }
            }
        }
        for kind in [FoldKind::Changes, FoldKind::Resets] {
            let mut step = FoldStep::new(kind, false);
            step.receive(points[0], &control, &account).unwrap();
            step.receive(points[0], &control, &account).unwrap();
            let result = step.finish_pass(&control, &account).unwrap().unwrap();
            assert!(matches!(result.value, Some(OwnedValue::Float(0.0))));
        }
        account.snapshot().assert_memory_released();
    }

    #[test]
    fn owned_native_fold_waits_for_complete_membership_before_requesting_arithmetic() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let control = Control::default();
        let histogram = FloatHistogram {
            count: 2.0,
            sum: 3.0,
            ..FloatHistogram::default()
        };
        let sample = SampleRef {
            time_ms: 1000,
            start_time_ms: 0,
            value: SampleValueRef::FloatHistogram(histogram.as_ref()),
        };
        for kind in [FoldKind::Sum, FoldKind::Avg] {
            {
                let mut step = FoldStep::new(kind, false);
                step.receive(sample, &control, &account).unwrap();
                step.receive(
                    SampleRef {
                        time_ms: 2000,
                        value: SampleValueRef::Float(1.0),
                        ..sample
                    },
                    &control,
                    &account,
                )
                .unwrap();
                assert!(step.native.is_none());
                let result = step.finish_pass(&control, &account).unwrap().unwrap();
                assert!(result.value.is_none());
                assert_eq!(
                    result.annotations,
                    [Some(AnnotationKind::MixedFloatsHistograms), None]
                );
            }
            {
                let mut step = FoldStep::new(kind, false);
                step.receive(sample, &control, &account).unwrap();
                step.receive(
                    SampleRef {
                        time_ms: 2000,
                        ..sample
                    },
                    &control,
                    &account,
                )
                .unwrap();
                assert!(step.finish_pass(&control, &account).unwrap().is_none());
                for time_ms in [1000, 2000] {
                    step.receive(SampleRef { time_ms, ..sample }, &control, &account)
                        .unwrap();
                }
                let result = step.finish_pass(&control, &account).unwrap().unwrap();
                let Some(OwnedValue::Histogram(value)) = result.value else {
                    panic!("native fold result")
                };
                let factor = if kind == FoldKind::Sum { 2.0 } else { 1.0 };
                assert_eq!(value.as_ref().count, 2.0 * factor);
                assert_eq!(value.as_ref().sum, 3.0 * factor);
            }
            account.snapshot().assert_memory_released();
        }
    }

    fn large_native_sample(index: usize) -> Sample {
        Sample {
            time_ms: 1000 + index as i64 * 1000,
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(FloatHistogram {
                count: 16_384.0,
                sum: 16_384.0,
                positive_spans: Some(
                    vec![Span {
                        offset: 0,
                        length: 16_384,
                    }]
                    .into(),
                ),
                positive_buckets: Some(vec![1.0; 16_384].into()),
                ..FloatHistogram::default()
            }),
        }
    }

    #[test]
    fn native_range_retention_interrupts_and_closes_its_page_cursor() {
        for kind in [
            FoldKind::First,
            FoldKind::Last,
            FoldKind::Sum,
            FoldKind::Avg,
            FoldKind::Changes,
            FoldKind::Resets,
        ] {
            let engine = EngineAccounting::default();
            let account = engine.query();
            let control = Control::default();
            let series = GeneratedSeries::new(2, 1, large_native_sample);
            let result = interrupt_during(&account, &control, || {
                fold(
                    &series,
                    TimeBounds {
                        start_ms: 1000,
                        end_ms: 2000,
                    },
                    kind,
                    FoldOptions {
                        start_timestamps: true,
                        matrix: None,
                        anchor_start_ms: None,
                    },
                    &control,
                    &account,
                )
            });
            assert!(matches!(
                result,
                Err(StorageError::Interrupted(Interrupted::Cancelled))
            ));
            assert_eq!(
                series.counters.opened.load(Ordering::Relaxed),
                series.counters.closed.load(Ordering::Relaxed)
            );
            assert_eq!(series.counters.peak.load(Ordering::Relaxed), 1);
            account.snapshot().assert_memory_released();
            drop(account);
            engine.snapshot().assert_memory_released();
        }
    }
}
