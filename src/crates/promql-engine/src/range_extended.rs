// SPDX-License-Identifier: GPL-3.0-or-later
// Pinned Prometheus functions.go:71-442 and engine.go:1770-1879,2891-2957,4946-4993; see NOTICE.
use crate::{
    accounting::{MemoryKind, QueryAccounting},
    annotations::{AnnotationKind, HistogramOperation},
    histogram::{CUSTOM_BUCKETS_SCHEMA, FloatHistogramRef, GAUGE, HistogramError},
    histogram_counter::detect_reset_with,
    histogram_work::{HistogramEvaluationError, HistogramWork},
    matrix_reader::{Acquisition, MatrixWindow, acquire},
    numerical::{source_add, source_div, source_mul, source_sub},
    range_float::{RateInput, RateKind},
    range_rates::RateOutput,
    result::{OwnedHistogram, OwnedValue},
    storage::{Control, Interrupted, Series, StorageError},
    value::{SampleRef, SampleValueRef},
};

struct Reader<'a, S> {
    series: &'a S,
    input: RateInput,
    matrix: MatrixWindow,
    control: &'a Control,
    account: &'a QueryAccounting,
}
impl<S: Series> Reader<'_, S> {
    fn walk<E: From<StorageError> + From<Interrupted>>(
        &self,
        mut visit: impl for<'a> FnMut(u64, SampleRef<'a>) -> Result<(), E>,
    ) -> Result<Acquisition, E> {
        let mut position = 0;
        acquire::<_, E>(
            self.series,
            self.input.bounds(),
            self.matrix,
            self.control,
            self.account,
            |sample| {
                self.control.check()?;
                self.account.work(1);
                visit(position, sample)?;
                position += 1;
                Ok(())
            },
        )
    }

    fn describe(&self) -> Result<Description, StorageError> {
        let mut result = Description::default();
        let acquisition = self.walk::<StorageError>(|index, sample| {
            result.observe(index, sample, self.input);
            Ok(())
        })?;
        result.histograms_allocated = acquisition.histograms_allocated;
        result.progress = Some(acquisition.progress);
        Ok(result)
    }

    fn operands(
        &self,
    ) -> Operands<'_, impl FnMut(&mut Visit<'_>) -> Result<(), StorageError> + '_> {
        Operands {
            input: self.input,
            control: self.control,
            account: self.account,
            #[cfg(any(test, feature = "qualification"))]
            row: None,
            visit: |emit: &mut Visit<'_>| self.walk::<StorageError>(emit).map(drop),
        }
    }
}

type Visit<'a> = dyn for<'s> FnMut(u64, SampleRef<'s>) -> Result<(), StorageError> + 'a;

struct Operands<'a, V> {
    input: RateInput,
    control: &'a Control,
    account: &'a QueryAccounting,
    #[cfg(any(test, feature = "qualification"))]
    row: Option<&'a crate::streaming::Row<'a>>,
    visit: V,
}

impl<'a, E, V> Operands<'a, V>
where
    E: From<StorageError> + From<Interrupted>,
    V: FnMut(&mut Visit<'_>) -> Result<(), E>,
{
    fn work(&self) -> HistogramWork<'a> {
        #[cfg(any(test, feature = "qualification"))]
        if let Some(row) = self.row {
            return HistogramWork::streaming(row);
        }
        HistogramWork::new(self.control, self.account)
    }

    fn point(&mut self, index: u64) -> Result<Point, E> {
        let mut point = None;
        (self.visit)(&mut |position, sample| {
            if position == index {
                let owned = {
                    #[cfg(any(test, feature = "qualification"))]
                    if let Some(row) = self.row {
                        OwnedValue::from_sample_streaming(sample.value, row, MemoryKind::Workspace)?
                    } else {
                        OwnedValue::from_sample_checked(
                            sample.value,
                            self.control,
                            self.account,
                            MemoryKind::Workspace,
                        )?
                    }
                    #[cfg(not(any(test, feature = "qualification")))]
                    {
                        OwnedValue::from_sample_checked(
                            sample.value,
                            self.control,
                            self.account,
                            MemoryKind::Workspace,
                        )?
                    }
                };
                let value = crate::statistics::ValueParts::new(owned, self.account);
                point = Some(Point {
                    time: sample.time_ms,
                    value: value.value,
                    float_samples: value.float_samples,
                });
            }
            Ok(())
        })?;
        point.ok_or_else(|| StorageError::Invalid("provider replay changed sample count").into())
    }

    fn validate_native(
        &mut self,
        selected: Selected,
        counter: bool,
        output: &mut RateOutput,
    ) -> Result<bool, E> {
        let mut custom = None;
        let mut valid = true;
        (self.visit)(&mut |index, sample| {
            if !valid || index < selected.first || index > selected.last {
                return Ok(());
            }
            let (schema, hint) = match sample.value {
                SampleValueRef::FloatHistogram(h) => (h.schema, h.reset_hint),
                SampleValueRef::IntegerHistogram(h) => (h.schema, h.reset_hint),
                SampleValueRef::Float(_) => return Err(changed_kind()),
            };
            let uses_custom = schema == CUSTOM_BUCKETS_SCHEMA;
            if custom.is_some_and(|first| first != uses_custom) {
                output.note(AnnotationKind::MixedExponentialCustomHistograms);
                valid = false;
                return Ok(());
            }
            custom = Some(uses_custom);
            if counter && hint == GAUGE {
                output.note(AnnotationKind::NativeHistogramNotCounter);
            }
            Ok(())
        })?;
        Ok(valid)
    }

    fn boundary(
        &mut self,
        index: u64,
        left: bool,
        smoothed: bool,
        counter: bool,
        output: &mut RateOutput,
    ) -> Result<Option<crate::statistics::ValueParts>, E> {
        let mut point = self.point(index)?;
        let time = if left {
            self.input.range_start_ms
        } else {
            self.input.range_end_ms
        };
        if smoothed && left && point.time < time {
            let next = self.point(index + 1)?;
            return Ok(self.interpolate(point, next, time, counter, output)?);
        }
        if smoothed && !left && index > 0 && point.time > time {
            let previous = self.point(index - 1)?;
            return Ok(self.interpolate(previous, point, time, counter, output)?);
        }
        // Original operands retain their fields until the source's Copy site.
        if let OwnedValue::Histogram(value) = &mut point.value {
            value.normalize_copy_fields();
        }
        Ok(Some(point.into_parts()))
    }

    fn interpolate(
        &self,
        mut first: Point,
        mut second: Point,
        time: i64,
        counter: bool,
        output: &mut RateOutput,
    ) -> Result<Option<crate::statistics::ValueParts>, StorageError> {
        if matches!(first.value, OwnedValue::Histogram(_)) {
            let exact = if time == first.time {
                Some(&mut first.value)
            } else if time == second.time {
                Some(&mut second.value)
            } else {
                None
            };
            if let Some(OwnedValue::Histogram(value)) = exact {
                value.normalize_copy_fields();
                return Ok(Some(if time == first.time {
                    first.into_parts()
                } else {
                    second.into_parts()
                }));
            }
        }
        let elapsed = time.wrapping_sub(first.time) as f64;
        let interval = second.time.wrapping_sub(first.time) as f64;
        match (first.value, second.value) {
            (OwnedValue::Float(first), OwnedValue::Float(second)) => {
                let value = interpolate_float(first, second, elapsed, interval, counter);
                Ok(Some(crate::statistics::ValueParts::new(
                    OwnedValue::Float(value),
                    self.account,
                )))
            }
            (OwnedValue::Histogram(first), OwnedValue::Histogram(mut second)) => {
                let fraction = source_div(elapsed, interval);
                let reset =
                    counter && detect_reset_with(second.as_ref(), first.as_ref(), self.work())?;
                second.normalize_copy_fields();
                if !reset
                    && !arithmetic_with_work(
                        &mut second,
                        first.as_ref(),
                        true,
                        output,
                        self.work(),
                    )?
                {
                    return Ok(None);
                }
                second.mul_with_work(fraction, self.work())?;
                if !reset
                    && !arithmetic_with_work(
                        &mut second,
                        first.as_ref(),
                        false,
                        output,
                        self.work(),
                    )?
                {
                    return Ok(None);
                }
                Ok(Some(crate::statistics::ValueParts {
                    value: OwnedValue::Histogram(second),
                    float_samples: None,
                }))
            }
            _ => Err(changed_kind()),
        }
    }

    fn float_correction(&mut self, selected: Selected, left: f64, right: f64) -> Result<f64, E> {
        let first = selected.first + u64::from(selected.first_time <= self.input.range_start_ms);
        let end = selected.last + u64::from(selected.last_time < self.input.range_end_ms);
        assert!(first <= end, "source float correction slice");
        let mut previous = left;
        let _previous_samples = crate::statistics::OwnedSamples::new(self.account, 1);
        let mut correction = 0.0;
        (self.visit)(&mut |index, sample| {
            if index < first || index >= end {
                return Ok(());
            }
            let SampleValueRef::Float(value) = sample.value else {
                return Err(changed_kind());
            };
            add_float_reset(&mut correction, previous, value);
            previous = value;
            Ok(())
        })?;
        add_float_reset(&mut correction, previous, right);
        Ok(correction)
    }

    fn native_correction(
        &mut self,
        selected: Selected,
        left: &OwnedHistogram,
        right: &OwnedHistogram,
        smoothed: bool,
        output: &mut RateOutput,
    ) -> Result<Correction, E> {
        let mut first = selected.first + 1;
        let mut previous = None;
        if smoothed && selected.first_time < self.input.range_start_ms {
            let a = self.point(selected.first)?;
            let b = self.point(selected.first + 1)?;
            let (OwnedValue::Histogram(a), OwnedValue::Histogram(b)) = (a.value, b.value) else {
                return Err(changed_kind().into());
            };
            if detect_reset_with(b.as_ref(), a.as_ref(), self.work()).map_err(StorageError::from)? {
                first += 1;
                previous = Some(b);
            }
        }
        if first > selected.last {
            return Ok(Correction::Complete(None));
        }
        let mut correction = None;
        let mut valid = true;
        let account = self.account;
        let work = self.work();
        (self.visit)(&mut |index, sample| {
            if !valid || index < first || index >= selected.last {
                return Ok(());
            }
            let mut converted = None;
            let current = match sample.value {
                SampleValueRef::FloatHistogram(value) => value,
                SampleValueRef::IntegerHistogram(_) => {
                    converted = Some(retain_histogram_with(sample.value, account, work)?);
                    converted.as_ref().unwrap().as_ref()
                }
                SampleValueRef::Float(_) => return Err(changed_kind()),
            };
            let prior = previous.as_ref().unwrap_or(left).as_ref();
            if detect_reset_with(current, prior, work)? {
                valid = add_correction_with(&mut correction, prior, output, account, work)?;
            }
            if !valid {
                return Ok(());
            }
            if let Some(converted) = converted {
                previous = Some(converted);
            } else {
                // Pointer retention must not apply the source's separate Copy normalization.
                previous = Some(retain_histogram_with(sample.value, account, work)?);
            }
            Ok(())
        })?;
        if valid {
            let prior = previous.as_ref().unwrap_or(left).as_ref();
            if detect_reset_with(right.as_ref(), prior, work).map_err(StorageError::from)? {
                valid = add_correction_with(&mut correction, prior, output, account, work)?;
            }
        }
        if !valid {
            return Ok(Correction::Omit);
        }
        Ok(Correction::Complete(correction))
    }
}

fn interpolate_float(mut left: f64, right: f64, elapsed: f64, interval: f64, counter: bool) -> f64 {
    if counter && right < left {
        left = 0.;
    }
    // The pinned implementation divides after multiplying the difference.
    source_add(
        left,
        source_div(source_mul(source_sub(right, left), elapsed), interval),
    )
}

fn add_float_reset(correction: &mut f64, prior: f64, next: f64) {
    if next < prior {
        *correction = source_add(*correction, prior);
    }
}

fn extended_float_value(
    kind: RateKind,
    range_ns: i64,
    left: f64,
    right: f64,
    correction: f64,
) -> f64 {
    let mut difference = source_sub(right, left);
    if kind != RateKind::Delta {
        difference = source_add(difference, correction);
    }
    if kind == RateKind::Rate {
        difference = source_div(difference, crate::frontend::number::seconds(range_ns));
    }
    difference
}

/// A float after both smoothed boundaries can supply raw matrix endpoints, but cannot yield a rate.
#[cfg(any(test, feature = "qualification"))]
#[derive(Clone, Copy, Default, PartialEq)]
enum FloatBracket {
    #[default]
    Empty,
    BeforeStart,
    Productive,
    AfterEnd,
}

#[cfg(any(test, feature = "qualification"))]
#[derive(Clone, Copy, Default)]
pub(crate) struct ExtendedFloats {
    bracket: FloatBracket,
    previous_time: i64,
    previous: f64,
    left: f64,
    correction: f64,
}

#[cfg(any(test, feature = "qualification"))]
impl ExtendedFloats {
    pub(crate) fn captures(&self) -> u64 {
        match self.bracket {
            FloatBracket::Empty => 0,
            FloatBracket::BeforeStart => 1,
            FloatBracket::Productive | FloatBracket::AfterEnd => 2,
        }
    }

    pub(crate) fn receive(
        &mut self,
        time: i64,
        value: f64,
        start: i64,
        end: i64,
        kind: RateKind,
        smoothed: bool,
    ) {
        let has_previous = self.bracket != FloatBracket::Empty;
        if has_previous && self.previous_time >= end {
            return;
        }
        if time <= start {
            self.bracket = FloatBracket::BeforeStart;
            self.previous_time = time;
            self.previous = value;
            return;
        }
        let counter = kind != RateKind::Delta;
        let boundary = |at: i64| {
            interpolate_float(
                self.previous,
                value,
                at.wrapping_sub(self.previous_time) as f64,
                time.wrapping_sub(self.previous_time) as f64,
                counter,
            )
        };
        let right = if smoothed && has_previous && time > end {
            boundary(end)
        } else {
            value
        };
        let prior = if matches!(
            self.bracket,
            FloatBracket::Empty | FloatBracket::BeforeStart
        ) {
            self.left = if !has_previous {
                value
            } else if smoothed && self.previous_time < start {
                boundary(start)
            } else {
                self.previous
            };
            self.bracket = if smoothed && !has_previous && time > end {
                FloatBracket::AfterEnd
            } else {
                FloatBracket::Productive
            };
            self.left
        } else {
            self.previous
        };
        if counter {
            add_float_reset(&mut self.correction, prior, right);
        }
        self.previous_time = time;
        self.previous = right;
    }

    fn boundaries(&self) -> Option<(f64, f64, f64)> {
        matches!(
            self.bracket,
            FloatBracket::Productive | FloatBracket::AfterEnd
        )
        .then_some((self.left, self.previous, self.correction))
    }

    pub(crate) fn rate(&self, kind: RateKind, range_ns: i64) -> Option<f64> {
        (self.bracket == FloatBracket::Productive).then(|| {
            extended_float_value(kind, range_ns, self.left, self.previous, self.correction)
        })
    }
}

/// Keep the two extended-range boundaries and chronological counter resets during one scan.
#[cfg(any(test, feature = "qualification"))]
pub(crate) struct ForwardRange {
    input: RateInput,
    kind: RateKind,
    smoothed: bool,
    description: Description,
    floats: ExtendedFloats,
    captures: crate::statistics::OwnedSamples,
}

#[cfg(any(test, feature = "qualification"))]
impl ForwardRange {
    pub(crate) fn new(
        input: RateInput,
        kind: RateKind,
        smoothed: bool,
        account: &QueryAccounting,
    ) -> Self {
        Self {
            input,
            kind,
            smoothed,
            description: Description::default(),
            floats: ExtendedFloats::default(),
            captures: crate::statistics::OwnedSamples::new(account, 0),
        }
    }

    pub(crate) fn receive(&mut self, sample: SampleRef<'_>) {
        self.description
            .observe(self.description.count, sample, self.input);
        if self.description.histograms {
            if self.floats.captures() != 0 {
                self.floats = ExtendedFloats::default();
                self.captures.resize(0);
            }
            return;
        }
        let SampleValueRef::Float(value) = sample.value else {
            unreachable!()
        };
        self.floats.receive(
            sample.time_ms,
            value,
            self.input.range_start_ms,
            self.input.range_end_ms,
            self.kind,
            self.smoothed,
        );
        self.captures.resize(self.floats.captures());
    }

    pub(crate) fn finish<E>(
        self,
        control: &Control,
        account: &QueryAccounting,
        visit: impl FnMut(&mut Visit<'_>) -> Result<(), E>,
    ) -> Result<RateOutput, E>
    where
        E: From<StorageError> + From<Interrupted>,
    {
        let float = self.floats.boundaries();
        Operands {
            input: self.input,
            control,
            account,
            #[cfg(any(test, feature = "qualification"))]
            row: None,
            visit,
        }
        .rate(self.description, self.kind, self.smoothed, float)
    }

    #[cfg(any(test, feature = "qualification"))]
    pub(crate) fn finish_unchecked<E>(
        self,
        row: &crate::streaming::Row,
        visit: impl FnMut(&mut Visit<'_>) -> Result<(), E>,
    ) -> Result<RateOutput, E>
    where
        E: From<StorageError> + From<Interrupted>,
    {
        let float = self.floats.boundaries();
        Operands {
            input: self.input,
            control: row.control,
            account: row.account,
            row: Some(row),
            visit,
        }
        .rate(self.description, self.kind, self.smoothed, float)
    }

    pub(crate) fn receive_matrix(&mut self, sample: SampleRef<'_>) {
        // matrixIterSlice allocates a histogram lane before testing the stale marker.
        self.description.histograms_allocated |= !matches!(sample.value, SampleValueRef::Float(_));
        if !sample.value.is_stale() {
            self.receive(sample);
        }
    }

    pub(crate) fn matrix(&self) -> MatrixOutput {
        if self.description.histograms_allocated {
            return MatrixOutput::Histograms;
        }
        let Some(selected) = self.description.matrix_ends(self.input, self.smoothed) else {
            return MatrixOutput::Empty;
        };
        let (left, right, _) = self
            .floats
            .boundaries()
            .expect("productive float matrix has both boundaries");
        MatrixOutput::floats(self.input, selected, left, right)
    }
}

struct Point {
    time: i64,
    value: OwnedValue,
    float_samples: Option<crate::statistics::OwnedSamples>,
}
impl Point {
    fn into_parts(self) -> crate::statistics::ValueParts {
        crate::statistics::ValueParts {
            value: self.value,
            float_samples: self.float_samples,
        }
    }
}

enum Correction {
    Complete(Option<OwnedHistogram>),
    Omit,
}

#[derive(Default)]
struct Description {
    progress: Option<crate::matrix_reader::Progress>,
    count: u64,
    floats: bool,
    histograms: bool,
    histograms_allocated: bool,
    after_start: Option<(u64, i64)>,
    at_end: Option<(u64, i64)>,
    penultimate_time: Option<i64>,
    last_time: Option<i64>,
}
#[derive(Clone, Copy)]
struct Selected {
    first: u64,
    last: u64,
    first_time: i64,
    last_time: i64,
}
impl Description {
    fn observe(&mut self, index: u64, sample: SampleRef<'_>, input: RateInput) {
        self.floats |= matches!(sample.value, SampleValueRef::Float(_));
        self.histograms |= !matches!(sample.value, SampleValueRef::Float(_));
        if self.after_start.is_none() && sample.time_ms > input.range_start_ms {
            self.after_start = Some((index, self.last_time.unwrap_or(sample.time_ms)));
        }
        if self.at_end.is_none() && sample.time_ms >= input.range_end_ms {
            self.at_end = Some((index, sample.time_ms));
        }
        self.penultimate_time = self.last_time;
        self.last_time = Some(sample.time_ms);
        self.count += 1;
    }

    fn endpoints(&self, smoothed: bool) -> Option<Selected> {
        let last = self.count.checked_sub(1)?;
        let first = self
            .after_start
            .map_or(last, |(index, _)| index.min(last))
            .saturating_sub(1);
        let first_time = self.after_start.map_or_else(
            || self.penultimate_time.or(self.last_time).unwrap(),
            |(_, time)| time,
        );
        let (last, last_time) = if smoothed {
            self.at_end.unwrap_or((last, self.last_time.unwrap()))
        } else {
            (last, self.last_time.unwrap())
        };
        Some(Selected {
            first,
            last,
            first_time,
            last_time,
        })
    }
    fn matrix_ends(&self, input: RateInput, smoothed: bool) -> Option<Selected> {
        self.endpoints(smoothed)
            .filter(|selected| selected.last_time > input.range_start_ms)
    }

    fn select(&self, input: RateInput, smoothed: bool) -> Option<Selected> {
        let selected = self.endpoints(smoothed)?;
        (selected.last_time > input.range_start_ms
            && (!smoothed || selected.first_time <= input.range_end_ms))
            .then_some(selected)
    }
}

fn changed_kind() -> StorageError {
    StorageError::Invalid("provider replay changed sample kinds")
}

fn retain_histogram_with(
    value: SampleValueRef<'_>,
    account: &QueryAccounting,
    work: HistogramWork<'_>,
) -> Result<OwnedHistogram, StorageError> {
    let OwnedValue::Histogram(value) =
        OwnedValue::from_sample_with(value, account, MemoryKind::Workspace, work)?
    else {
        return Err(changed_kind());
    };
    Ok(value)
}

fn arithmetic_with_work(
    base: &mut OwnedHistogram,
    other: FloatHistogramRef<'_>,
    subtract: bool,
    output: &mut RateOutput,
    work: HistogramWork<'_>,
) -> Result<bool, StorageError> {
    match base.arithmetic_with(other, subtract, work) {
        Ok(flags) => {
            if flags.nhcb_bounds_reconciled {
                output.note(AnnotationKind::MismatchedCustomBuckets(if subtract {
                    HistogramOperation::Subtraction
                } else {
                    HistogramOperation::Addition
                }));
            }
            Ok(true)
        }
        Err(HistogramEvaluationError::Interrupted(error)) => Err(error.into()),
        Err(HistogramEvaluationError::Source(error)) => Err(error),
        Err(HistogramEvaluationError::Arithmetic(error)) => {
            if error == HistogramError::IncompatibleSchema {
                output.note(AnnotationKind::MixedExponentialCustomHistograms);
            }
            Ok(false)
        }
    }
}

fn add_correction_with(
    correction: &mut Option<OwnedHistogram>,
    prior: FloatHistogramRef<'_>,
    output: &mut RateOutput,
    account: &QueryAccounting,
    work: HistogramWork<'_>,
) -> Result<bool, StorageError> {
    if let Some(correction) = correction {
        return arithmetic_with_work(correction, prior, false, output, work);
    }
    let OwnedValue::Histogram(value) = OwnedValue::copy_from_with(
        SampleValueRef::FloatHistogram(prior),
        account,
        MemoryKind::Workspace,
        work,
    )?
    else {
        unreachable!();
    };
    *correction = Some(value);
    Ok(true)
}

fn arithmetic(
    base: &mut OwnedHistogram,
    other: FloatHistogramRef<'_>,
    subtract: bool,
    output: &mut RateOutput,
    control: &Control,
    account: &QueryAccounting,
) -> Result<bool, StorageError> {
    match base.arithmetic_checked(other, subtract, control, account) {
        Ok(flags) => {
            if flags.nhcb_bounds_reconciled {
                output.note(AnnotationKind::MismatchedCustomBuckets(if subtract {
                    HistogramOperation::Subtraction
                } else {
                    HistogramOperation::Addition
                }));
            }
            Ok(true)
        }
        Err(HistogramEvaluationError::Interrupted(error)) => Err(error.into()),
        Err(HistogramEvaluationError::Source(error)) => Err(error),
        Err(HistogramEvaluationError::Arithmetic(error)) => {
            if error == HistogramError::IncompatibleSchema {
                output.note(AnnotationKind::MixedExponentialCustomHistograms);
            }
            Ok(false)
        }
    }
}

pub(crate) struct MatrixPoints {
    pub(crate) interior: std::ops::Range<u64>,
    pub(crate) left: f64,
    pub(crate) right: f64,
}

pub(crate) enum MatrixOutput {
    Empty,
    Histograms,
    Floats(MatrixPoints),
}

impl MatrixOutput {
    fn floats(input: RateInput, selected: Selected, left: f64, right: f64) -> Self {
        let first = selected.first + u64::from(selected.first_time <= input.range_start_ms);
        let end = selected.last + u64::from(selected.last_time < input.range_end_ms);
        Self::Floats(MatrixPoints {
            interior: first..end,
            left,
            right,
        })
    }

    pub(crate) fn checked(
        &self,
        smoothed: bool,
        prepared: &crate::query_preparation::Prepared<'_>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Option<&MatrixPoints>, crate::evaluator::EvaluationError> {
        use crate::evaluator::EvaluationError;
        let points = match self {
            Self::Empty => return Ok(None),
            Self::Histograms => {
                let modifier = if smoothed { "smoothed" } else { "anchored" };
                return Err(EvaluationError::Runtime(crate::binary_labels::formatted(
                    format_args!("{modifier} modifier is not supported with histograms"),
                    control,
                    account,
                )?));
            }
            Self::Floats(points) => points,
        };
        let (first, end) = (points.interior.start, points.interior.end);
        // Go allocates the result before slicing the original interior.
        let capacity = (end as i64)
            .wrapping_sub(first as i64)
            .max(0)
            .wrapping_add(2);
        prepared.slice_capacity(capacity, control, account)?;
        if first > end {
            return Err(EvaluationError::WrappedRuntime(
                crate::binary_labels::formatted(
                    format_args!(
                        "unexpected error: runtime error: slice bounds out of range [{first}:{end}]"
                    ),
                    control,
                    account,
                )?,
            ));
        }
        Ok(Some(points))
    }
}

pub(crate) struct MatrixExtension<'a, S> {
    reader: Reader<'a, S>,
    pub(crate) output: MatrixOutput,
    endpoint_samples: [Option<crate::statistics::OwnedSamples>; 2],
    sample_units: u64,
}
impl<S: Series> MatrixExtension<'_, S> {
    pub(crate) fn sample_units(&self) -> u64 {
        self.sample_units
    }
    pub(crate) fn visit<E: From<StorageError> + From<Interrupted>>(
        self,
        mut visit: impl FnMut(i64, f64) -> Result<(), E>,
    ) -> Result<(), E> {
        let MatrixOutput::Floats(points) = self.output else {
            return Ok(());
        };
        visit(self.reader.input.range_start_ms, points.left)?;
        self.reader.walk::<E>(|index, sample| {
            if points.interior.contains(&index) {
                let SampleValueRef::Float(value) = sample.value else {
                    return Err(changed_kind().into());
                };
                visit(sample.time_ms, value)?;
            }
            Ok(())
        })?;
        visit(self.reader.input.range_end_ms, points.right)
    }
}

pub(crate) fn matrix<'a, S: Series>(
    series: &'a S,
    input: RateInput,
    matrix: MatrixWindow,
    smoothed: bool,
    control: &'a Control,
    account: &'a QueryAccounting,
) -> Result<MatrixExtension<'a, S>, StorageError> {
    let reader = Reader {
        series,
        input,
        matrix,
        control,
        account,
    };
    let description = reader.describe()?;
    let mut extension = MatrixExtension {
        reader,
        output: MatrixOutput::Empty,
        endpoint_samples: [None, None],
        sample_units: description
            .progress
            .map_or(0, |progress| progress.sample_units),
    };
    // Even an admitted stale histogram allocates the source histogram lane.
    if description.histograms_allocated {
        extension.output = MatrixOutput::Histograms;
        return Ok(extension);
    }
    let Some(selected) = description.matrix_ends(input, smoothed) else {
        return Ok(extension);
    };
    let mut output = RateOutput::default();
    let Some(left) =
        extension
            .reader
            .operands()
            .boundary(selected.first, true, smoothed, false, &mut output)?
    else {
        return Err(changed_kind());
    };
    let Some(right) =
        extension
            .reader
            .operands()
            .boundary(selected.last, false, smoothed, false, &mut output)?
    else {
        return Err(changed_kind());
    };
    let (OwnedValue::Float(left_value), OwnedValue::Float(right_value)) = (left.value, right.value)
    else {
        return Err(changed_kind());
    };
    extension.endpoint_samples = [left.float_samples, right.float_samples];
    extension.output = MatrixOutput::floats(input, selected, left_value, right_value);
    Ok(extension)
}

pub(crate) fn smooth_input(
    time: i64,
    lookback_ns: i64,
    data_bounds: Option<crate::storage::TimeBounds>,
) -> RateInput {
    let lookback_ms = lookback_ns / 1_000_000;
    RateInput {
        window: crate::range_float::RateWindow {
            start_ms: time.wrapping_sub(lookback_ms),
            end_ms: time.wrapping_add(lookback_ms),
            range_ns: lookback_ns.wrapping_mul(2),
            start_timestamps: false,
        },
        range_start_ms: time,
        range_end_ms: time,
        data_bounds,
    }
}

#[cfg(any(test, feature = "qualification"))]
pub(crate) fn smooth_float(
    lookup: i64,
    previous: Option<(i64, f64)>,
    time: i64,
    value: f64,
) -> Option<f64> {
    if time <= lookup {
        return Some(value);
    }
    previous.map(|(left_time, left)| {
        interpolate_float(
            left,
            value,
            lookup.wrapping_sub(left_time) as f64,
            time.wrapping_sub(left_time) as f64,
            false,
        )
    })
}

/// One float slot holds the left neighbor until the first point at or past the lookup.
#[cfg(any(test, feature = "qualification"))]
pub(crate) struct ForwardSmooth {
    input: RateInput,
    description: Description,
    float: Option<(i64, f64)>,
    capture: crate::statistics::OwnedSamples,
}

#[cfg(any(test, feature = "qualification"))]
impl ForwardSmooth {
    pub(crate) fn new(input: RateInput, account: &QueryAccounting) -> Self {
        Self {
            input,
            description: Description::default(),
            float: None,
            capture: crate::statistics::OwnedSamples::new(account, 0),
        }
    }

    pub(crate) fn receive(&mut self, sample: SampleRef<'_>) {
        let settled = self.description.at_end.is_some();
        self.description
            .observe(self.description.count, sample, self.input);
        if self.description.histograms {
            if self.float.take().is_some() {
                self.capture.resize(0);
            }
            return;
        }
        let SampleValueRef::Float(value) = sample.value else {
            unreachable!()
        };
        if settled {
            return;
        }
        let lookup = self.input.range_end_ms;
        if let Some(value) = smooth_float(lookup, self.float, sample.time_ms, value) {
            if self.float.is_none() {
                self.capture.resize(1);
            }
            self.float = Some((sample.time_ms.min(lookup), value));
        }
    }

    pub(crate) fn finish<E>(
        self,
        control: &Control,
        account: &QueryAccounting,
        visit: impl FnMut(&mut Visit<'_>) -> Result<(), E>,
    ) -> Result<RateOutput, E>
    where
        E: From<StorageError> + From<Interrupted>,
    {
        Operands {
            input: self.input,
            control,
            account,
            #[cfg(any(test, feature = "qualification"))]
            row: None,
            visit,
        }
        .smooth(self.description, self.float.map(|(_, value)| value))
    }
    #[cfg(any(test, feature = "qualification"))]
    pub(crate) fn finish_unchecked<E>(
        self,
        row: &crate::streaming::Row,
        visit: impl FnMut(&mut Visit<'_>) -> Result<(), E>,
    ) -> Result<RateOutput, E>
    where
        E: From<StorageError> + From<Interrupted>,
    {
        Operands {
            input: self.input,
            control: row.control,
            account: row.account,
            row: Some(row),
            visit,
        }
        .smooth(self.description, self.float.map(|(_, value)| value))
    }
}

pub(crate) fn smooth<S: Series>(
    series: &S,
    input: RateInput,
    matrix: MatrixWindow,
    control: &Control,
    account: &QueryAccounting,
) -> Result<RateOutput, StorageError> {
    let reader = Reader {
        series,
        input,
        matrix,
        control,
        account,
    };
    let description = reader.describe()?;
    reader.operands().smooth(description, None)
}

impl<E, V> Operands<'_, V>
where
    E: From<StorageError> + From<Interrupted>,
    V: FnMut(&mut Visit<'_>) -> Result<(), E>,
{
    fn smooth(&mut self, description: Description, float: Option<f64>) -> Result<RateOutput, E> {
        let mut output = RateOutput {
            nonempty: description.count != 0,
            progress: description.progress,
            ..RateOutput::default()
        };
        // Classification covers the complete acquired window, including distant neighbors.
        if description.floats && description.histograms {
            output.note(AnnotationKind::MixedFloatsHistograms);
            return Ok(output);
        }
        if let Some(value) = float {
            output.value = Some(OwnedValue::Float(value));
            output.account_value(self.account);
            return Ok(output);
        }
        let time = self.input.range_end_ms;
        if let Some((index, next_time)) = description.at_end {
            if next_time == time {
                let mut point = self.point(index)?;
                if let OwnedValue::Histogram(value) = &mut point.value {
                    value.normalize_copy_fields();
                }
                output.float_samples = point.float_samples;
                output.value = Some(point.value);
            } else if index > 0 {
                let previous = self.point(index - 1)?;
                let next = self.point(index)?;
                let counter = match (&previous.value, &next.value) {
                    (OwnedValue::Histogram(previous), OwnedValue::Histogram(next)) => {
                        let previous = previous.as_ref();
                        let next = next.as_ref();
                        if (previous.schema == CUSTOM_BUCKETS_SCHEMA)
                            != (next.schema == CUSTOM_BUCKETS_SCHEMA)
                        {
                            output.note(AnnotationKind::MixedExponentialCustomHistograms);
                            return Ok(output);
                        }
                        previous.reset_hint != GAUGE || next.reset_hint != GAUGE
                    }
                    _ => false,
                };
                if let Some(value) = self.interpolate(previous, next, time, counter, &mut output)? {
                    output.float_samples = value.float_samples;
                    output.value = Some(value.value);
                }
            }
        } else if let Some(index) = description.count.checked_sub(1) {
            let mut point = self.point(index)?;
            if let OwnedValue::Histogram(value) = &mut point.value {
                value.normalize_copy_fields();
                value.set_reset_hint(crate::histogram::UNKNOWN_RESET);
            }
            output.float_samples = point.float_samples;
            output.value = Some(point.value);
        }
        output.account_value(self.account);
        Ok(output)
    }
}

pub(crate) fn evaluate<S: Series>(
    series: &S,
    input: RateInput,
    kind: RateKind,
    smoothed: bool,
    matrix: MatrixWindow,
    control: &Control,
    account: &QueryAccounting,
) -> Result<RateOutput, StorageError> {
    let reader = Reader {
        series,
        input,
        matrix,
        control,
        account,
    };
    let description = reader.describe()?;
    reader.operands().rate(description, kind, smoothed, None)
}

impl<E, V> Operands<'_, V>
where
    E: From<StorageError> + From<Interrupted>,
    V: FnMut(&mut Visit<'_>) -> Result<(), E>,
{
    fn rate(
        &mut self,
        description: Description,
        kind: RateKind,
        smoothed: bool,
        float: Option<(f64, f64, f64)>,
    ) -> Result<RateOutput, E> {
        let mut output = RateOutput {
            nonempty: description.count != 0,
            progress: description.progress,
            ..RateOutput::default()
        };
        if description.floats && description.histograms {
            output.note(AnnotationKind::MixedFloatsHistograms);
            return Ok(output);
        }
        let Some(selected) = description.select(self.input, smoothed) else {
            return Ok(output);
        };
        if let Some((left, right, correction)) = float {
            output.value = Some(OwnedValue::Float(extended_float_value(
                kind,
                self.input.window.range_ns,
                left,
                right,
                correction,
            )));
            output.account_value(self.account);
            return Ok(output);
        }
        let counter = kind != RateKind::Delta;
        if description.histograms && !self.validate_native(selected, counter, &mut output)? {
            return Ok(output);
        }
        let Some(left) = self.boundary(selected.first, true, smoothed, counter, &mut output)?
        else {
            return Ok(output);
        };
        let Some(right) = self.boundary(selected.last, false, smoothed, counter, &mut output)?
        else {
            return Ok(output);
        };
        let value = match (left.value, right.value) {
            (OwnedValue::Float(left), OwnedValue::Float(right)) => {
                let correction = if counter {
                    self.float_correction(selected, left, right)?
                } else {
                    0.
                };
                OwnedValue::Float(extended_float_value(
                    kind,
                    self.input.window.range_ns,
                    left,
                    right,
                    correction,
                ))
            }
            (OwnedValue::Histogram(left), OwnedValue::Histogram(right)) => {
                if !counter
                    && (left.as_ref().reset_hint != GAUGE || right.as_ref().reset_hint != GAUGE)
                {
                    output.note(AnnotationKind::NativeHistogramNotGauge);
                }
                let mut result = right.copy_checked(self.control, self.account)?;
                if !arithmetic(
                    &mut result,
                    left.as_ref(),
                    true,
                    &mut output,
                    self.control,
                    self.account,
                )? {
                    return Ok(output);
                }
                if counter {
                    match self.native_correction(selected, &left, &right, smoothed, &mut output)? {
                        Correction::Omit => return Ok(output),
                        Correction::Complete(Some(correction)) => {
                            if !arithmetic(
                                &mut result,
                                correction.as_ref(),
                                false,
                                &mut output,
                                self.control,
                                self.account,
                            )? {
                                return Ok(output);
                            }
                        }
                        Correction::Complete(None) => (),
                    }
                }
                if kind == RateKind::Rate {
                    result.div_checked(
                        crate::frontend::number::seconds(self.input.window.range_ns),
                        self.control,
                        self.account,
                    )?;
                }
                result.set_reset_hint(GAUGE);
                result.compact_checked(self.control, self.account)?;
                OwnedValue::Histogram(result)
            }
            _ => return Err(changed_kind().into()),
        };
        output.value = Some(value);
        output.account_value(self.account);
        Ok(output)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::range_float::RateWindow;

    #[test]
    fn completed_lane_search_preserves_ordinals_above_u32() {
        let boundary = u64::from(u32::MAX) + 1;
        let input = RateInput {
            window: RateWindow {
                start_ms: 0,
                end_ms: 10,
                range_ns: 10_000_000,
                start_timestamps: false,
            },
            range_start_ms: 0,
            range_end_ms: 10,
            data_bounds: None,
        };
        // A completed-lane descriptor exercises the boundary without retaining its history.
        let description = Description {
            progress: None,
            count: boundary + 4,
            floats: true,
            histograms: false,
            histograms_allocated: false,
            after_start: Some((boundary + 1, 0)),
            at_end: Some((boundary + 2, 10)),
            penultimate_time: Some(10),
            last_time: Some(11),
        };
        for (smoothed, last) in [(false, boundary + 3), (true, boundary + 2)] {
            let selected = description.select(input, smoothed).unwrap();
            assert_eq!(selected.first, boundary);
            assert_eq!(selected.last, last);
            assert_eq!(selected.first_time, 0);
            assert_eq!(selected.last_time, if smoothed { 10 } else { 11 });
        }
    }
}
