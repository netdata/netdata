// SPDX-License-Identifier: GPL-3.0-or-later
// Pinned Prometheus functions.go:71-442 and engine.go:1770-1879,2891-2957,4946-4993; see NOTICE.
use crate::{
    base::accounting::{AccountedBox, AllocationContext, MemoryKind, QueryAccounting},
    functions::range::float::{RateInput, RateKind},
    functions::range::rates::RateOutput,
    histogram::counter::detect_reset_with,
    histogram::work::{HistogramEvaluationError, HistogramWork},
    histogram::{CUSTOM_BUCKETS_SCHEMA, FloatHistogramRef, GAUGE, HistogramError},
    model::annotations::{AnnotationKind, HistogramOperation},
    model::result::{OwnedHistogram, OwnedValue},
    model::value::{SampleRef, SampleValueRef},
    storage::{Control, Interrupted, StorageError},
    support::numerical::{source_add, source_div, source_mul, source_sub},
};

type Visit<'a> = dyn for<'s> FnMut(u64, SampleRef<'s>) -> Result<(), StorageError> + 'a;

struct Operands<'a, V> {
    input: RateInput,
    control: &'a Control,
    account: &'a QueryAccounting,
    row: Option<&'a crate::eval::streaming::Row<'a>>,
    visit: V,
}

impl<'a, E, V> Operands<'a, V>
where
    E: From<StorageError> + From<Interrupted>,
    V: FnMut(&mut Visit<'_>) -> Result<(), E>,
{
    fn work(&self) -> HistogramWork<'a> {
        if let Some(row) = self.row {
            return HistogramWork::streaming(row);
        }
        HistogramWork::new(self.control, self.account)
    }

    fn point(&mut self, index: u64) -> Result<Point, E> {
        let mut point = None;
        let work = self.work();
        let account = self.account;
        (self.visit)(&mut |position, sample| {
            if position == index {
                let owned = OwnedValue::from_sample_with(
                    sample.value,
                    account,
                    MemoryKind::Workspace,
                    work,
                )?;
                let value = crate::base::statistics::ValueParts::new(owned, account);
                point = Some(Point {
                    time: sample.time_ms,
                    value: value.value,
                    float_samples: value.float_samples,
                });
            }
            Ok(())
        })?;
        point.ok_or_else(|| changed_count().into())
    }

    fn interpolate(
        &self,
        mut first: Point,
        mut second: Point,
        time: i64,
        counter: bool,
        output: &mut RateOutput,
    ) -> Result<Option<crate::base::statistics::ValueParts>, StorageError> {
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
                Ok(Some(crate::base::statistics::ValueParts::new(
                    OwnedValue::Float(value),
                    self.account,
                )))
            }
            (OwnedValue::Histogram(first), OwnedValue::Histogram(second)) => {
                let (histogram, _) = interpolate_histogram(
                    first.as_ref(),
                    second,
                    source_div(elapsed, interval),
                    counter,
                    output,
                    self.work(),
                )?;
                Ok(histogram.map(|value| crate::base::statistics::ValueParts {
                    value: OwnedValue::Histogram(value),
                    float_samples: None,
                }))
            }
            _ => Err(changed_kind()),
        }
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
#[derive(Clone, Copy, Default, PartialEq)]
enum FloatBracket {
    #[default]
    Empty,
    BeforeStart,
    Productive,
    AfterEnd,
}

#[derive(Clone, Copy, Default)]
pub(crate) struct ExtendedFloats {
    bracket: FloatBracket,
    previous_time: i64,
    previous: f64,
    left: f64,
    correction: f64,
}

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
pub(crate) struct ForwardRange {
    input: RateInput,
    kind: RateKind,
    smoothed: bool,
    description: Description,
    floats: ExtendedFloats,
    captures: crate::base::statistics::OwnedSamples,
}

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
            captures: crate::base::statistics::OwnedSamples::new(account, 0),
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

    pub(crate) fn capture(
        &mut self,
        native: &mut NativeRange,
        sample: SampleRef<'_>,
        row: &crate::eval::streaming::Row,
    ) {
        self.receive(sample);
        if self.description.floats {
            native.0 = None;
        } else {
            native.receive(self, sample, row);
        }
    }

    pub(crate) fn finish_with<E>(
        self,
        row: &crate::eval::streaming::Row,
        mut visit: impl FnMut(&mut Visit<'_>) -> Result<(), E>,
    ) -> Result<RateOutput, E>
    where
        E: From<StorageError>,
    {
        let mut native = NativeRange::default();
        if self.description.histograms
            && !self.description.floats
            && let Some(selected) = self.description.select(self.input, self.smoothed)
        {
            // A retained window uses the same fold. Check that the selected
            // replay still supplies every native operand, including both ends.
            let mut next = selected.first;
            visit(&mut |index, sample| {
                if index < selected.first || index > selected.last {
                    return Ok(());
                }
                if index != next {
                    return Err(changed_count());
                }
                if matches!(sample.value, SampleValueRef::Float(_)) {
                    return Err(changed_kind());
                }
                native.receive(&self, sample, row);
                next += 1;
                Ok(())
            })?;
            if next <= selected.last {
                return Err(changed_count().into());
            }
        }
        Ok(self.finish_captured(row, native)?)
    }

    pub(crate) fn finish_captured(
        self,
        row: &crate::eval::streaming::Row,
        native: NativeRange,
    ) -> Result<RateOutput, StorageError> {
        let mut output = RateOutput {
            nonempty: self.description.count != 0,
            ..RateOutput::default()
        };
        if self.description.floats && self.description.histograms {
            output.note(AnnotationKind::MixedFloatsHistograms);
        } else if self.description.select(self.input, self.smoothed).is_some() {
            if self.description.histograms {
                native
                    .0
                    .ok_or_else(changed_kind)?
                    .into_inner()
                    .finish(&self, row, &mut output)?;
            } else if let Some(value) = self.floats.rate(self.kind, self.input.window.range_ns) {
                output.value = Some(OwnedValue::Float(value));
                output.account_value(row.account);
            }
        }
        Ok(output)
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
    float_samples: Option<crate::base::statistics::OwnedSamples>,
}
impl Point {
    fn into_parts(self) -> crate::base::statistics::ValueParts {
        crate::base::statistics::ValueParts {
            value: self.value,
            float_samples: self.float_samples,
        }
    }
}

// The last live histogram is a possible endpoint. Delay its correction until a
// successor proves that it is interior (Prometheus functions.go:247-302).
#[derive(Default)]
pub(crate) struct NativeRange(Option<AccountedBox<NativeOperands>>);

#[derive(Default)]
enum Prior {
    #[default]
    First,
    Left,
    LeftReset,
    Interior(OwnedHistogram),
}

#[derive(Default)]
struct NativeOperands {
    custom: Option<bool>,
    incompatible: bool,
    settled: bool,
    gauge: bool,
    pending: Option<(i64, OwnedHistogram)>,
    left: Option<OwnedHistogram>,
    prior: Prior,
    correction: Option<OwnedHistogram>,
    correction_note: Option<AnnotationKind>,
    correction_omitted: bool,
    notes: RateOutput,
    failed: Option<StorageError>,
    correction_failed: Option<StorageError>,
    omit: bool,
}

impl NativeRange {
    fn receive(
        &mut self,
        rate: &ForwardRange,
        sample: SampleRef<'_>,
        row: &crate::eval::streaming::Row,
    ) {
        let native = self.0.get_or_insert_with(|| {
            AccountedBox::new(
                NativeOperands::default(),
                &AllocationContext::new(row.account, MemoryKind::Workspace),
            )
        });
        if native.incompatible || native.settled {
            return;
        }
        // A failed interpolation can consume the pending operand. It cannot
        // move the validation boundary beyond the first right neighbor.
        native.settled = rate.smoothed && sample.time_ms >= rate.input.range_end_ms;
        let (schema, hint) = match sample.value {
            SampleValueRef::FloatHistogram(h) => (h.schema, h.reset_hint),
            SampleValueRef::IntegerHistogram(h) => (h.schema, h.reset_hint),
            SampleValueRef::Float(_) => unreachable!("classified native range"),
        };
        // Validation starts at the last anchor and ends at the selected right
        // neighbor. A later mixed-kind decision supersedes all native diagnostics.
        if sample.time_ms <= rate.input.range_start_ms {
            native.custom = None;
            native.gauge = false;
            native.pending = None;
        }
        let custom = schema == CUSTOM_BUCKETS_SCHEMA;
        if native.custom.is_some_and(|first| first != custom) {
            // Only these two diagnostics can survive a schema mismatch.
            **native = NativeOperands {
                incompatible: true,
                gauge: native.gauge,
                ..NativeOperands::default()
            };
            return;
        }
        native.custom = Some(custom);
        native.gauge |= hint == GAUGE;
        if native.failed.is_none() && !native.omit {
            native.failed = native.push(rate, sample, row).err();
        }
    }
}

impl NativeOperands {
    fn correct(
        &mut self,
        current: &OwnedHistogram,
        row: &crate::eval::streaming::Row,
    ) -> Result<(), StorageError> {
        let prior = match &self.prior {
            Prior::First | Prior::LeftReset => return Ok(()),
            Prior::Left => self.left.as_ref().expect("extended left endpoint"),
            Prior::Interior(previous) => previous,
        };
        let work = HistogramWork::streaming(row);
        if detect_reset_with(current.as_ref(), prior.as_ref(), work)? {
            let mut notes = RateOutput::default();
            self.correction_omitted = !add_correction_with(
                &mut self.correction,
                prior.as_ref(),
                &mut notes,
                row.account,
                work,
            )?;
            // One addition can only report a single kind of incompatibility.
            self.correction_note = notes.annotations[0].or(self.correction_note);
        }
        Ok(())
    }

    fn push(
        &mut self,
        rate: &ForwardRange,
        sample: SampleRef<'_>,
        row: &crate::eval::streaming::Row,
    ) -> Result<(), StorageError> {
        let input = rate.input;
        let time = sample.time_ms;
        let counter = rate.kind != RateKind::Delta;
        let work = HistogramWork::streaming(row);
        let mut current = retain_histogram_with(sample.value, row.account, work)?;
        let Some((previous_time, mut previous)) = self.pending.take() else {
            if time > input.range_start_ms {
                self.left = Some(current.copy_with(work)?);
            }
            self.pending = Some((time, current));
            return Ok(());
        };

        // One segment can bracket both edges. Each interpolation uses the
        // original operands, even if the left edge lies across a reset.
        let opening = previous_time <= input.range_start_ms;
        if opening {
            self.prior = Prior::Left;
            if rate.smoothed && previous_time < input.range_start_ms {
                let next = retain_histogram_with(sample.value, row.account, work)?;
                let (left, reset) = interpolate_histogram(
                    previous.as_ref(),
                    next,
                    fraction(previous_time, time, input.range_start_ms),
                    counter,
                    &mut self.notes,
                    work,
                )?;
                self.left = left;
                if self.left.is_none() {
                    self.omit = true;
                    return Ok(());
                }
                if reset {
                    self.prior = Prior::LeftReset;
                }
            }
        }
        if rate.smoothed && time > input.range_end_ms {
            let (right, _) = interpolate_histogram(
                previous.as_ref(),
                current,
                fraction(previous_time, time, input.range_end_ms),
                counter,
                &mut self.notes,
                work,
            )?;
            let Some(right) = right else {
                self.omit = true;
                return Ok(());
            };
            current = right;
        }
        if opening && self.left.is_none() {
            previous.normalize_copy_fields();
            self.left = Some(previous);
        } else if counter
            && !opening
            && self.correction_failed.is_none()
            && !self.correction_omitted
        {
            // Go subtracts the endpoints before surfacing a reset-fold failure.
            self.correction_failed = self.correct(&previous, row).err();
            self.prior = if matches!(self.prior, Prior::First) {
                Prior::Left
            } else {
                Prior::Interior(previous)
            };
        }
        self.pending = Some((time, current));
        Ok(())
    }

    fn finish(
        mut self,
        rate: &ForwardRange,
        row: &crate::eval::streaming::Row,
        output: &mut RateOutput,
    ) -> Result<(), StorageError> {
        let counter = rate.kind != RateKind::Delta;
        if counter && self.gauge {
            output.note(AnnotationKind::NativeHistogramNotCounter);
        }
        if self.incompatible {
            output.note(AnnotationKind::MixedExponentialCustomHistograms);
            return Ok(());
        }
        if let Some(error) = self.failed {
            return Err(error);
        }
        for kind in self.notes.annotations.into_iter().flatten() {
            output.note(kind);
        }
        if self.omit {
            return Ok(());
        }
        let (time, mut right) = self.pending.take().ok_or_else(changed_kind)?;
        if !rate.smoothed || time <= rate.input.range_end_ms {
            right.normalize_copy_fields();
        }
        let left = self.left.as_ref().ok_or_else(changed_kind)?;
        if !counter && (left.as_ref().reset_hint != GAUGE || right.as_ref().reset_hint != GAUGE) {
            output.note(AnnotationKind::NativeHistogramNotGauge);
        }
        let work = HistogramWork::new(row.control, row.account);
        let mut result = right.copy_with(work)?;
        if !arithmetic_with_work(&mut result, left.as_ref(), true, output, work)? {
            return Ok(());
        }
        if counter {
            if let Some(error) = self.correction_failed.take() {
                return Err(error);
            }
            if !self.correction_omitted {
                self.correct(&right, row)?;
            }
            if let Some(kind) = self.correction_note {
                output.note(kind);
            }
            if self.correction_omitted {
                return Ok(());
            }
            if let Some(correction) = self.correction
                && !arithmetic_with_work(&mut result, correction.as_ref(), false, output, work)?
            {
                return Ok(());
            }
        }
        if rate.kind == RateKind::Rate {
            result.div_checked(
                crate::frontend::number::seconds(rate.input.window.range_ns),
                row.control,
                row.account,
            )?;
        }
        result.set_reset_hint(GAUGE);
        result.compact_checked(row.control, row.account)?;
        output.value = Some(OwnedValue::Histogram(result));
        Ok(())
    }
}

fn fraction(first: i64, second: i64, time: i64) -> f64 {
    source_div(
        time.wrapping_sub(first) as f64,
        second.wrapping_sub(first) as f64,
    )
}

fn interpolate_histogram(
    first: FloatHistogramRef<'_>,
    mut second: OwnedHistogram,
    fraction: f64,
    counter: bool,
    output: &mut RateOutput,
    work: HistogramWork<'_>,
) -> Result<(Option<OwnedHistogram>, bool), StorageError> {
    let reset = counter && detect_reset_with(second.as_ref(), first, work)?;
    second.normalize_copy_fields();
    if !reset && !arithmetic_with_work(&mut second, first, true, output, work)? {
        return Ok((None, reset));
    }
    second.mul_with_work(fraction, work)?;
    if !reset && !arithmetic_with_work(&mut second, first, false, output, work)? {
        return Ok((None, reset));
    }
    Ok((Some(second), reset))
}

#[derive(Default)]
struct Description {
    progress: Option<crate::eval::matrix_reader::Progress>,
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

fn changed_count() -> StorageError {
    StorageError::Invalid("provider replay changed sample count")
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

/// The original-window points between the two boundary points (extendFloats' filter, engine.go:4972-4983).
fn interior(input: RateInput, selected: Selected) -> std::ops::Range<u64> {
    let first = selected.first + u64::from(selected.first_time <= input.range_start_ms);
    let end = selected.last + u64::from(selected.last_time < input.range_end_ms);
    first..end
}

/// Counts the points that `ForwardRange::matrix` emits for an anchored or smoothed matrix,
/// without computing them: Go's `len(extendFloats(...))` (engine.go:4946-4993). Used where Go
/// reads such a matrix only to count it, as inside an aggregation parameter.
pub(crate) struct ExtendedPoints {
    input: RateInput,
    smoothed: bool,
    description: Description,
}

impl ExtendedPoints {
    /// `lower_ms` and `end_ms` bound the original window; the samples come from the widened one.
    pub(crate) fn new(lower_ms: i64, end_ms: i64, smoothed: bool) -> Self {
        let window = crate::functions::range::float::RateWindow {
            start_ms: lower_ms,
            end_ms,
            range_ns: 0,
            start_timestamps: false,
        };
        Self {
            input: RateInput::from(window),
            smoothed,
            description: Description::default(),
        }
    }

    /// Takes the widened window's samples in order. matrixIterSlice drops stale markers.
    pub(crate) fn receive(&mut self, sample: SampleRef<'_>) {
        if !sample.value.is_stale() {
            self.description
                .observe(self.description.count, sample, self.input);
        }
    }

    /// The interior points and both boundary points; none when the window yields no float matrix.
    /// A window holding a histogram fails the query before Go counts it.
    pub(crate) fn count(&self) -> u64 {
        self.description
            .matrix_ends(self.input, self.smoothed)
            .map_or(0, |selected| {
                let points = interior(self.input, selected);
                // Go fails on reversed bounds (MatrixOutput::checked); no count is reported then.
                points.end.saturating_sub(points.start).saturating_add(2)
            })
    }
}

impl MatrixOutput {
    fn floats(input: RateInput, selected: Selected, left: f64, right: f64) -> Self {
        Self::Floats(MatrixPoints {
            interior: interior(input, selected),
            left,
            right,
        })
    }

    pub(crate) fn checked(
        &self,
        smoothed: bool,
        prepared: &crate::plan::query_preparation::Prepared<'_>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Option<&MatrixPoints>, crate::plan::evaluator::EvaluationError> {
        use crate::plan::evaluator::EvaluationError;
        let points = match self {
            Self::Empty => return Ok(None),
            Self::Histograms => {
                let modifier = if smoothed { "smoothed" } else { "anchored" };
                return Err(EvaluationError::Runtime(
                    crate::functions::binary::labels::formatted(
                        format_args!("{modifier} modifier is not supported with histograms"),
                        control,
                        account,
                    )?,
                ));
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
                crate::functions::binary::labels::formatted(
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

pub(crate) fn smooth_input(
    time: i64,
    lookback_ns: i64,
    data_bounds: Option<crate::storage::TimeBounds>,
) -> RateInput {
    let lookback_ms = lookback_ns / 1_000_000;
    RateInput {
        window: crate::functions::range::float::RateWindow {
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
pub(crate) struct ForwardSmooth {
    input: RateInput,
    description: Description,
    float: Option<(i64, f64)>,
    capture: crate::base::statistics::OwnedSamples,
}

#[derive(Default)]
pub(crate) struct SmoothNeighbors {
    before: Option<(u64, Point)>,
    at_or_after: Option<(u64, Point)>,
}

impl SmoothNeighbors {
    fn take(&mut self, index: u64) -> Result<Point, StorageError> {
        self.before
            .take_if(|(position, _)| *position == index)
            .or_else(|| self.at_or_after.take_if(|(position, _)| *position == index))
            .map(|(_, point)| point)
            .ok_or(StorageError::Invalid("missing captured smoothing neighbor"))
    }
}

impl ForwardSmooth {
    pub(crate) fn new(input: RateInput, account: &QueryAccounting) -> Self {
        Self {
            input,
            description: Description::default(),
            float: None,
            capture: crate::base::statistics::OwnedSamples::new(account, 0),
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

    pub(crate) fn capture_neighbors(
        &mut self,
        neighbors: &mut SmoothNeighbors,
        sample: SampleRef<'_>,
        row: &crate::eval::streaming::Row,
    ) -> Result<(), StorageError> {
        let index = self.description.count;
        let settled = self.description.at_end.is_some();
        self.receive(sample);
        if self.description.floats {
            *neighbors = SmoothNeighbors::default();
        } else if !settled {
            let lookup = self.input.range_end_ms;
            if sample.time_ms > lookup && neighbors.before.is_none() {
                return Ok(());
            }
            let slot = if sample.time_ms < lookup {
                &mut neighbors.before
            } else {
                if sample.time_ms == lookup {
                    neighbors.before = None;
                }
                &mut neighbors.at_or_after
            };
            *slot = None;
            let value =
                retain_histogram_with(sample.value, row.account, HistogramWork::streaming(row))?;
            *slot = Some((
                index,
                Point {
                    time: sample.time_ms,
                    value: OwnedValue::Histogram(value),
                    float_samples: None,
                },
            ));
        }
        Ok(())
    }

    pub(crate) fn finish_with<E>(
        self,
        row: &crate::eval::streaming::Row,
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
        .smooth(self.description, self.float.map(|(_, value)| value), None)
    }

    pub(crate) fn finish_captured(
        self,
        row: &crate::eval::streaming::Row,
        neighbors: SmoothNeighbors,
    ) -> Result<RateOutput, crate::eval::execution::ExecutionError> {
        Operands {
            input: self.input,
            control: row.control,
            account: row.account,
            row: Some(row),
            visit: |_: &mut Visit<'_>| -> Result<(), crate::eval::execution::ExecutionError> {
                unreachable!("captured smoothing never visits a replay")
            },
        }
        .smooth(
            self.description,
            self.float.map(|(_, value)| value),
            Some(neighbors),
        )
    }
}

impl<E, V> Operands<'_, V>
where
    E: From<StorageError> + From<Interrupted>,
    V: FnMut(&mut Visit<'_>) -> Result<(), E>,
{
    fn smooth_point(
        &mut self,
        neighbors: &mut Option<SmoothNeighbors>,
        index: u64,
    ) -> Result<Point, E> {
        match neighbors {
            Some(neighbors) => Ok(neighbors.take(index)?),
            None => self.point(index),
        }
    }

    fn smooth(
        &mut self,
        description: Description,
        float: Option<f64>,
        mut neighbors: Option<SmoothNeighbors>,
    ) -> Result<RateOutput, E> {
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
                let mut point = self.smooth_point(&mut neighbors, index)?;
                if let OwnedValue::Histogram(value) = &mut point.value {
                    value.normalize_copy_fields();
                }
                output.float_samples = point.float_samples;
                output.value = Some(point.value);
            } else if index > 0 {
                let previous = self.smooth_point(&mut neighbors, index - 1)?;
                let next = self.smooth_point(&mut neighbors, index)?;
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
            let mut point = self.smooth_point(&mut neighbors, index)?;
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

#[cfg(test)]
mod tests {
    use super::*;
    use crate::functions::range::float::RateWindow;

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
