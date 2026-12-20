// SPDX-License-Identifier: GPL-3.0-or-later
// Pinned Prometheus promql/functions.go:452-758,830-964; see NOTICE.
use crate::{
    base::accounting::{AccountedVec, AllocationContext, MemoryKind, QueryAccounting},
    base::shared::Strong,
    eval::matrix_reader::Progress,
    functions::range::float::{
        Extrapolation, FloatStep, RateInput, RateKind, RateResult, RateValue, RateWindow,
        extrapolation_factor, start_time_overlap, start_timestamp_reset, uses_first_start,
    },
    histogram::counter::detect_reset_with,
    histogram::work::{HistogramEvaluationError, HistogramWork},
    histogram::{CUSTOM_BUCKETS_SCHEMA, FloatHistogram, FloatHistogramRef, GAUGE, HistogramError},
    model::annotations::{AnnotationKind, HistogramOperation},
    model::result::{OwnedHistogram, OwnedValue},
    model::value::{SampleRef, SampleValueRef},
    storage::{Control, StorageError},
};
#[cfg(test)]
use crate::{
    eval::matrix_reader::{MatrixWindow, scan as scan_matrix},
    storage::{Series, TimeBounds},
};

pub(crate) fn possible_non_counter_name(name: &[u8]) -> bool {
    !name.is_empty()
        && ![
            &b"_total"[..],
            &b"_sum"[..],
            &b"_count"[..],
            &b"_bucket"[..],
        ]
        .iter()
        .any(|suffix| name.ends_with(suffix))
}

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub(crate) enum RateFunction {
    Extrapolated(RateKind),
    Instant { counter: bool },
}
impl RateFunction {
    pub(crate) fn checks_counter_name(self) -> bool {
        matches!(
            self,
            Self::Extrapolated(RateKind::Rate | RateKind::Increase)
        )
    }
}

#[derive(Default)]
pub(crate) struct RateOutput {
    pub(crate) float_samples: Option<crate::base::statistics::OwnedSamples>,
    pub(crate) value: Option<OwnedValue>,
    pub(crate) annotations: [Option<AnnotationKind>; 6],
    pub(crate) nonempty: bool,
    pub(crate) progress: Option<Progress>,
}
impl RateOutput {
    pub(crate) fn from_float(result: RateResult, nonempty: bool) -> Self {
        let mut output = Self {
            value: match result.value {
                RateValue::Float(value) => Some(OwnedValue::Float(value)),
                RateValue::Mixed | RateValue::Empty => None,
                RateValue::Histogram => unreachable!("native rate needs its own kernel"),
            },
            nonempty,
            ..Self::default()
        };
        if result.start_time_overlap {
            output.note(AnnotationKind::StartTimeOverlap);
        }
        if result.value == RateValue::Mixed {
            output.note(AnnotationKind::MixedFloatsHistograms);
        }
        output
    }

    pub(crate) fn account_value(&mut self, account: &QueryAccounting) {
        if self.float_samples.is_none() {
            self.float_samples = self
                .value
                .as_ref()
                .and_then(|value| crate::base::statistics::hold_float(account, value.as_ref()));
        }
    }
    pub(crate) fn into_parts(self) -> Option<crate::base::statistics::ValueParts> {
        self.value.map(|value| crate::base::statistics::ValueParts {
            value,
            float_samples: self.float_samples,
        })
    }
    pub(crate) fn note(&mut self, kind: AnnotationKind) {
        if self.annotations.contains(&Some(kind)) {
            return;
        }
        *self
            .annotations
            .iter_mut()
            .find(|slot| slot.is_none())
            .expect("source rate annotation set") = Some(kind);
    }
    fn only(kind: AnnotationKind) -> Self {
        let mut result = Self::default();
        result.note(kind);
        result
    }
}

#[cfg(test)]
pub(crate) fn evaluate<S: Series>(
    series: &S,
    input: impl Into<RateInput>,
    function: RateFunction,
    mut matrix: Option<MatrixWindow>,
    control: &Control,
    account: &QueryAccounting,
) -> Result<RateOutput, StorageError> {
    let input = input.into();
    let mut step = Step::new(input, function);
    loop {
        let progress = match &mut step {
            Step::Float { step, .. } => step.scan(series, matrix, control, account),
            Step::Instant(step) => step.scan(series, input.bounds(), matrix, control, account),
            other => scan_matrix::<_, StorageError>(
                series,
                input.bounds(),
                matrix,
                control,
                account,
                |sample| other.receive(sample, control, account),
            ),
        }?;
        if let Some(mut output) = step.finish_pass(control, account)? {
            output.progress = progress;
            return Ok(output);
        }
        matrix = matrix.map(|window| window.with_progress(progress));
    }
}

pub(crate) enum Step {
    Float {
        input: RateInput,
        kind: RateKind,
        step: FloatStep,
    },
    Native(NativeStep),
    Instant(InstantStep),
}
impl Step {
    pub(crate) fn for_histograms(input: RateInput, kind: RateKind) -> Self {
        Self::Native(NativeStep::new(input, kind))
    }

    pub(crate) fn new(input: RateInput, function: RateFunction) -> Self {
        match function {
            RateFunction::Extrapolated(kind) => Self::Float {
                input,
                kind,
                step: FloatStep::new(input, kind),
            },
            RateFunction::Instant { counter } => {
                Self::Instant(InstantStep::new(counter, input.window.start_timestamps))
            }
        }
    }
    #[cfg(test)]
    pub(crate) fn receive(
        &mut self,
        sample: SampleRef<'_>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), StorageError> {
        self.receive_with(&sample, HistogramWork::new(control, account))
    }

    pub(crate) fn receive_with(
        &mut self,
        sample: &SampleRef<'_>,
        work: HistogramWork<'_>,
    ) -> Result<(), StorageError> {
        match self {
            Self::Float { step, .. } => step.receive_with(*sample, work),
            Self::Native(step) => step.receive_with(*sample, work),
            Self::Instant(step) => step.receive_with(sample, work),
        }
    }

    pub(crate) fn finish_pass(
        &mut self,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Option<RateOutput>, StorageError> {
        let nonempty = match self {
            Self::Float { step, .. } => step.nonempty(),
            Self::Native(step) => step.count != 0,
            Self::Instant(step) => {
                step.floats.iter().any(Option::is_some)
                    || step.histograms.iter().any(Option::is_some)
            }
        };
        let mut result = match self {
            Self::Float { input, kind, step } => {
                let Some(result) = step.finish_pass() else {
                    return Ok(None);
                };
                if result.value == RateValue::Histogram {
                    *self = Self::for_histograms(*input, *kind);
                    return Ok(None);
                }
                Ok(Some(RateOutput::from_float(result, nonempty)))
            }
            Self::Native(step) => step.finish_pass(control, account),
            Self::Instant(step) => step.finish(control, account).map(Some),
        }?;
        if let Some(output) = &mut result {
            output.nonempty = nonempty;
            output.account_value(account);
        }
        Ok(result)
    }
}

fn arithmetic_error(
    error: HistogramEvaluationError,
    control: &Control,
    account: &QueryAccounting,
) -> StorageError {
    match error {
        HistogramEvaluationError::Interrupted(error) => error.into(),
        HistogramEvaluationError::Source(error) => error,
        HistogramEvaluationError::Arithmetic(error) => HistogramWork::new(control, account)
            .source(format_args!("{error}"), false)
            .into(),
    }
}

fn own_histogram(
    value: SampleValueRef<'_>,
    control: &Control,
    account: &QueryAccounting,
) -> Result<OwnedHistogram, StorageError> {
    own_histogram_with(value, HistogramWork::new(control, account))
}

fn own_histogram_with(
    value: SampleValueRef<'_>,
    work: HistogramWork<'_>,
) -> Result<OwnedHistogram, StorageError> {
    let OwnedValue::Histogram(value) =
        OwnedValue::from_sample_with(value, work.account(), MemoryKind::Workspace, work)?
    else {
        return Err(StorageError::Invalid(
            "provider replay changed sample kinds",
        ));
    };
    Ok(value)
}

pub(crate) struct HistogramPoint {
    time: i64,
    start: i64,
    value: OwnedHistogram,
}
impl HistogramPoint {
    pub(crate) fn shared(
        sample: SampleRef<'_>,
        window: RateWindow,
        work: HistogramWork<'_>,
    ) -> Result<Strong<Self>, StorageError> {
        let point = Self::copy_with(sample, window, work)?;
        let context = AllocationContext::new(work.account(), MemoryKind::Workspace);
        Ok(Strong::new_in(point, Some(&context)))
    }

    fn sample(&self) -> SampleRef<'_> {
        SampleRef {
            time_ms: self.time,
            start_time_ms: self.start,
            value: SampleValueRef::FloatHistogram(self.value.as_ref()),
        }
    }

    fn copy_with(
        sample: SampleRef<'_>,
        window: RateWindow,
        work: HistogramWork<'_>,
    ) -> Result<Self, StorageError> {
        Ok(Self {
            time: sample.time_ms,
            start: if window.start_timestamps {
                sample.start_time_ms
            } else {
                0
            },
            value: own_histogram_with(sample.value, work)?,
        })
    }
}

#[derive(Clone, Copy)]
enum NativePass {
    Endpoints,
    Schemas,
    Resets,
}

pub(crate) struct NativeStep {
    input: RateInput,
    kind: RateKind,
    phase: NativePass,
    first: Option<HistogramPoint>,
    second: Option<HistogramPoint>,
    last: Option<HistogramPoint>,
    count: u64,
    zero: Option<OwnedHistogram>,
    schema: i32,
    custom: bool,
    value: Option<OwnedHistogram>,
    previous: Option<OwnedHistogram>,
    previous_time: i64,
    previous_start: i64,
    index: u64,
    mismatch: bool,
    output: RateOutput,
}
impl NativeStep {
    fn new(input: RateInput, kind: RateKind) -> Self {
        Self {
            input,
            kind,
            phase: NativePass::Endpoints,
            first: None,
            second: None,
            last: None,
            count: 0,
            zero: None,
            schema: 0,
            custom: false,
            value: None,
            previous: None,
            previous_time: 0,
            previous_start: 0,
            index: 0,
            mismatch: false,
            output: RateOutput::default(),
        }
    }
    fn last(&self) -> &HistogramPoint {
        self.last
            .as_ref()
            .or(self.second.as_ref())
            .or(self.first.as_ref())
            .expect("native endpoint")
    }
    fn effective_first(&self) -> &OwnedHistogram {
        self.zero
            .as_ref()
            .unwrap_or(&self.first.as_ref().expect("native first").value)
    }
    #[cfg(test)]
    fn receive(
        &mut self,
        sample: SampleRef<'_>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), StorageError> {
        self.receive_with(sample, HistogramWork::new(control, account))
    }

    fn receive_with(
        &mut self,
        sample: SampleRef<'_>,
        work: HistogramWork<'_>,
    ) -> Result<(), StorageError> {
        work.check()?;
        if sample.value.is_stale() {
            return Ok(());
        }
        match self.phase {
            NativePass::Endpoints => {
                self.count += 1;
                match self.count {
                    1 => {
                        self.first =
                            Some(HistogramPoint::copy_with(sample, self.input.window, work)?);
                    }
                    2 => {
                        self.second =
                            Some(HistogramPoint::copy_with(sample, self.input.window, work)?);
                    }
                    _ => {
                        if let Some(last) = &mut self.last {
                            last.time = sample.time_ms;
                            last.start = if self.input.window.start_timestamps {
                                sample.start_time_ms
                            } else {
                                0
                            };
                            last.value.retain_from_sample_with(sample.value, work)?;
                        } else {
                            self.last =
                                Some(HistogramPoint::copy_with(sample, self.input.window, work)?);
                        }
                    }
                }
            }
            NativePass::Schemas => {
                let interior = self.index > 0 && self.index < self.count - 1;
                self.index += 1;
                if !interior || self.mismatch {
                    return Ok(());
                }
                let (schema, hint) = match sample.value {
                    SampleValueRef::FloatHistogram(h) => (h.schema, h.reset_hint),
                    SampleValueRef::IntegerHistogram(h) => (h.schema, h.reset_hint),
                    SampleValueRef::Float(_) => {
                        return Err(StorageError::Invalid(
                            "provider replay changed sample kinds",
                        ));
                    }
                };
                if hint == GAUGE {
                    self.output.note(AnnotationKind::NativeHistogramNotCounter);
                }
                self.schema = self.schema.min(schema);
                self.mismatch = (schema == CUSTOM_BUCKETS_SCHEMA) != self.custom;
            }
            NativePass::Resets => {
                self.index += 1;
                if self.index == 1 || self.mismatch {
                    return Ok(());
                }
                let start = if self.input.window.start_timestamps {
                    sample.start_time_ms
                } else {
                    0
                };
                if start_time_overlap(self.previous_start, self.previous_time, start) {
                    self.output.note(AnnotationKind::StartTimeOverlap);
                }
                let mut converted = None;
                let current = match sample.value {
                    SampleValueRef::FloatHistogram(h) => h,
                    SampleValueRef::IntegerHistogram(_) => {
                        converted = Some(own_histogram_with(sample.value, work)?);
                        converted.as_ref().unwrap().as_ref()
                    }
                    SampleValueRef::Float(_) => {
                        return Err(StorageError::Invalid(
                            "provider replay changed sample kinds",
                        ));
                    }
                };
                let effective_first = self
                    .zero
                    .as_ref()
                    .unwrap_or(&self.first.as_ref().expect("native first").value);
                let prior = self.previous.as_ref().unwrap_or(effective_first).as_ref();
                if start_timestamp_reset(
                    self.previous_start,
                    self.previous_time,
                    start,
                    sample.time_ms,
                ) || detect_reset_with(current, prior, work)?
                {
                    add_native_reset(
                        self.value.as_mut().expect("native accumulator"),
                        &mut self.output,
                        &mut self.mismatch,
                        prior,
                        work,
                    )?;
                }
                if let Some(converted) = converted {
                    self.previous = Some(converted);
                } else if let Some(previous) = &mut self.previous {
                    previous.retain_from_sample_with(sample.value, work)?;
                } else {
                    self.previous = Some(own_histogram_with(sample.value, work)?);
                }
                self.previous_time = sample.time_ms;
                self.previous_start = start;
            }
        }
        Ok(())
    }

    fn prepare_endpoints(
        &mut self,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<bool, StorageError> {
        let first = self.first.as_ref().expect("native first");
        let second = self.second.as_ref().expect("native second");
        if self.kind != RateKind::Delta {
            if first.value.as_ref().reset_hint == GAUGE
                || self.last().value.as_ref().reset_hint == GAUGE
            {
                self.output.note(AnnotationKind::NativeHistogramNotCounter);
            }
            if start_timestamp_reset(first.start, first.time, second.start, second.time)
                || detect_reset_with(
                    second.value.as_ref(),
                    first.value.as_ref(),
                    HistogramWork::new(control, account),
                )?
            {
                let empty = FloatHistogram::default();
                self.zero = Some(own_histogram(
                    SampleValueRef::FloatHistogram(FloatHistogramRef {
                        schema: second.value.as_ref().schema,
                        custom_values: second.value.as_ref().custom_values,
                        ..empty.as_ref()
                    }),
                    control,
                    account,
                )?);
            }
        }
        self.custom = self.effective_first().as_ref().schema == CUSTOM_BUCKETS_SCHEMA;
        if (self.last().value.as_ref().schema == CUSTOM_BUCKETS_SCHEMA) != self.custom {
            self.output
                .note(AnnotationKind::MixedExponentialCustomHistograms);
            return Ok(false);
        }
        self.schema = self
            .last()
            .value
            .as_ref()
            .schema
            .min(self.effective_first().as_ref().schema);
        Ok(true)
    }
    fn subtract(
        &mut self,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<bool, StorageError> {
        let mut value = self
            .last()
            .value
            .copy_to_schema_checked(self.schema, control, account)
            .map_err(|error| arithmetic_error(error, control, account))?;
        match value.arithmetic_checked(self.effective_first().as_ref(), true, control, account) {
            Ok(flags) => {
                if flags.nhcb_bounds_reconciled {
                    self.output.note(AnnotationKind::MismatchedCustomBuckets(
                        HistogramOperation::Subtraction,
                    ));
                }
            }
            Err(HistogramEvaluationError::Arithmetic(HistogramError::IncompatibleSchema)) => {
                self.output = RateOutput::only(AnnotationKind::MixedExponentialCustomHistograms);
                return Ok(false);
            }
            Err(error) => return Err(arithmetic_error(error, control, account)),
        }
        self.value = Some(value);
        Ok(true)
    }
    fn finish_pass(
        &mut self,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Option<RateOutput>, StorageError> {
        match self.phase {
            NativePass::Endpoints => {
                if self.first.is_none() {
                    return Ok(Some(std::mem::take(&mut self.output)));
                }
                if self.count > 1 {
                    if !self.prepare_endpoints(control, account)? {
                        return Ok(Some(std::mem::take(&mut self.output)));
                    }
                    // First-pair reset preparation is complete; keep only a required last fallback.
                    if self.last.is_some() {
                        self.second = None;
                    }
                    if self.kind != RateKind::Delta {
                        self.phase = NativePass::Schemas;
                        self.index = 0;
                        return Ok(None);
                    }
                    if !self.subtract(control, account)? {
                        return Ok(Some(std::mem::take(&mut self.output)));
                    }
                    if self.first.as_ref().unwrap().value.as_ref().reset_hint != GAUGE
                        || self.last().value.as_ref().reset_hint != GAUGE
                    {
                        self.output.note(AnnotationKind::NativeHistogramNotGauge);
                    }
                }
            }
            NativePass::Schemas => {
                if self.mismatch {
                    return Ok(Some(RateOutput::only(
                        AnnotationKind::MixedExponentialCustomHistograms,
                    )));
                }
                if !self.subtract(control, account)? {
                    return Ok(Some(std::mem::take(&mut self.output)));
                }
                let first = self.first.as_ref().unwrap();
                self.previous_time = first.time;
                self.previous_start = first.start;
                self.phase = NativePass::Resets;
                self.index = 0;
                return Ok(None);
            }
            NativePass::Resets => {
                if self.mismatch {
                    return Ok(Some(RateOutput::only(
                        AnnotationKind::MixedExponentialCustomHistograms,
                    )));
                }
            }
        }
        if let Some(value) = &mut self.value {
            value.set_reset_hint(GAUGE);
            value.compact_checked(control, account)?;
        }
        self.finish(control, account).map(Some)
    }
    fn finish(
        &mut self,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<RateOutput, StorageError> {
        let first = self.first.as_ref().expect("native first");
        if uses_first_start(self.input, self.kind, first.time, first.start) {
            if let Some(value) = &mut self.value {
                match value.arithmetic_checked(first.value.as_ref(), false, control, account) {
                    Ok(flags) => {
                        if flags.nhcb_bounds_reconciled {
                            self.output.note(AnnotationKind::MismatchedCustomBuckets(
                                HistogramOperation::Addition,
                            ));
                        }
                    }
                    Err(HistogramEvaluationError::Arithmetic(
                        HistogramError::IncompatibleSchema,
                    )) => {
                        self.output
                            .note(AnnotationKind::MixedExponentialCustomHistograms);
                        return Ok(std::mem::take(&mut self.output));
                    }
                    Err(error) => return Err(arithmetic_error(error, control, account)),
                }
            } else {
                // The singleton extension retains its original hint and uncompacted layout.
                self.value = Some(
                    first
                        .value
                        .copy_to_schema_checked(first.value.as_ref().schema, control, account)
                        .map_err(|error| arithmetic_error(error, control, account))?,
                );
            }
        }
        let Some(mut value) = self.value.take() else {
            return Ok(std::mem::take(&mut self.output));
        };
        let Some(factor) = extrapolation_factor(
            self.input,
            self.kind,
            Extrapolation {
                first_time: first.time,
                last_time: self.last().time,
                first_start: first.start,
                count: self.count,
                first_value: first.value.as_ref().count,
                result_value: value.as_ref().count,
            },
        ) else {
            return Ok(std::mem::take(&mut self.output));
        };
        value.mul_checked(factor, control, account)?;
        self.output.value = Some(OwnedValue::Histogram(value));
        Ok(std::mem::take(&mut self.output))
    }
}

fn add_native_reset(
    value: &mut OwnedHistogram,
    output: &mut RateOutput,
    mismatch: &mut bool,
    prior: FloatHistogramRef<'_>,
    work: HistogramWork<'_>,
) -> Result<(), StorageError> {
    match value.arithmetic_with(prior, false, work) {
        Ok(flags) => {
            if flags.nhcb_bounds_reconciled {
                output.note(AnnotationKind::MismatchedCustomBuckets(
                    HistogramOperation::Addition,
                ));
            }
        }
        Err(HistogramEvaluationError::Arithmetic(HistogramError::IncompatibleSchema)) => {
            *mismatch = true;
        }
        Err(error) => return Err(arithmetic_error(error, work.control(), work.account())),
    }
    Ok(())
}

pub(crate) struct NativeRateEvents {
    last: Option<Strong<HistogramPoint>>,
    events: AccountedVec<NativeRateEvent>,
    head: usize,
}

struct NativeRateEvent {
    previous_time: i64,
    time: i64,
    overlap: bool,
    reset: Option<Strong<HistogramPoint>>,
    fault: Option<StorageError>,
}

impl NativeRateEvents {
    pub(crate) fn new(account: &QueryAccounting) -> Self {
        Self {
            last: None,
            events: AccountedVec::new(account, MemoryKind::Workspace),
            head: 0,
        }
    }

    pub(crate) fn receive(
        &mut self,
        current: &Strong<HistogramPoint>,
        lower: i64,
        kind: RateKind,
        work: HistogramWork<'_>,
    ) -> Result<(), StorageError> {
        if kind != RateKind::Delta
            && let Some(previous) = self.last.as_ref().filter(|point| point.time > lower)
        {
            let overlap = start_time_overlap(previous.start, previous.time, current.start);
            let reset = if start_timestamp_reset(
                previous.start,
                previous.time,
                current.start,
                current.time,
            ) {
                Ok(true)
            } else {
                detect_reset_with(current.value.as_ref(), previous.value.as_ref(), work)
                    .map_err(|error| arithmetic_error(error, work.control(), work.account()))
            };
            if overlap || !matches!(reset, Ok(false)) {
                let (reset, fault) = match reset {
                    Ok(reset) => (reset.then(|| previous.clone()), None),
                    Err(error) => (None, Some(error)),
                };
                self.events
                    .try_push(NativeRateEvent {
                        previous_time: previous.time,
                        time: current.time,
                        overlap,
                        reset,
                        fault,
                    })
                    .map_err(|_| StorageError::Invalid("cannot allocate histogram rate events"))?;
            }
        }
        if kind != RateKind::Delta {
            self.last = Some(current.clone());
        }
        Ok(())
    }

    pub(crate) fn expire(&mut self, lower: i64, account: &QueryAccounting) {
        if self.last.as_ref().is_some_and(|point| point.time <= lower) {
            self.last = None;
        }
        let expired =
            self.events[self.head..].partition_point(|event| event.previous_time <= lower);
        for event in &mut self.events[self.head..self.head + expired] {
            event.reset = None;
            event.fault = None;
        }
        self.head += expired;
        if self.head == self.events.len() {
            if self.head != 0 {
                self.events = AccountedVec::new(account, MemoryKind::Workspace);
                self.head = 0;
            }
        } else if self.head != 0 && self.head >= self.events.len() - self.head {
            self.events.drain(..self.head);
            self.head = 0;
        }
    }
}

#[derive(Default)]
pub(crate) struct NativeRateWindow {
    first: Option<Strong<HistogramPoint>>,
    second: Option<Strong<HistogramPoint>>,
    last: Option<Strong<HistogramPoint>>,
    count: u64,
    // Facts for points after the first. The effective first may be the synthetic zero.
    schema: Option<i32>,
    custom: bool,
    exponential: bool,
    gauge: bool,
}

impl NativeRateWindow {
    pub(crate) fn receive(&mut self, point: &Strong<HistogramPoint>, kind: RateKind) {
        self.count += 1;
        if self.first.is_none() {
            self.first = Some(point.clone());
        } else if kind != RateKind::Delta {
            if self.second.is_none() {
                self.second = Some(point.clone());
            }
            let value = point.value.as_ref();
            self.schema = Some(
                self.schema
                    .map_or(value.schema, |schema| schema.min(value.schema)),
            );
            self.custom |= value.schema == CUSTOM_BUCKETS_SCHEMA;
            self.exponential |= value.schema != CUSTOM_BUCKETS_SCHEMA;
            self.gauge |= value.reset_hint == GAUGE;
        }
        self.last = Some(point.clone());
    }

    pub(crate) fn finish(
        self,
        input: RateInput,
        kind: RateKind,
        history: &mut NativeRateEvents,
        row: &crate::eval::streaming::Row,
    ) -> Result<RateOutput, StorageError> {
        let Some(first) = self.first else {
            return Ok(RateOutput::default());
        };
        let last = self.last.expect("productive native rate");
        let (control, account) = (row.control, row.account);
        let work = HistogramWork::streaming(row);
        let mut step = NativeStep::new(input, kind);
        step.count = self.count;
        step.first = Some(HistogramPoint::copy_with(
            first.sample(),
            input.window,
            work,
        )?);
        if self.count > 1 {
            let second = self.second.as_ref().unwrap_or(&last);
            step.second = Some(HistogramPoint::copy_with(
                second.sample(),
                input.window,
                work,
            )?);
            if self.count > 2 {
                step.last = Some(HistogramPoint::copy_with(
                    last.sample(),
                    input.window,
                    work,
                )?);
            }
            if kind != RateKind::Delta {
                if !step.prepare_endpoints(control, account)? {
                    return Ok(step.output);
                }
                if (step.custom && self.exponential) || (!step.custom && self.custom) {
                    return Ok(RateOutput::only(
                        AnnotationKind::MixedExponentialCustomHistograms,
                    ));
                }
                if self.gauge {
                    step.output.note(AnnotationKind::NativeHistogramNotCounter);
                }
                step.schema = step
                    .schema
                    .min(self.schema.expect("native counter population"));
                if !step.subtract(control, account)? {
                    return Ok(step.output);
                }
                step.phase = NativePass::Resets;
                step.index = 1;
                step.previous_time = first.time;
                step.previous_start = first.start;
                // The first pair can use a synthetic predecessor. Replay the arithmetic,
                // using the captured second value, before applying the shared reset events.
                step.receive_with(second.sample(), work)?;
                let begin = history.head
                    + history.events[history.head..]
                        .partition_point(|event| event.previous_time <= first.time);
                for event in &mut history.events[begin..] {
                    if event.time > last.time || step.mismatch {
                        break;
                    }
                    control.check()?;
                    if event.overlap {
                        step.output.note(AnnotationKind::StartTimeOverlap);
                    }
                    if let Some(error) = event.fault.take() {
                        return Err(error);
                    }
                    if let Some(previous) = &event.reset {
                        add_native_reset(
                            step.value.as_mut().expect("native accumulator"),
                            &mut step.output,
                            &mut step.mismatch,
                            previous.value.as_ref(),
                            work,
                        )?;
                    }
                }
            }
        }
        let mut result = step
            .finish_pass(control, account)?
            .expect("native forward rate complete");
        result.nonempty = true;
        Ok(result)
    }
}

pub(crate) struct InstantPoint {
    time: i64,
    start: i64,
    value: OwnedValue,
}

// The stored step accounts its two per-kind tails separately.
struct HeldInstantPoint {
    point: InstantPoint,
    float_samples: Option<crate::base::statistics::OwnedSamples>,
}
pub(crate) struct InstantStep {
    counter: bool,
    start_timestamps: bool,
    floats: [Option<HeldInstantPoint>; 2],
    histograms: [Option<HeldInstantPoint>; 2],
}
impl InstantStep {
    pub(crate) fn new(counter: bool, start_timestamps: bool) -> Self {
        Self {
            counter,
            start_timestamps,
            floats: [None, None],
            histograms: [None, None],
        }
    }

    pub(crate) fn expire(&mut self, lower: i64) {
        for point in self.floats.iter_mut().chain(&mut self.histograms) {
            if point.as_ref().is_some_and(|held| held.point.time <= lower) {
                *point = None;
            }
        }
    }

    #[cfg(test)]
    fn scan<S: Series>(
        &mut self,
        series: &S,
        bounds: Option<TimeBounds>,
        matrix: Option<MatrixWindow>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Option<Progress>, StorageError> {
        let Some(window) = matrix.filter(|window| {
            window.can_reuse_acquisition(bounds)
                && self.floats.iter().all(Option::is_none)
                && self.histograms.iter().all(Option::is_none)
        }) else {
            return scan_matrix(series, bounds, matrix, control, account, |sample| {
                self.receive(sample, control, account)
            });
        };
        let mut histogram_delivered = false;
        let acquisition = crate::eval::matrix_reader::probe(
            series,
            bounds,
            window,
            control,
            account,
            |sample| {
                if matches!(sample.value, SampleValueRef::Float(_)) {
                    if histogram_delivered {
                        control.check_cancelled()?;
                        Ok(())
                    } else {
                        self.receive(sample, control, account)
                    }
                } else {
                    // A delivered histogram guarantees consumption will replace tentative floats.
                    histogram_delivered = true;
                    Ok(())
                }
            },
        )?;
        let progress = if acquisition.populated && acquisition.histograms_allocated {
            // Native copies keep their original consuming phase, including stale history.
            self.floats = [None, None];
            crate::eval::matrix_reader::consume(
                series,
                bounds,
                window.with_progress(Some(acquisition.progress)),
                control,
                account,
                |sample| self.receive(sample, control, account),
            )?
            .progress
        } else {
            account.samples_read(acquisition.progress.sample_units);
            acquisition.progress
        };
        Ok(Some(progress))
    }

    #[cfg(test)]
    fn receive(
        &mut self,
        sample: SampleRef<'_>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), StorageError> {
        self.receive_with(&sample, HistogramWork::new(control, account))
    }

    pub(crate) fn receive_with(
        &mut self,
        sample: &SampleRef<'_>,
        work: HistogramWork<'_>,
    ) -> Result<(), StorageError> {
        work.check_cancelled()?;
        if sample.value.is_stale() {
            return Ok(());
        }
        let account = work.account();
        let points = if let SampleValueRef::Float(value) = sample.value {
            // Both slots keep their one-sample charges. A checked copy can
            // fail after expiration, so it must follow the normal move below.
            if work.is_streaming()
                && let [Some(first), Some(last)] = &mut self.floats
                && first
                    .float_samples
                    .as_ref()
                    .is_some_and(|s| s.accounting().same_query(account))
                && last
                    .float_samples
                    .as_ref()
                    .is_some_and(|s| s.accounting().same_query(account))
                && let (OwnedValue::Float(a), OwnedValue::Float(b)) =
                    (&mut first.point.value, &mut last.point.value)
            {
                work.step_cancellable(1)?;
                *a = *b;
                first.point.time = last.point.time;
                first.point.start = last.point.start;
                *b = value;
                last.point.time = sample.time_ms;
                last.point.start = if self.start_timestamps {
                    sample.start_time_ms
                } else {
                    0
                };
                return Ok(());
            }
            &mut self.floats
        } else {
            &mut self.histograms
        };
        let mut expired = points[0].take();
        let mut float_samples = expired.as_mut().and_then(|point| {
            point
                .float_samples
                .take_if(|samples| samples.accounting().same_query(account))
        });
        // A streaming float copy only charges row work. The occupied slot stays
        // charged throughout. Checked copies can still fail after expiration.
        if !work.is_streaming()
            && let Some(samples) = &mut float_samples
        {
            samples.resize(0);
        }
        points[0] = points[1].take();
        let point = InstantPoint::capture_with(
            sample,
            self.start_timestamps,
            expired.map(|p| p.point),
            work,
        )?;
        if let Some(samples) = &mut float_samples {
            if !work.is_streaming() {
                samples.resize(1);
            }
        } else {
            float_samples = crate::base::statistics::hold_float(account, point.value.as_ref());
        }
        points[1] = Some(HeldInstantPoint {
            point,
            float_samples,
        });
        Ok(())
    }
    pub(crate) fn finish_window(
        &mut self,
        consume_through: i64,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<RateOutput, StorageError> {
        let times = std::array::from_fn::<_, 4, _>(|index| {
            self.operand(index).as_ref().map(|held| held.point.time)
        });
        let [Some(first), Some(last)] = instant_operands(times) else {
            return Ok(RateOutput::default());
        };
        let mut latest = self
            .operand_mut(last)
            .take()
            .expect("selected latest instant operand");
        let consume = latest.point.time <= consume_through;
        let result = self
            .operand(first)
            .as_ref()
            .expect("selected first instant operand")
            .point
            .evaluate(&mut latest.point, self.counter, consume, control, account);
        if !consume {
            *self.operand_mut(last) = Some(latest);
        }
        result
    }

    fn finish(
        &mut self,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<RateOutput, StorageError> {
        let output = self.finish_window(i64::MAX, control, account);
        self.floats = [None, None];
        self.histograms = [None, None];
        output
    }

    fn operand(&self, index: usize) -> &Option<HeldInstantPoint> {
        if index < 2 {
            &self.floats[index]
        } else {
            &self.histograms[index - 2]
        }
    }

    fn operand_mut(&mut self, index: usize) -> &mut Option<HeldInstantPoint> {
        if index < 2 {
            &mut self.floats[index]
        } else {
            &mut self.histograms[index - 2]
        }
    }
}

fn instant_operands(times: [Option<i64>; 4]) -> [Option<usize>; 2] {
    let mut operands = [None, None];
    for (index, time) in times.into_iter().enumerate() {
        let Some(time) = time else { continue };
        // Insert floats before histograms to reproduce Go's equal-time selection.
        match operands {
            [None, _] => operands[0] = Some(index),
            [Some(first), None] if time < times[first].unwrap() => {
                operands = [Some(index), Some(first)];
            }
            [_, None] => operands[1] = Some(index),
            [Some(first), Some(_)] if time < times[first].unwrap() => (),
            [_, Some(last)] if time > times[last].unwrap() => {
                operands = [Some(last), Some(index)];
            }
            _ => operands[0] = Some(index),
        }
    }
    operands
}
impl InstantPoint {
    pub(crate) fn time_ms(&self) -> i64 {
        self.time
    }

    pub(crate) fn is_float(&self) -> bool {
        matches!(self.value, OwnedValue::Float(_))
    }

    pub(crate) fn capture_with(
        sample: &SampleRef<'_>,
        use_start: bool,
        expired: Option<Self>,
        work: HistogramWork<'_>,
    ) -> Result<Self, StorageError> {
        let value = match (expired.map(|point| point.value), sample.value) {
            (Some(OwnedValue::Histogram(value)), SampleValueRef::FloatHistogram(source))
                if value.can_replace_expired(source, work.account()) =>
            {
                OwnedValue::Histogram(value.replace_expired_with(source, work)?)
            }
            (expired, _) => {
                drop(expired);
                OwnedValue::from_sample_with(
                    sample.value,
                    work.account(),
                    MemoryKind::Workspace,
                    work,
                )?
            }
        };
        Ok(Self {
            time: sample.time_ms,
            start: if use_start { sample.start_time_ms } else { 0 },
            value,
        })
    }

    pub(crate) fn evaluate(
        &self,
        last: &mut Self,
        counter: bool,
        take_latest: bool,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<RateOutput, StorageError> {
        let interval = last.time.wrapping_sub(self.time);
        if interval == 0 {
            return Ok(RateOutput::default());
        }
        let mut output = RateOutput::default();
        output.value = match (&self.value, &mut last.value) {
            (OwnedValue::Float(first_value), OwnedValue::Float(last_value)) => {
                let left = crate::functions::range::float::Point {
                    time: self.time,
                    start: self.start,
                    value: *first_value,
                };
                let right = crate::functions::range::float::Point {
                    time: last.time,
                    start: last.start,
                    value: *last_value,
                };
                left.instant_value(right, counter).map(OwnedValue::Float)
            }
            (OwnedValue::Histogram(first_value), OwnedValue::Histogram(last_value)) => {
                let first_h = first_value.as_ref();
                let last_h = last_value.as_ref();
                // Same-schema copying normalizes custom and present-empty fields.
                let identity = last_h.schema != crate::histogram::CUSTOM_BUCKETS_SCHEMA
                    && last_h.custom_values.is_none()
                    && last_h
                        .positive_spans
                        .is_none_or(|values| !values.is_empty())
                    && last_h
                        .negative_spans
                        .is_none_or(|values| !values.is_empty())
                    && last_h
                        .positive_buckets
                        .is_none_or(|values| !values.is_empty())
                    && last_h
                        .negative_buckets
                        .is_none_or(|values| !values.is_empty());
                let (mut value, original) = if take_latest && identity {
                    HistogramWork::new(control, account).step(1)?;
                    // A stored window consumes its last point. An overlapping window still owns it.
                    let OwnedValue::Histogram(value) =
                        std::mem::replace(&mut last.value, OwnedValue::Float(0.))
                    else {
                        unreachable!()
                    };
                    (value, None)
                } else {
                    let copied = last_value
                        .copy_to_schema_checked(last_h.schema, control, account)
                        .map_err(|error| arithmetic_error(error, control, account))?;
                    (copied, Some(last_h))
                };
                // Reset detection uses the original fields before normalization or subtraction.
                let last_h = original.unwrap_or_else(|| value.as_ref());
                if counter && (first_h.reset_hint == GAUGE || last_h.reset_hint == GAUGE) {
                    output.note(AnnotationKind::NativeHistogramNotCounter);
                } else if !counter && (first_h.reset_hint != GAUGE || last_h.reset_hint != GAUGE) {
                    output.note(AnnotationKind::NativeHistogramNotGauge);
                }
                if !counter
                    || !(start_timestamp_reset(self.start, self.time, last.start, last.time)
                        || detect_reset_with(
                            last_h,
                            first_h,
                            HistogramWork::new(control, account),
                        )?)
                {
                    match value.arithmetic_checked(first_h, true, control, account) {
                        Ok(flags) => {
                            if flags.nhcb_bounds_reconciled {
                                output.note(AnnotationKind::MismatchedCustomBuckets(
                                    HistogramOperation::Subtraction,
                                ));
                            }
                        }
                        Err(HistogramEvaluationError::Arithmetic(
                            HistogramError::IncompatibleSchema,
                        )) => {
                            output.note(AnnotationKind::MixedExponentialCustomHistograms);
                            return Ok(output);
                        }
                        Err(error) => return Err(arithmetic_error(error, control, account)),
                    }
                }
                value.set_reset_hint(GAUGE);
                value.compact_checked(control, account)?;
                if counter {
                    value.div_checked(interval as f64 / 1000.0, control, account)?;
                }
                Some(OwnedValue::Histogram(value))
            }
            _ => {
                output.note(AnnotationKind::MixedFloatsHistograms);
                None
            }
        };
        output.account_value(account);
        Ok(output)
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{
        base::accounting::EngineAccounting,
        histogram::{NOT_RESET, Span},
        model::value::{Sample, SampleValue},
        storage::{
            Cancellation, LabelRef, ProviderResources, SampleCursor, SamplePage, TimeBounds,
        },
        testing::test_storage::{GeneratedCursor, GeneratedSeries},
    };
    use std::{cell::RefCell, sync::atomic::Ordering};

    #[test]
    fn native_second_owner_retirement_preserves_endpoint_results() {
        for count in [2, 3, 4] {
            for kind in [RateKind::Rate, RateKind::Increase, RateKind::Delta] {
                let account = EngineAccounting::default().query();
                let control = Control::default();
                let samples: Vec<_> = (0..count)
                    .map(|index| {
                        let mut sample = native(index);
                        if kind == RateKind::Delta {
                            let SampleValue::FloatHistogram(histogram) = &mut sample.value else {
                                unreachable!()
                            };
                            histogram.reset_hint = GAUGE;
                        }
                        sample
                    })
                    .collect();
                let mut step = NativeStep::new(window(count).into(), kind);
                for sample in &samples {
                    step.receive(sample.as_ref(), &control, &account).unwrap();
                }
                let (mut output, owners) = crate::testing::test_storage::observe_sample_owners(
                    &account,
                    &control,
                    false,
                    || step.finish_pass(&control, &account).unwrap(),
                );
                assert_eq!(owners.released, u64::from(count > 2));
                assert_eq!(owners.created, u64::from(kind == RateKind::Delta));
                assert_eq!(step.second.is_some(), count == 2);
                assert_eq!(step.first.as_ref().unwrap().time, 1000);
                assert_eq!(step.last().time, count as i64 * 1000);
                assert_eq!(step.last().value.as_ref().count, 3.0 * count as f64);
                for _ in 0..2 {
                    if output.is_some() {
                        break;
                    }
                    for sample in &samples {
                        step.receive(sample.as_ref(), &control, &account).unwrap();
                    }
                    output = step.finish_pass(&control, &account).unwrap();
                }
                let output = output.expect("completed native rate");
                let Some(OwnedValue::Histogram(histogram)) = &output.value else {
                    panic!("native rate result required")
                };
                let interval = (count - 1) as f64;
                let mut factor = (interval + 1.0) / interval;
                if kind == RateKind::Rate {
                    factor /= count as f64;
                }
                let value = histogram.as_ref();
                assert_eq!(value.count.to_bits(), (3.0 * interval * factor).to_bits());
                assert_eq!(value.sum.to_bits(), (5.0 * interval * factor).to_bits());
                assert_eq!(
                    value.positive_buckets.unwrap(),
                    &[interval * factor, 2.0 * interval * factor]
                );
                assert_eq!(value.reset_hint, GAUGE);
                assert!(output.annotations.iter().all(Option::is_none));
                drop((step, output));
                assert_eq!(account.current_samples(), 0);
                account.snapshot().assert_memory_released();
            }
        }
    }

    #[test]
    fn native_second_owner_keeps_custom_zero_and_preparation_error_ownership() {
        for interrupted in [false, true] {
            let account = EngineAccounting::default().query();
            let control = Control::default();
            let mut step = NativeStep::new(window(3).into(), RateKind::Increase);
            let samples: Vec<_> = (0..3)
                .map(|index| {
                    let mut sample = native(index);
                    let SampleValue::FloatHistogram(histogram) = &mut sample.value else {
                        unreachable!()
                    };
                    histogram.schema = CUSTOM_BUCKETS_SCHEMA;
                    histogram.custom_values = Some(vec![1.0].into());
                    if index == 1 {
                        histogram.reset_hint = crate::histogram::COUNTER_RESET;
                    }
                    sample
                })
                .collect();
            for sample in &samples {
                step.receive(sample.as_ref(), &control, &account).unwrap();
            }
            let second = step.second.as_ref().unwrap().value.as_ref();
            let old_bounds = second.custom_values.unwrap().as_ptr();
            let old_weight =
                crate::base::statistics::weight(SampleValueRef::FloatHistogram(second));
            let before = account.current_samples();
            if interrupted {
                control.cancellation.cancel();
            }
            let (result, owners) = crate::testing::test_storage::observe_sample_owners(
                &account,
                &control,
                false,
                || step.finish_pass(&control, &account),
            );
            if interrupted {
                assert!(matches!(result, Err(StorageError::Interrupted(_))));
                assert!(step.second.is_some());
                assert_eq!(owners.created, 0);
                assert_eq!(owners.released, 0);
            } else {
                assert!(result.unwrap().is_none());
                assert!(step.second.is_none());
                assert_eq!(owners.created, 1);
                assert_eq!(owners.released, 1);
                let zero = step.zero.as_ref().unwrap().as_ref();
                assert_eq!(zero.custom_values, Some(&[1.0][..]));
                assert_ne!(zero.custom_values.unwrap().as_ptr(), old_bounds);
                assert_eq!(
                    account.current_samples(),
                    before - old_weight
                        + crate::base::statistics::weight(SampleValueRef::FloatHistogram(zero))
                );
                for sample in &samples {
                    step.receive(sample.as_ref(), &control, &account).unwrap();
                }
                assert!(step.finish_pass(&control, &account).unwrap().is_none());
                for sample in &samples {
                    step.receive(sample.as_ref(), &control, &account).unwrap();
                }
                let output = step.finish_pass(&control, &account).unwrap().unwrap();
                let Some(OwnedValue::Histogram(value)) = &output.value else {
                    panic!("custom result required")
                };
                assert_eq!(value.as_ref().custom_values, Some(&[1.0][..]));
                // Counter extrapolation stops at the estimated zero crossing.
                assert_eq!(value.as_ref().positive_buckets, Some(&[4.0, 8.0][..]));
                assert!(output.annotations.iter().all(Option::is_none));
            }
            drop(step);
            assert_eq!(account.current_samples(), 0);
            account.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn native_second_owner_replay_faults_and_retirement_cancellation_release_owners() {
        for kind in [RateKind::Rate, RateKind::Increase] {
            for page in [1, 17, 1024] {
                for pass in [3, 4] {
                    for cancel in [false, true] {
                        let control = Control::default();
                        let operation = AcquisitionOperation::Next(pass, 0);
                        let source = AcquisitionSeries {
                            source: GeneratedSeries::new(3, page, native),
                            failure: (!cancel).then_some(operation),
                            cancel_at: cancel.then_some(operation),
                            cancellation: control.cancellation.clone(),
                            operations: RefCell::new(Vec::new()),
                        };
                        let account = EngineAccounting::default().query();
                        let result = evaluate(
                            &source,
                            window(3),
                            RateFunction::Extrapolated(kind),
                            None,
                            &control,
                            &account,
                        );
                        if cancel {
                            assert!(matches!(result, Err(StorageError::Interrupted(_))));
                        } else {
                            assert!(
                                matches!(result, Err(StorageError::Provider(ref message)) if message.as_ref() == b"rate acquisition failed")
                            );
                        }
                        assert!(source.operations.borrow().contains(&operation));
                        drop(result);
                        source.assert_closed(&account);
                    }
                }
            }
        }
        for kind in [RateKind::Rate, RateKind::Increase, RateKind::Delta] {
            let account = EngineAccounting::default().query();
            let control = Control::default();
            let mut step = NativeStep::new(window(3).into(), kind);
            for index in 0..3 {
                step.receive(native(index).as_ref(), &control, &account)
                    .unwrap();
            }
            let (result, owners) = crate::testing::test_storage::observe_sample_owners(
                &account,
                &control,
                true,
                || step.finish_pass(&control, &account),
            );
            assert_eq!(owners.released, 1);
            assert!(step.second.is_none());
            if kind == RateKind::Delta {
                assert!(matches!(result, Err(StorageError::Interrupted(_))));
            } else {
                assert!(result.unwrap().is_none());
                assert!(matches!(
                    step.receive(native(0).as_ref(), &control, &account),
                    Err(StorageError::Interrupted(_))
                ));
            }
            drop(step);
            assert_eq!(account.current_samples(), 0);
            account.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn instant_native_final_owner_preserves_normalization_and_allocation_identity() {
        for shape in ["ordinary", "custom", "empty", "extra-custom"] {
            for (counter, reset) in [(false, false), (true, false), (true, true)] {
                let account = EngineAccounting::default().query();
                let control = Control::default();
                let mut step = InstantStep {
                    counter,
                    start_timestamps: true,
                    floats: [None, None],
                    histograms: [None, None],
                };
                for index in 0..2 {
                    let mut sample = native(index);
                    if reset && index == 1 {
                        sample.start_time_ms = 1500;
                    }
                    let SampleValue::FloatHistogram(histogram) = &mut sample.value else {
                        unreachable!()
                    };
                    histogram.reset_hint = if counter { NOT_RESET } else { GAUGE };
                    match shape {
                        "custom" => {
                            histogram.schema = crate::histogram::CUSTOM_BUCKETS_SCHEMA;
                            histogram.custom_values = Some(vec![1.0].into());
                        }
                        "empty" => {
                            histogram.negative_spans = Some(Vec::new().into());
                            histogram.negative_buckets = Some(Vec::new().into());
                        }
                        "extra-custom" => histogram.custom_values = Some(vec![1.0].into()),
                        _ => {}
                    }
                    step.receive(sample.as_ref(), &control, &account).unwrap();
                }
                let OwnedValue::Histogram(last) = &step.histograms[1].as_ref().unwrap().point.value
                else {
                    unreachable!()
                };
                let pointer = last.as_ref().positive_buckets.unwrap().as_ptr();
                let (output, owners) = crate::testing::test_storage::observe_sample_owners(
                    &account,
                    &control,
                    false,
                    || step.finish(&control, &account).unwrap(),
                );
                assert_eq!(owners.created, u64::from(shape != "ordinary"));
                assert_eq!(owners.released, 1 + u64::from(shape != "ordinary"));
                let Some(OwnedValue::Histogram(value)) = &output.value else {
                    unreachable!()
                };
                let value = value.as_ref();
                let factor = if reset { 2.0 } else { 1.0 };
                assert_eq!(value.count.to_bits(), (3.0_f64 * factor).to_bits());
                assert_eq!(value.sum.to_bits(), (5.0_f64 * factor).to_bits());
                assert_eq!(value.positive_buckets.unwrap(), &[factor, 2.0 * factor]);
                assert_eq!(value.reset_hint, GAUGE);
                assert!(value.negative_spans.is_none());
                assert!(value.negative_buckets.is_none());
                assert_eq!(
                    value.custom_values,
                    (shape == "custom").then_some(&[1.0][..])
                );
                assert!(output.annotations.iter().all(Option::is_none));
                if shape == "ordinary" && reset {
                    assert_eq!(value.positive_buckets.unwrap().as_ptr(), pointer);
                }
                drop((output, step));
                account.snapshot().assert_memory_released();
            }
        }
    }

    #[test]
    fn instant_native_final_owner_observes_entry_and_bucket_interruption() {
        for counter in [false, true] {
            for budget in [None, Some(1), Some(3), Some(1024), Some(4096)] {
                let account = EngineAccounting::default().query();
                let control = Control::default();
                let mut step = InstantStep {
                    counter,
                    start_timestamps: false,
                    floats: [None, None],
                    histograms: [None, None],
                };
                for index in 0..2 {
                    let mut sample = native(index);
                    let SampleValue::FloatHistogram(histogram) = &mut sample.value else {
                        unreachable!()
                    };
                    histogram.reset_hint = if counter { 0 } else { GAUGE };
                    histogram.positive_spans.as_mut().unwrap()[0].length = 4096;
                    histogram.positive_buckets = Some(vec![index as f64 + 1.0; 4096].into());
                    step.receive(sample.as_ref(), &control, &account).unwrap();
                }
                let (result, owners) = crate::testing::test_storage::observe_sample_owners(
                    &account,
                    &control,
                    false,
                    || {
                        if let Some(budget) = budget {
                            crate::testing::test_storage::interrupt_after_work(
                                &account,
                                &control,
                                budget,
                                || step.finish(&control, &account),
                            )
                        } else {
                            control.cancellation.cancel();
                            step.finish(&control, &account)
                        }
                    },
                );
                assert!(
                    matches!(
                        result,
                        Err(StorageError::Interrupted(
                            crate::storage::Interrupted::Cancelled
                        ))
                    ),
                    "{counter}/{budget:?}"
                );
                assert_eq!(owners.created, 0);
                assert_eq!(owners.released, 2);
                assert!(step.histograms.iter().all(Option::is_none));
                drop((result, step));
                account.snapshot().assert_memory_released();
            }
        }
    }

    #[test]
    fn instant_native_final_owner_releases_partial_errors_and_schema_warnings() {
        for mode in ["error", "custom-first", "custom-last"] {
            let account = EngineAccounting::default().query();
            let control = Control::default();
            let mut step = InstantStep {
                counter: false,
                start_timestamps: false,
                floats: [None, None],
                histograms: [None, None],
            };
            for index in 0..2 {
                let mut sample = native(index);
                let SampleValue::FloatHistogram(histogram) = &mut sample.value else {
                    unreachable!()
                };
                histogram.reset_hint = GAUGE;
                if mode == "error" && index == 0 {
                    histogram.positive_buckets = Some(vec![1.0].into());
                } else if (mode == "custom-first" && index == 0)
                    || (mode == "custom-last" && index == 1)
                {
                    histogram.schema = crate::histogram::CUSTOM_BUCKETS_SCHEMA;
                    histogram.custom_values = Some(vec![1.0].into());
                }
                step.receive(sample.as_ref(), &control, &account).unwrap();
            }
            let (result, owners) = crate::testing::test_storage::observe_sample_owners(
                &account,
                &control,
                false,
                || step.finish(&control, &account),
            );
            assert_eq!(owners.created, u64::from(mode == "custom-last"));
            assert_eq!(owners.released, 2 + u64::from(mode == "custom-last"));
            if mode == "error" {
                let Err(StorageError::Runtime { wrapped, message }) = &result else {
                    panic!("expected checked subtraction error")
                };
                assert!(*wrapped);
                assert_eq!(
                    &message[..],
                    b"unexpected error: runtime error: index out of range [1] with length 1"
                );
            } else {
                let output = result.as_ref().unwrap();
                assert!(output.value.is_none());
                assert_eq!(
                    output
                        .annotations
                        .iter()
                        .flatten()
                        .copied()
                        .collect::<Vec<_>>(),
                    vec![AnnotationKind::MixedExponentialCustomHistograms]
                );
            }
            assert!(step.histograms.iter().all(Option::is_none));
            drop((result, step));
            account.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn instant_native_expired_owners_preserve_values_and_reduce_allocations() {
        for (counter, varying) in [(false, false), (true, false), (false, true), (true, true)] {
            let account = EngineAccounting::default().query();
            let reference_account = EngineAccounting::default().query();
            let control = Control::default();
            let create = || InstantStep {
                counter,
                start_timestamps: false,
                floats: [None, None],
                histograms: [None, None],
            };
            let mut actual = create();
            let mut reference = create();
            let (_, owners) = crate::testing::test_storage::observe_sample_owners(
                &account,
                &control,
                false,
                || {
                    for index in 0..32 {
                        let mut sample = native(index);
                        if varying {
                            let SampleValue::FloatHistogram(histogram) = &mut sample.value else {
                                unreachable!()
                            };
                            let width = 2 + index % 3;
                            histogram.positive_spans.as_mut().unwrap()[0].length = width as u32;
                            histogram.positive_buckets =
                                Some(vec![index as f64 + 1.0; width].into());
                        }
                        actual.receive(sample.as_ref(), &control, &account).unwrap();
                        // Force the pre-reuse fresh-copy path for an independent allocation baseline.
                        drop(reference.histograms[0].take());
                        reference
                            .receive(sample.as_ref(), &control, &reference_account)
                            .unwrap();
                        assert_eq!(
                            account.current_samples(),
                            reference_account.current_samples()
                        );
                    }
                },
            );
            assert_eq!(owners.created, 2);
            let before = reference_account.snapshot();
            let after = account.snapshot();
            assert_eq!(after.work, before.work);
            assert_eq!(after.statistics.samples, before.statistics.samples);
            for (after, before) in after.memory.iter().zip(before.memory) {
                assert!(after.peak <= before.peak);
            }
            let workspace = MemoryKind::Workspace as usize;
            assert!(after.memory[workspace].acquired * 4 < before.memory[workspace].acquired);
            let expected = reference.finish(&control, &reference_account).unwrap();
            let output = actual.finish(&control, &account).unwrap();
            assert_instant_outputs_equal(&output, &expected);
            drop(actual);
            drop(reference);
            drop(expected);
            drop(output);
            account.snapshot().assert_memory_released();
            reference_account.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn instant_native_expired_owners_preserve_partial_copy_credit() {
        for budget in [None, Some(1), Some(3), Some(1024), Some(2048)] {
            let account = EngineAccounting::default().query();
            let control = Control::default();
            let mut step = InstantStep {
                counter: true,
                start_timestamps: false,
                floats: [None, None],
                histograms: [None, None],
            };
            let mut sample = native(0);
            let SampleValue::FloatHistogram(histogram) = &mut sample.value else {
                unreachable!()
            };
            histogram.positive_spans.as_mut().unwrap()[0].length = 4096;
            histogram.positive_buckets = Some(vec![1.0; 4096].into());
            for index in 0..2 {
                sample.time_ms = (index + 1) * 1000;
                step.receive(sample.as_ref(), &control, &account).unwrap();
            }
            let peak = account.snapshot().statistics.samples.peak_samples;
            let (result, owners) = crate::testing::test_storage::observe_sample_owners(
                &account,
                &control,
                budget.is_none(),
                || {
                    if let Some(budget) = budget {
                        crate::testing::test_storage::interrupt_after_work(
                            &account,
                            &control,
                            budget,
                            || step.receive(sample.as_ref(), &control, &account),
                        )
                    } else {
                        step.receive(sample.as_ref(), &control, &account)
                    }
                },
            );
            assert!(matches!(
                result,
                Err(StorageError::Interrupted(
                    crate::storage::Interrupted::Cancelled
                ))
            ));
            assert_eq!(owners.created, 0);
            assert_eq!(owners.released, 1);
            assert_eq!(account.snapshot().statistics.samples.peak_samples, peak);
            assert!(step.histograms[0].is_some());
            assert!(step.histograms[1].is_none());
            assert_eq!(
                account.current_samples(),
                crate::base::statistics::weight(
                    step.histograms[0].as_ref().unwrap().point.value.as_ref()
                )
            );
            drop(step);
            account.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn instant_native_expired_owners_reuse_integer_origin_with_cloned_query() {
        let account = EngineAccounting::default().query();
        let reference_account = EngineAccounting::default().query();
        let control = Control::default();
        let create = || InstantStep {
            counter: false,
            start_timestamps: false,
            floats: [None, None],
            histograms: [None, None],
        };
        let mut actual = create();
        let mut reference = create();
        for index in 0..4 {
            let mut sample = native(index);
            if index < 2 {
                sample.value = SampleValue::IntegerHistogram(crate::histogram::IntegerHistogram {
                    positive_spans: Some(vec![Span {
                        offset: 0,
                        length: 2,
                    }]),
                    positive_buckets: Some(vec![index as i64 + 1, index as i64 + 1]),
                    count: 3 * (index as u64 + 1),
                    sum: 5.0 * (index as f64 + 1.0),
                    ..crate::histogram::IntegerHistogram::default()
                });
            }
            let (_, owners) = crate::testing::test_storage::observe_sample_owners(
                &account,
                &control,
                false,
                || {
                    actual
                        .receive(sample.as_ref(), &control, &account.clone())
                        .unwrap();
                },
            );
            assert_eq!(owners.created, u64::from(index < 2));
            drop(reference.histograms[0].take());
            reference
                .receive(sample.as_ref(), &control, &reference_account)
                .unwrap();
            assert_eq!(
                account.current_samples(),
                reference_account.current_samples()
            );
        }
        let expected = reference.finish(&control, &reference_account).unwrap();
        let output = actual.finish(&control, &account).unwrap();
        assert_instant_outputs_equal(&output, &expected);
        drop((actual, reference, expected, output));
        account.snapshot().assert_memory_released();
        reference_account.snapshot().assert_memory_released();
    }

    #[test]
    fn instant_native_expired_owners_keep_varying_layouts_and_query_affinity() {
        for shape in ["width", "custom", "empty", "query"] {
            let engine = EngineAccounting::default();
            let account = engine.query();
            let other = engine.query();
            let reference_account = EngineAccounting::default().query();
            let control = Control::default();
            let create = || InstantStep {
                counter: false,
                start_timestamps: false,
                floats: [None, None],
                histograms: [None, None],
            };
            let mut actual = create();
            let mut reference = create();
            for index in 0..8 {
                let mut sample = native(index);
                let SampleValue::FloatHistogram(histogram) = &mut sample.value else {
                    unreachable!()
                };
                match shape {
                    "width" => {
                        let width = if index % 4 < 2 { 256 } else { 8 };
                        histogram.positive_spans.as_mut().unwrap()[0].length = width;
                        histogram.positive_buckets =
                            Some(vec![index as f64 + 1.0; width as usize].into());
                    }
                    "custom" => {
                        histogram.schema = crate::histogram::CUSTOM_BUCKETS_SCHEMA;
                        histogram.custom_values = Some(vec![1.0].into());
                    }
                    "empty" => {
                        histogram.negative_spans = (index % 4 < 2).then(|| Vec::new().into());
                        histogram.negative_buckets = (index % 4 < 2).then(|| Vec::new().into());
                    }
                    _ => {}
                }
                let target = if shape == "query" && index % 4 >= 2 {
                    &other
                } else {
                    &account
                };
                let (_, owners) = crate::testing::test_storage::observe_sample_owners(
                    target,
                    &control,
                    false,
                    || {
                        actual.receive(sample.as_ref(), &control, target).unwrap();
                    },
                );
                assert_eq!(owners.created, 1, "{shape}/{index}");
                drop(reference.histograms[0].take());
                reference
                    .receive(sample.as_ref(), &control, &reference_account)
                    .unwrap();
            }
            if shape != "query" {
                let before = reference_account.snapshot();
                let after = account.snapshot();
                assert_eq!(after.work, before.work);
                assert_eq!(after.statistics.samples, before.statistics.samples);
                assert_eq!(after.memory, before.memory);
            }
            let expected = reference.finish(&control, &reference_account).unwrap();
            let output = actual.finish(&control, &account).unwrap();
            assert_instant_outputs_equal(&output, &expected);
            drop(actual);
            drop(reference);
            drop(expected);
            drop(output);
            account.snapshot().assert_memory_released();
            other.snapshot().assert_memory_released();
            reference_account.snapshot().assert_memory_released();
        }
    }

    fn native(index: usize) -> Sample {
        let value = index as f64 + 1.0;
        Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(FloatHistogram {
                reset_hint: NOT_RESET,
                count: 3.0 * value,
                sum: 5.0 * value,
                positive_spans: Some(
                    vec![Span {
                        offset: 0,
                        length: 2,
                    }]
                    .into(),
                ),
                positive_buckets: Some(vec![value, 2.0 * value].into()),
                ..FloatHistogram::default()
            }),
        }
    }
    fn window(count: usize) -> RateWindow {
        RateWindow {
            start_ms: 0,
            end_ms: count as i64 * 1000,
            range_ns: count as i64 * 1_000_000_000,
            start_timestamps: false,
        }
    }

    fn acquisition_window(end_ms: i64) -> MatrixWindow {
        MatrixWindow {
            first_end_ms: end_ms,
            end_ms,
            range_ms: end_ms,
            buffer_ms: None,
            step_ms: 1000,
            data_bounds: TimeBounds {
                start_ms: 1,
                end_ms,
            },
            statistics: false,
            reduce_delta: true,
            resume: None,
        }
    }

    fn reset_sensitive(index: usize) -> Sample {
        Sample {
            value: SampleValue::Float([1e16, 1.0, 1.0, 0.0][index]),
            ..crate::testing::test_storage::counter(index)
        }
    }
    fn exceptional_float(index: usize) -> Sample {
        Sample {
            value: SampleValue::Float(
                [
                    f64::from_bits(0x7ff8_0000_0000_0042),
                    f64::INFINITY,
                    -0.0,
                    f64::NEG_INFINITY,
                ][index],
            ),
            ..crate::testing::test_storage::counter(index)
        }
    }
    fn start_reset(index: usize) -> Sample {
        Sample {
            start_time_ms: [500, 1500, 1500, 3500][index],
            ..crate::testing::test_storage::counter(index)
        }
    }
    fn stale_float(index: usize) -> Sample {
        Sample {
            value: SampleValue::Float(if index == 1 {
                f64::from_bits(crate::model::value::STALE_NAN_BITS)
            } else {
                index as f64
            }),
            ..crate::testing::test_storage::counter(index)
        }
    }

    type FloatCase = (&'static str, fn(usize) -> Sample, bool);

    fn acquisition_float_cases() -> [FloatCase; 13] {
        fn values(index: usize, points: [f64; 4]) -> Sample {
            Sample {
                value: SampleValue::Float(points[index]),
                ..crate::testing::test_storage::counter(index)
            }
        }
        [
            ("monotone", crate::testing::test_storage::counter, true),
            ("constant", |i| values(i, [7.0; 4]), true),
            ("negative", |i| values(i, [-4.0, -3.0, -2.0, -1.0]), true),
            (
                "ordinary-nan",
                |i| values(i, [100.0, f64::from_bits(0x7ff8_0000_0000_0042), 0.0, 10.0]),
                true,
            ),
            ("signed-zero", |i| values(i, [-0.0, 0.0, -0.0, 0.0]), true),
            ("infinity", |i| values(i, [f64::INFINITY; 4]), true),
            ("stale-monotone", stale_float, true),
            (
                "interior-reset",
                |i| values(i, [100.0, 0.0, 150.0, 160.0]),
                true,
            ),
            ("reset-arithmetic", reset_sensitive, false),
            ("exceptional-reset", exceptional_float, false),
            (
                "stale-reset",
                |i| {
                    values(
                        i,
                        [
                            100.0,
                            f64::from_bits(crate::model::value::STALE_NAN_BITS),
                            0.0,
                            10.0,
                        ],
                    )
                },
                true,
            ),
            ("start-reset", start_reset, true),
            (
                "start-overlap",
                |i| Sample {
                    start_time_ms: [500, 750, 750, 750][i],
                    ..crate::testing::test_storage::counter(i)
                },
                true,
            ),
        ]
    }

    #[test]
    fn completed_single_reset_windows_preserve_results_before_replay_guard() {
        let shapes = acquisition_float_cases();
        let mut guarded = Vec::new();
        let mut completed = 0;
        for page in [1, 17, 1024] {
            for kind in [RateKind::Rate, RateKind::Increase, RateKind::Delta] {
                for start_timestamps in [false, true] {
                    for (name, sample, replay_free) in shapes {
                        let source = GeneratedSeries::new(4, page, sample);
                        let original = GeneratedSeries::new(4, page, sample);
                        let account = EngineAccounting::default().query();
                        let original_account = EngineAccounting::default().query();
                        let mut input = window(4);
                        input.start_timestamps = start_timestamps;
                        let expected = crate::functions::range::float::rate(
                            &original,
                            input,
                            kind,
                            &Control::default(),
                            &original_account,
                        )
                        .unwrap();
                        let output = evaluate(
                            &source,
                            input,
                            RateFunction::Extrapolated(kind),
                            Some(acquisition_window(4000)),
                            &Control::default(),
                            &account,
                        )
                        .unwrap();
                        let (RateValue::Float(expected_value), Some(OwnedValue::Float(actual))) =
                            (expected.value, &output.value)
                        else {
                            panic!("complete four-point float output for {name}");
                        };
                        assert_eq!(
                            actual.to_bits(),
                            expected_value.to_bits(),
                            "{name}, {kind:?}"
                        );
                        let notes: Vec<_> = output.annotations.iter().flatten().copied().collect();
                        assert_eq!(
                            notes,
                            if expected.start_time_overlap {
                                vec![AnnotationKind::StartTimeOverlap]
                            } else {
                                Vec::new()
                            },
                            "{name}, {kind:?}"
                        );
                        assert!(output.nonempty);
                        let live = (0..4)
                            .filter(|&i| !sample(i).as_ref().value.is_stale())
                            .count() as u64;
                        assert_eq!(output.progress.as_ref().unwrap().sample_units, live);
                        assert_eq!(output.float_samples.as_ref().unwrap().units(), 1);
                        assert_eq!(account.current_samples(), 1);
                        let reads = account.snapshot().statistics.samples.samples_read;
                        let walks = source.counters.opened.load(Ordering::Relaxed);
                        assert_eq!(source.counters.active.load(Ordering::Relaxed), 0);
                        assert_eq!(source.counters.peak.load(Ordering::Relaxed), 1);
                        let eligible = kind != RateKind::Delta && !start_timestamps && replay_free;
                        if eligible {
                            guarded.push((name, page, kind, walks, reads, live));
                        } else {
                            assert_eq!(walks, if kind == RateKind::Delta { 1 } else { 3 });
                            assert_eq!(
                                reads,
                                original_account.snapshot().statistics.samples.samples_read
                            );
                        }
                        drop(output);
                        account.snapshot().assert_memory_released();
                        original_account.snapshot().assert_memory_released();
                        assert_eq!(original.counters.active.load(Ordering::Relaxed), 0);
                        assert_eq!(
                            original.counters.opened.load(Ordering::Relaxed),
                            if kind == RateKind::Delta { 1 } else { 2 }
                        );
                        completed += 1;
                    }
                }
            }
        }
        assert_eq!(completed, 234);
        assert_eq!(guarded.len(), 66);
        println!(
            "single-reset complete234-values-annotations-progress-leases-release guarded66 float_step_bytes={} rate_step_bytes={}",
            std::mem::size_of::<FloatStep>(),
            std::mem::size_of::<Step>()
        );
        for &(name, page, kind, walks, reads, live) in &guarded {
            println!(
                "single-reset acquisition name={name} page={page} kind={kind:?} walks={walks} reads={reads} live={live}"
            );
        }
        for (name, page, kind, walks, reads, live) in guarded {
            assert_eq!(
                walks, 1,
                "completed single-reset acquisition replayed: {name}, {kind:?}, page={page}"
            );
            assert_eq!(reads, live, "removed reset reads must not be credited");
        }
    }

    fn single_reset_sample(index: usize) -> Sample {
        Sample {
            value: SampleValue::Float(if index < 3 {
                100.0 + index as f64
            } else {
                (index - 3) as f64
            }),
            ..crate::testing::test_storage::counter(index)
        }
    }

    #[test]
    fn single_reset_acquisition_keeps_subtraction_before_correction() {
        fn one(index: usize) -> Sample {
            Sample {
                value: SampleValue::Float([18_014_398_509_481_984.0, 0.0, 1.0, 1.0][index]),
                ..crate::testing::test_storage::counter(index)
            }
        }
        for page in [1, 17, 1024] {
            for kind in [RateKind::Rate, RateKind::Increase] {
                for (sample, single) in
                    [(one as fn(usize) -> Sample, true), (reset_sensitive, false)]
                {
                    let account = EngineAccounting::default().query();
                    let original_account = EngineAccounting::default().query();
                    let source = GeneratedSeries::new(4, page, sample);
                    let original = GeneratedSeries::new(4, page, sample);
                    let expected = crate::functions::range::float::rate(
                        &original,
                        window(4),
                        kind,
                        &Control::default(),
                        &original_account,
                    )
                    .unwrap();
                    let output = evaluate(
                        &source,
                        window(4),
                        RateFunction::Extrapolated(kind),
                        Some(acquisition_window(4000)),
                        &Control::default(),
                        &account,
                    )
                    .unwrap();
                    let (RateValue::Float(expected), Some(OwnedValue::Float(actual))) =
                        (expected.value, &output.value)
                    else {
                        panic!("complete Float correction")
                    };
                    assert_eq!(actual.to_bits(), expected.to_bits());
                    if single {
                        assert_eq!(actual.to_bits(), 0.0_f64.to_bits());
                    } else {
                        assert!(*actual > 0.0);
                    }
                    assert!(output.annotations.iter().all(Option::is_none));
                    assert!(output.nonempty);
                    assert_eq!(output.progress.as_ref().unwrap().sample_units, 4);
                    assert_eq!(account.current_samples(), 1);
                    assert_eq!(account.snapshot().statistics.samples.peak_samples, 4);
                    assert_eq!(
                        account.snapshot().statistics.samples.samples_read,
                        if single { 4 } else { 8 }
                    );
                    assert_eq!(
                        source.counters.opened.load(Ordering::Relaxed),
                        if single { 1 } else { 3 }
                    );
                    drop(output);
                    assert_eq!(account.current_samples(), 0);
                    assert_eq!(source.counters.active.load(Ordering::Relaxed), 0);
                    account.snapshot().assert_memory_released();
                    original_account.snapshot().assert_memory_released();
                }
            }
        }
    }

    #[test]
    fn single_reset_predecessor_is_charged_before_receive_cancellation() {
        fn two(index: usize) -> Sample {
            Sample {
                value: SampleValue::Float([100.0, 0.0, 50.0, 0.0][index]),
                ..crate::testing::test_storage::counter(index)
            }
        }
        for kind in [RateKind::Rate, RateKind::Increase] {
            let account = EngineAccounting::default().query();
            let source = GeneratedSeries::new(4, 1, two);
            let mut step = FloatStep::new(window(4).into(), kind);
            step.scan(
                &source,
                Some(acquisition_window(4000)),
                &Control::default(),
                &account,
            )
            .unwrap();
            let work = account.snapshot().work;
            drop(step);
            assert_eq!(account.current_samples(), 0);
            let mut first = Vec::new();
            let mut second = Vec::new();
            for budget in 1..=work {
                let control = Control::default();
                let account = EngineAccounting::default().query();
                let source = GeneratedSeries::new(4, 1, two);
                let mut step = FloatStep::new(window(4).into(), kind);
                let result = crate::testing::test_storage::interrupt_after_work(
                    &account,
                    &control,
                    budget,
                    || step.scan(&source, Some(acquisition_window(4000)), &control, &account),
                );
                let snapshot = account.snapshot();
                if matches!(
                    result,
                    Err(StorageError::Interrupted(
                        crate::storage::Interrupted::Cancelled
                    ))
                ) {
                    assert_eq!(snapshot.statistics.samples.samples_read, 0);
                    if snapshot.samples_fetched == 3 && account.current_samples() == 3 {
                        assert_eq!(snapshot.statistics.samples.peak_samples, 3);
                        first.push(budget);
                    }
                    if snapshot.samples_fetched == 5
                        && account.current_samples() == 2
                        && snapshot.statistics.samples.peak_samples == 3
                    {
                        second.push(budget);
                    }
                }
                assert_eq!(source.counters.active.load(Ordering::Relaxed), 0);
                drop(step);
                assert_eq!(account.current_samples(), 0);
                account.snapshot().assert_memory_released();
            }
            assert!(
                !first.is_empty(),
                "first correction must be charged before receive polls cancellation"
            );
            assert!(
                second.contains(&(work - 1)),
                "second reset must release the provisional correction before receive"
            );
            println!("single-reset cancellation kind={kind:?} first={first:?} second={second:?}");
        }
    }

    #[test]
    fn single_reset_acquisition_faults_preserve_required_consumption() {
        fn one(index: usize) -> Sample {
            Sample {
                value: SampleValue::Float([100.0, 0.0, 1.0, 2.0][index]),
                ..crate::testing::test_storage::counter(index)
            }
        }
        fn mixed(index: usize) -> Sample {
            if index == 3 {
                native(index)
            } else {
                one(index)
            }
        }
        fn stale_native(index: usize) -> Sample {
            if index == 3 {
                let mut sample = native(index);
                let SampleValue::FloatHistogram(value) = &mut sample.value else {
                    unreachable!()
                };
                value.sum = f64::from_bits(crate::model::value::STALE_NAN_BITS);
                sample
            } else {
                one(index)
            }
        }
        for page in [1, 17, 1024] {
            for kind in [RateKind::Rate, RateKind::Increase] {
                for (index, sample) in [
                    one as fn(usize) -> Sample,
                    reset_sensitive,
                    mixed,
                    stale_native,
                ]
                .into_iter()
                .enumerate()
                {
                    let control = Control::default();
                    let source = AcquisitionSeries {
                        source: GeneratedSeries::new(4, page, sample),
                        failure: None,
                        cancel_at: None,
                        cancellation: control.cancellation.clone(),
                        operations: RefCell::new(Vec::new()),
                    };
                    let account = EngineAccounting::default().query();
                    let output = evaluate(
                        &source,
                        window(4),
                        RateFunction::Extrapolated(kind),
                        Some(acquisition_window(4000)),
                        &control,
                        &account,
                    )
                    .unwrap();
                    assert_eq!(output.value.is_none(), index == 2);
                    if index == 0 {
                        assert_eq!(source.source.counters.opened.load(Ordering::Relaxed), 1);
                    } else {
                        assert!(
                            source
                                .operations
                                .borrow()
                                .contains(&AcquisitionOperation::Open(2))
                        );
                    }
                    drop(output);
                    source.assert_closed(&account);
                    for operation in source.operations.into_inner() {
                        for cancellation in [false, true] {
                            if !cancellation && matches!(operation, AcquisitionOperation::Close(_))
                            {
                                continue;
                            }
                            let control = Control::default();
                            let account = EngineAccounting::default().query();
                            let source = AcquisitionSeries {
                                source: GeneratedSeries::new(4, page, sample),
                                failure: (!cancellation).then_some(operation),
                                cancel_at: cancellation.then_some(operation),
                                cancellation: control.cancellation.clone(),
                                operations: RefCell::new(Vec::new()),
                            };
                            let result = evaluate(
                                &source,
                                window(4),
                                RateFunction::Extrapolated(kind),
                                Some(acquisition_window(4000)),
                                &control,
                                &account,
                            );
                            if cancellation {
                                assert!(
                                    matches!(
                                        result,
                                        Err(StorageError::Interrupted(
                                            crate::storage::Interrupted::Cancelled
                                        ))
                                    ),
                                    "{operation:?}"
                                );
                            } else {
                                assert!(
                                    matches!(result, Err(StorageError::Provider(_))),
                                    "{operation:?}"
                                );
                            }
                            drop(result);
                            source.assert_closed(&account);
                        }
                    }
                }
            }
        }
    }

    #[test]
    fn single_reset_acquisition_retains_uncertified_paths() {
        for page in [1, 17, 1024] {
            for kind in [RateKind::Rate, RateKind::Increase, RateKind::Delta] {
                for mode in 0..6 {
                    let source = GeneratedSeries::new(8, page, single_reset_sample);
                    let original = GeneratedSeries::new(8, page, single_reset_sample);
                    let account = EngineAccounting::default().query();
                    let original_account = EngineAccounting::default().query();
                    let mut input = window(8);
                    input.start_timestamps = mode == 5;
                    let mut matrix = acquisition_window(8000);
                    match mode {
                        1 => matrix.statistics = true,
                        2 => matrix.buffer_ms = Some(8000),
                        3 => matrix.reduce_delta = false,
                        4 => input.start_ms = -1,
                        _ => (),
                    }
                    let expected = crate::functions::range::float::rate(
                        &original,
                        input,
                        kind,
                        &Control::default(),
                        &original_account,
                    )
                    .unwrap();
                    let output = evaluate(
                        &source,
                        input,
                        RateFunction::Extrapolated(kind),
                        (mode != 0).then_some(matrix),
                        &Control::default(),
                        &account,
                    )
                    .unwrap();
                    let (RateValue::Float(expected), Some(OwnedValue::Float(actual))) =
                        (expected.value, &output.value)
                    else {
                        panic!("fallback Float")
                    };
                    assert_eq!(actual.to_bits(), expected.to_bits(), "mode={mode}");
                    assert!(output.annotations.iter().all(Option::is_none));
                    if kind != RateKind::Delta {
                        assert!(source.counters.opened.load(Ordering::Relaxed) > 1);
                    }
                    drop(output);
                    assert_eq!(source.counters.active.load(Ordering::Relaxed), 0);
                    assert_eq!(account.current_samples(), 0);
                    account.snapshot().assert_memory_released();
                    original_account.snapshot().assert_memory_released();
                }
            }
        }
    }

    #[test]
    fn single_reset_long_histories_keep_one_page_and_fixed_state() {
        for page in [1, 17, 1024] {
            for kind in [RateKind::Rate, RateKind::Increase] {
                let mut peaks = None;
                for count in [2048, 100000] {
                    let source = GeneratedSeries::new(count, page, single_reset_sample);
                    let original = GeneratedSeries::new(count, page, single_reset_sample);
                    let account = EngineAccounting::default().query();
                    let original_account = EngineAccounting::default().query();
                    let expected = crate::functions::range::float::rate(
                        &original,
                        window(count),
                        kind,
                        &Control::default(),
                        &original_account,
                    )
                    .unwrap();
                    let output = evaluate(
                        &source,
                        window(count),
                        RateFunction::Extrapolated(kind),
                        Some(acquisition_window(count as i64 * 1000)),
                        &Control::default(),
                        &account,
                    )
                    .unwrap();
                    let (RateValue::Float(expected), Some(OwnedValue::Float(actual))) =
                        (expected.value, &output.value)
                    else {
                        panic!("long Float")
                    };
                    assert_eq!(actual.to_bits(), expected.to_bits());
                    assert!(output.annotations.iter().all(Option::is_none));
                    assert_eq!(output.progress.as_ref().unwrap().sample_units, count as u64);
                    assert_eq!(
                        account.snapshot().statistics.samples.samples_read,
                        count as u64
                    );
                    assert_eq!(account.snapshot().statistics.samples.peak_samples, 4);
                    assert_eq!(source.counters.opened.load(Ordering::Relaxed), 1);
                    assert_eq!(source.counters.peak.load(Ordering::Relaxed), 1);
                    let current = account.snapshot().memory.map(|value| value.peak);
                    if let Some(previous) = peaks {
                        assert_eq!(current, previous);
                    }
                    peaks = Some(current);
                    drop(output);
                    assert_eq!(account.current_samples(), 0);
                    assert_eq!(source.counters.active.load(Ordering::Relaxed), 0);
                    account.snapshot().assert_memory_released();
                    original_account.snapshot().assert_memory_released();
                }
            }
        }
    }

    #[test]
    fn float_rate_acquisition_reuses_completed_no_reset_windows() {
        let mut completed = 0;
        for page in [1, 17, 1024] {
            for kind in [RateKind::Rate, RateKind::Increase, RateKind::Delta] {
                for start_timestamps in [false, true] {
                    for (shape, (count, sample)) in [
                        (
                            0,
                            crate::testing::test_storage::counter as fn(usize) -> Sample,
                        ),
                        (1, crate::testing::test_storage::counter),
                        (4, crate::testing::test_storage::counter),
                        (4, reset_sensitive),
                        (4, exceptional_float),
                        (4, start_reset),
                        (4, stale_float),
                    ]
                    .into_iter()
                    .enumerate()
                    {
                        let source = GeneratedSeries::new(count, page, sample);
                        let original = GeneratedSeries::new(count, page, sample);
                        let account = EngineAccounting::default().query();
                        let original_account = EngineAccounting::default().query();
                        let mut input = window(4);
                        input.start_timestamps = start_timestamps;
                        let expected = crate::functions::range::float::rate(
                            &original,
                            input,
                            kind,
                            &Control::default(),
                            &original_account,
                        )
                        .unwrap();
                        let output = evaluate(
                            &source,
                            input,
                            RateFunction::Extrapolated(kind),
                            Some(acquisition_window(4000)),
                            &Control::default(),
                            &account,
                        )
                        .unwrap();
                        match (expected.value, &output.value) {
                            (RateValue::Empty, None) => (),
                            (RateValue::Float(expected), Some(OwnedValue::Float(actual))) => {
                                assert_eq!(actual.to_bits(), expected.to_bits());
                            }
                            _ => panic!("complete float rate output"),
                        }
                        assert_eq!(
                            output
                                .annotations
                                .contains(&Some(AnnotationKind::StartTimeOverlap)),
                            expected.start_time_overlap
                        );
                        assert!(
                            output
                                .annotations
                                .iter()
                                .flatten()
                                .all(|note| { *note == AnnotationKind::StartTimeOverlap })
                        );
                        let live = (0..count)
                            .filter(|&i| !sample(i).as_ref().value.is_stale())
                            .count();
                        let no_reset = kind != RateKind::Delta
                            && !start_timestamps
                            && matches!(shape, 2 | 5 | 6);
                        assert_eq!(
                            account.snapshot().statistics.samples.samples_read,
                            if no_reset {
                                live as u64
                            } else {
                                original_account.snapshot().statistics.samples.samples_read
                            }
                        );
                        assert_eq!(account.current_samples(), u64::from(output.value.is_some()));
                        drop(output);
                        account.snapshot().assert_memory_released();
                        original_account.snapshot().assert_memory_released();
                        assert_eq!(source.counters.active.load(Ordering::Relaxed), 0);
                        assert_eq!(source.counters.peak.load(Ordering::Relaxed), 1);
                        let expected_walks = if kind != RateKind::Delta && live > 1 && !no_reset {
                            3
                        } else {
                            1
                        };
                        assert_eq!(
                            source.counters.opened.load(Ordering::Relaxed),
                            expected_walks,
                            "kind={kind:?}, count={count}, page={page}"
                        );
                        completed += 1;
                    }
                }
            }
        }
        assert_eq!(completed, 126);
    }

    fn mixed_acquisition(index: usize) -> Sample {
        if index == 0 {
            crate::testing::test_storage::counter(index)
        } else {
            native(index)
        }
    }
    fn stale_histogram_acquisition(index: usize) -> Sample {
        let mut value = mixed_acquisition(index);
        if let SampleValue::FloatHistogram(histogram) = &mut value.value {
            histogram.sum = f64::from_bits(crate::model::value::STALE_NAN_BITS);
        }
        value
    }

    #[derive(Clone, Copy, Debug, Eq, PartialEq)]
    enum AcquisitionOperation {
        Open(usize),
        Next(usize, usize),
        Seek(usize, i64),
        Close(usize),
    }
    struct AcquisitionSeries {
        source: GeneratedSeries,
        failure: Option<AcquisitionOperation>,
        cancel_at: Option<AcquisitionOperation>,
        cancellation: Cancellation,
        operations: RefCell<Vec<AcquisitionOperation>>,
    }
    impl AcquisitionSeries {
        fn observe(&self, operation: AcquisitionOperation) -> Result<(), StorageError> {
            self.operations.borrow_mut().push(operation);
            if self.cancel_at == Some(operation) {
                self.cancellation.cancel();
            }
            if self.failure == Some(operation) {
                return Err(StorageError::Provider(
                    b"rate acquisition failed".to_vec().into(),
                ));
            }
            Ok(())
        }
        fn assert_closed(&self, account: &QueryAccounting) {
            assert_eq!(self.source.counters.active.load(Ordering::Relaxed), 0);
            assert_eq!(
                self.source.counters.opened.load(Ordering::Relaxed),
                self.source.counters.closed.load(Ordering::Relaxed)
            );
            assert_eq!(account.current_samples(), 0);
            account.snapshot().assert_memory_released();
        }
    }
    struct AcquisitionCursor<'a> {
        inner: GeneratedCursor<'a>,
        owner: &'a AcquisitionSeries,
        ordinal: usize,
        next_calls: usize,
    }
    impl Series for AcquisitionSeries {
        type Owner = crate::storage::TrackResources;
        type Cursor<'a> = AcquisitionCursor<'a>;
        type Vector<'a> = crate::storage::PageVector<Self::Cursor<'a>>;
        fn label_count(&self) -> usize {
            0
        }
        fn label(&self, _: usize) -> LabelRef<'_> {
            panic!("unlabelled rate acquisition fixture")
        }
        fn resources(&self) -> ProviderResources {
            ProviderResources::default()
        }
        fn cursor(
            &self,
            bounds: TimeBounds,
            control: &Control,
        ) -> Result<Self::Cursor<'_>, StorageError> {
            let ordinal = self.source.counters.opened.load(Ordering::Relaxed) + 1;
            self.observe(AcquisitionOperation::Open(ordinal))?;
            Ok(AcquisitionCursor {
                inner: self.source.cursor(bounds, control)?,
                owner: self,
                ordinal,
                next_calls: 0,
            })
        }
        fn vector_cursor(
            &self,
            bounds: TimeBounds,
            control: &Control,
        ) -> Result<Self::Vector<'_>, StorageError> {
            crate::storage::legacy_vector_cursor(self, bounds, control)
        }
    }
    impl SampleCursor for AcquisitionCursor<'_> {
        type Owner = crate::storage::TrackResources;
        fn resources(&self) -> ProviderResources {
            self.inner.resources()
        }
        fn max_page_samples(&self) -> usize {
            self.inner.max_page_samples()
        }
        fn seek(&mut self, target: i64, control: &Control) -> Result<(), StorageError> {
            self.owner
                .observe(AcquisitionOperation::Seek(self.ordinal, target))?;
            self.inner.seek(target, control)
        }
        fn next(
            &mut self,
            control: &Control,
            resources: &mut ProviderResources,
        ) -> Result<Option<SamplePage<'_>>, StorageError> {
            let call = self.next_calls;
            self.next_calls += 1;
            self.owner
                .observe(AcquisitionOperation::Next(self.ordinal, call))?;
            self.inner.next(control, resources)
        }
    }
    impl Drop for AcquisitionCursor<'_> {
        fn drop(&mut self) {
            self.owner
                .observe(AcquisitionOperation::Close(self.ordinal))
                .unwrap();
        }
    }

    #[test]
    fn rate_acquisition_faults_and_histogram_fallback_keep_their_phases() {
        let mut failures = 0;
        for page in [1, 17, 1024] {
            for function in [
                RateFunction::Extrapolated(RateKind::Rate),
                RateFunction::Extrapolated(RateKind::Increase),
                RateFunction::Extrapolated(RateKind::Delta),
                RateFunction::Instant { counter: true },
                RateFunction::Instant { counter: false },
            ] {
                for (index, sample) in [
                    crate::testing::test_storage::counter as fn(usize) -> Sample,
                    stale_histogram_acquisition,
                    mixed_acquisition,
                    native,
                ]
                .into_iter()
                .enumerate()
                {
                    let control = Control::default();
                    let normal = AcquisitionSeries {
                        source: GeneratedSeries::new(2, page, sample),
                        failure: None,
                        cancel_at: None,
                        cancellation: control.cancellation.clone(),
                        operations: RefCell::new(Vec::new()),
                    };
                    let account = EngineAccounting::default().query();
                    let output = evaluate(
                        &normal,
                        window(2),
                        function,
                        Some(acquisition_window(2000)),
                        &control,
                        &account,
                    )
                    .unwrap();
                    assert_eq!(
                        matches!(output.value, Some(OwnedValue::Histogram(_))),
                        index == 3
                    );
                    // A stale histogram leaves only one float, below extrapolation's minimum.
                    assert_eq!(
                        output.value.is_none(),
                        matches!(index, 1..=2),
                        "kind={function:?}, input={index}, page={page}"
                    );
                    if index == 0 {
                        assert_eq!(normal.source.counters.opened.load(Ordering::Relaxed), 1);
                    } else {
                        assert!(
                            normal
                                .operations
                                .borrow()
                                .contains(&AcquisitionOperation::Open(2))
                        );
                    }
                    drop(output);
                    normal.assert_closed(&account);
                    let operations = normal.operations.into_inner();
                    for operation in operations
                        .into_iter()
                        .filter(|operation| !matches!(operation, AcquisitionOperation::Close(_)))
                    {
                        let control = Control::default();
                        let source = AcquisitionSeries {
                            source: GeneratedSeries::new(2, page, sample),
                            failure: Some(operation),
                            cancel_at: None,
                            cancellation: control.cancellation.clone(),
                            operations: RefCell::new(Vec::new()),
                        };
                        let account = EngineAccounting::default().query();
                        let result = evaluate(
                            &source,
                            window(2),
                            function,
                            Some(acquisition_window(2000)),
                            &control,
                            &account,
                        );
                        assert!(
                            matches!(&result, Err(StorageError::Provider(message))
                            if message.as_ref() == b"rate acquisition failed"),
                            "{operation:?}"
                        );
                        if matches!(
                            operation,
                            AcquisitionOperation::Open(1)
                                | AcquisitionOperation::Next(1, _)
                                | AcquisitionOperation::Seek(1, _)
                        ) {
                            assert_eq!(account.snapshot().statistics.samples.samples_read, 0);
                        }
                        drop(result);
                        source.assert_closed(&account);
                        failures += 1;
                    }
                }
            }
        }
        assert!(failures >= 200);
        println!("{{\"rate_acquisition_operation_failures\":{failures}}}");
    }

    #[test]
    fn rate_acquisition_terminal_cancellation_discards_credit_and_endpoints() {
        for function in [
            RateFunction::Extrapolated(RateKind::Rate),
            RateFunction::Instant { counter: true },
            RateFunction::Instant { counter: false },
        ] {
            for page in [1, 17, 1024] {
                for sample in [
                    crate::testing::test_storage::counter as fn(usize) -> Sample,
                    stale_histogram_acquisition,
                    native,
                ] {
                    for cancel_at in [
                        AcquisitionOperation::Open(1),
                        AcquisitionOperation::Next(1, 0),
                        AcquisitionOperation::Close(1),
                    ] {
                        let control = Control::default();
                        let source = AcquisitionSeries {
                            source: GeneratedSeries::new(2, page, sample),
                            failure: None,
                            cancel_at: Some(cancel_at),
                            cancellation: control.cancellation.clone(),
                            operations: RefCell::new(Vec::new()),
                        };
                        let account = EngineAccounting::default().query();
                        let result = evaluate(
                            &source,
                            window(2),
                            function,
                            Some(acquisition_window(2000)),
                            &control,
                            &account,
                        );
                        assert!(
                            matches!(result, Err(StorageError::Interrupted(_))),
                            "{cancel_at:?}"
                        );
                        assert_eq!(account.snapshot().statistics.samples.samples_read, 0);
                        assert!(account.snapshot().statistics.samples.peak_samples <= 2);
                        drop(result);
                        source.assert_closed(&account);
                    }
                }
            }
        }
    }

    fn malformed_unused_tail(index: usize) -> Sample {
        Sample {
            time_ms: if index == 1 { 500 } else { 1000 },
            ..crate::testing::test_storage::counter(index)
        }
    }

    #[test]
    fn rate_acquisition_retains_uncertified_paths_and_validates_unused_tails() {
        for function in [
            RateFunction::Extrapolated(RateKind::Delta),
            RateFunction::Instant { counter: true },
            RateFunction::Instant { counter: false },
        ] {
            for page in [1, 17, 1024] {
                for mode in 0..4 {
                    let source =
                        GeneratedSeries::new(2, page, crate::testing::test_storage::counter);
                    let mut matrix = acquisition_window(2000);
                    let mut input = RateInput::from(window(2));
                    match mode {
                        0 => matrix.statistics = true,
                        1 => matrix.buffer_ms = Some(2000),
                        2 => matrix.reduce_delta = false,
                        3 => input.window.start_ms = -1,
                        _ => unreachable!(),
                    }
                    assert!(!matrix.can_reuse_acquisition(input.bounds()));
                    let account = EngineAccounting::default().query();
                    let output = evaluate(
                        &source,
                        input,
                        function,
                        Some(matrix),
                        &Control::default(),
                        &account,
                    )
                    .unwrap();
                    assert!(matches!(output.value, Some(OwnedValue::Float(_))));
                    assert_eq!(source.counters.opened.load(Ordering::Relaxed), 2);
                    drop(output);
                    account.snapshot().assert_memory_released();
                }
                let source = GeneratedSeries::new(2, page, malformed_unused_tail);
                let matrix = MatrixWindow {
                    data_bounds: TimeBounds {
                        start_ms: 1,
                        end_ms: 2000,
                    },
                    ..acquisition_window(1000)
                };
                let account = EngineAccounting::default().query();
                let result = evaluate(
                    &source,
                    window(1),
                    function,
                    Some(matrix),
                    &Control::default(),
                    &account,
                );
                if page == 1 {
                    assert!(result.is_ok());
                    assert_eq!(account.snapshot().statistics.samples.samples_read, 1);
                } else {
                    assert!(matches!(result, Err(StorageError::Invalid(_))));
                    assert_eq!(account.snapshot().statistics.samples.samples_read, 0);
                }
                drop(result);
                assert_eq!(source.counters.active.load(Ordering::Relaxed), 0);
                account.snapshot().assert_memory_released();
            }
        }
    }

    #[test]
    fn uncertified_float_rate_windows_keep_chronological_reset_replay() {
        for page in [1, 17, 1024] {
            for kind in [RateKind::Rate, RateKind::Increase] {
                for mode in 0..4 {
                    let source =
                        GeneratedSeries::new(2, page, crate::testing::test_storage::counter);
                    let mut matrix = acquisition_window(2000);
                    let mut input = RateInput::from(window(2));
                    match mode {
                        0 => matrix.statistics = true,
                        1 => matrix.buffer_ms = Some(2000),
                        2 => matrix.reduce_delta = false,
                        3 => input.window.start_ms = -1,
                        _ => unreachable!(),
                    }
                    assert!(!matrix.can_reuse_acquisition(input.bounds()));
                    let account = EngineAccounting::default().query();
                    let output = evaluate(
                        &source,
                        input,
                        RateFunction::Extrapolated(kind),
                        Some(matrix),
                        &Control::default(),
                        &account,
                    )
                    .unwrap();
                    let Some(OwnedValue::Float(value)) = output.value else {
                        panic!("complete uncertified float rate");
                    };
                    assert_eq!(
                        value.to_bits(),
                        if kind == RateKind::Rate {
                            1.0_f64
                        } else {
                            2.0_f64
                        }
                        .to_bits()
                    );
                    assert!(output.annotations.iter().all(Option::is_none));
                    assert_eq!(source.counters.opened.load(Ordering::Relaxed), 4);
                    assert_eq!(account.snapshot().statistics.samples.samples_read, 4);
                    drop(output);
                    assert_eq!(source.counters.active.load(Ordering::Relaxed), 0);
                    account.snapshot().assert_memory_released();
                }
            }
        }
    }

    #[test]
    fn no_reset_rate_proof_validates_the_unused_page_tail_before_credit() {
        fn malformed_tail(index: usize) -> Sample {
            Sample {
                time_ms: [1000, 2000, 1500][index],
                ..crate::testing::test_storage::counter(index)
            }
        }
        for page in [1, 17, 1024] {
            for kind in [RateKind::Rate, RateKind::Increase] {
                let source = GeneratedSeries::new(3, page, malformed_tail);
                let matrix = MatrixWindow {
                    data_bounds: TimeBounds {
                        start_ms: 1,
                        end_ms: 3000,
                    },
                    ..acquisition_window(2000)
                };
                let account = EngineAccounting::default().query();
                let result = evaluate(
                    &source,
                    window(2),
                    RateFunction::Extrapolated(kind),
                    Some(matrix),
                    &Control::default(),
                    &account,
                );
                if page == 1 {
                    let output = result.as_ref().unwrap();
                    let Some(OwnedValue::Float(value)) = output.value else {
                        panic!("complete reached two-point rate");
                    };
                    assert_eq!(
                        value.to_bits(),
                        if kind == RateKind::Rate {
                            1.0_f64
                        } else {
                            2.0_f64
                        }
                        .to_bits()
                    );
                    assert!(output.annotations.iter().all(Option::is_none));
                    assert_eq!(account.snapshot().statistics.samples.samples_read, 2);
                    assert_eq!(source.counters.opened.load(Ordering::Relaxed), 1);
                } else {
                    assert!(matches!(result, Err(StorageError::Invalid(_))));
                    assert_eq!(account.snapshot().statistics.samples.samples_read, 0);
                }
                drop(result);
                assert_eq!(source.counters.active.load(Ordering::Relaxed), 0);
                account.snapshot().assert_memory_released();
            }
        }
    }

    #[test]
    fn rate_acquisition_keeps_long_histories_page_bounded() {
        for function in [
            RateFunction::Extrapolated(RateKind::Rate),
            RateFunction::Instant { counter: true },
            RateFunction::Instant { counter: false },
        ] {
            for page in [17, 1024] {
                let mut prior = None;
                for count in [2048, 100000] {
                    let source =
                        GeneratedSeries::new(count, page, crate::testing::test_storage::counter);
                    let account = EngineAccounting::default().query();
                    let input = window(count);
                    let output = evaluate(
                        &source,
                        input,
                        function,
                        Some(acquisition_window(input.end_ms)),
                        &Control::default(),
                        &account,
                    )
                    .unwrap();
                    let Some(OwnedValue::Float(value)) = output.value else {
                        panic!("complete long rate output")
                    };
                    assert_eq!(value.to_bits(), 1.0f64.to_bits());
                    assert_eq!(
                        account.snapshot().statistics.samples.samples_read,
                        count as u64
                    );
                    assert_eq!(source.counters.opened.load(Ordering::Relaxed), 1);
                    assert_eq!(source.counters.peak.load(Ordering::Relaxed), 1);
                    assert!(
                        source.counters.samples_returned.load(Ordering::Relaxed)
                            <= 2 * (count + page)
                    );
                    let peaks: Vec<_> = account
                        .snapshot()
                        .memory
                        .iter()
                        .map(|kind| kind.peak)
                        .collect();
                    if let Some(prior) = &prior {
                        assert_eq!(&peaks, prior);
                    }
                    prior = Some(peaks);
                    drop(output);
                    account.snapshot().assert_memory_released();
                }
            }
        }
    }

    fn generic_instant_reference<S: Series>(
        series: &S,
        input: RateInput,
        function: RateFunction,
        matrix: MatrixWindow,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<RateOutput, StorageError> {
        let mut step = Step::new(input, function);
        let progress = scan_matrix::<_, StorageError>(
            series,
            input.bounds(),
            Some(matrix),
            control,
            account,
            |sample| step.receive(sample, control, account),
        )?;
        let mut output = step
            .finish_pass(control, account)?
            .expect("instant finishes once");
        output.progress = progress;
        Ok(output)
    }

    fn assert_instant_outputs_equal(left: &RateOutput, right: &RateOutput) {
        match (&left.value, &right.value) {
            (None, None) => {}
            (Some(OwnedValue::Float(left)), Some(OwnedValue::Float(right))) => {
                assert_eq!(left.to_bits(), right.to_bits());
            }
            (Some(OwnedValue::Histogram(left)), Some(OwnedValue::Histogram(right))) => {
                let left = left.as_ref();
                let right = right.as_ref();
                assert_eq!(
                    (
                        left.reset_hint,
                        left.schema,
                        left.zero_threshold.to_bits(),
                        left.zero_count.to_bits(),
                        left.count.to_bits(),
                        left.sum.to_bits()
                    ),
                    (
                        right.reset_hint,
                        right.schema,
                        right.zero_threshold.to_bits(),
                        right.zero_count.to_bits(),
                        right.count.to_bits(),
                        right.sum.to_bits()
                    )
                );
                assert_eq!(left.positive_spans, right.positive_spans);
                assert_eq!(left.negative_spans, right.negative_spans);
                for (left, right) in [
                    (left.positive_buckets, right.positive_buckets),
                    (left.negative_buckets, right.negative_buckets),
                    (left.custom_values, right.custom_values),
                ] {
                    let bits = |values: Option<&[f64]>| {
                        values.map(|values| {
                            values
                                .iter()
                                .map(|value| value.to_bits())
                                .collect::<Vec<_>>()
                        })
                    };
                    assert_eq!(bits(left), bits(right));
                }
            }
            _ => panic!("complete instant output kinds differ"),
        }
        assert_eq!(left.annotations, right.annotations);
        assert_eq!(left.nonempty, right.nonempty);
        assert_eq!(left.progress, right.progress);
    }

    fn interior_native_acquisition(index: usize) -> Sample {
        if index == 0 {
            native(index)
        } else {
            crate::testing::test_storage::counter(index)
        }
    }
    fn interior_stale_native_acquisition(index: usize) -> Sample {
        let mut sample = interior_native_acquisition(index);
        if let SampleValue::FloatHistogram(histogram) = &mut sample.value {
            histogram.sum = f64::from_bits(crate::model::value::STALE_NAN_BITS);
        }
        sample
    }
    fn all_stale_native_acquisition(index: usize) -> Sample {
        let mut sample = native(index);
        let SampleValue::FloatHistogram(histogram) = &mut sample.value else {
            unreachable!()
        };
        histogram.sum = f64::from_bits(crate::model::value::STALE_NAN_BITS);
        sample
    }

    #[test]
    fn instant_mixed_probe_stops_unused_float_ownership_after_histogram_delivery() {
        type Shape = (&'static str, usize, fn(usize) -> Sample);
        let shapes: [Shape; 4] = [
            ("first", 0, interior_native_acquisition),
            ("middle", 8, |index| {
                if index == 8 {
                    native(index)
                } else {
                    crate::testing::test_storage::counter(index)
                }
            }),
            ("last", 15, |index| {
                if index == 15 {
                    native(index)
                } else {
                    crate::testing::test_storage::counter(index)
                }
            }),
            ("stale", 15, interior_stale_native_acquisition),
        ];
        let mut guards = Vec::new();
        for page in [1, 17, 1024] {
            for counter in [false, true] {
                for start_timestamps in [false, true] {
                    for (name, provisional, sample) in shapes {
                        let source = GeneratedSeries::new(16, page, sample);
                        let reference = GeneratedSeries::new(16, page, sample);
                        let account = EngineAccounting::default().query();
                        let reference_account = EngineAccounting::default().query();
                        let control = Control::default();
                        let mut input = window(16);
                        input.start_timestamps = start_timestamps;
                        let matrix = acquisition_window(input.end_ms);
                        let function = RateFunction::Instant { counter };
                        let (expected, old_owners) =
                            crate::testing::test_storage::observe_sample_owners(
                                &reference_account,
                                &control,
                                false,
                                || {
                                    generic_instant_reference(
                                        &reference,
                                        input.into(),
                                        function,
                                        matrix,
                                        &control,
                                        &reference_account,
                                    )
                                },
                            );
                        let (output, owners) = crate::testing::test_storage::observe_sample_owners(
                            &account,
                            &control,
                            false,
                            || evaluate(&source, input, function, Some(matrix), &control, &account),
                        );
                        let expected = expected.unwrap();
                        let output = output.unwrap();
                        assert_instant_outputs_equal(&output, &expected);
                        assert_eq!(
                            account.snapshot().statistics.samples.samples_read,
                            reference_account.snapshot().statistics.samples.samples_read
                        );
                        assert_eq!(source.counters.opened.load(Ordering::Relaxed), 2);
                        assert_eq!(source.counters.active.load(Ordering::Relaxed), 0);
                        assert_eq!(source.counters.peak.load(Ordering::Relaxed), 1);
                        guards.push((name, provisional, owners, old_owners));
                        drop((output, expected));
                        account.snapshot().assert_memory_released();
                        reference_account.snapshot().assert_memory_released();
                    }
                }
            }
        }
        assert_eq!(guards.len(), 48);
        println!("mixed instant probe: 48 complete output/progress/read/release comparisons");
        for (name, provisional, owners, reference) in guards {
            assert_eq!(
                owners.released,
                reference.released + provisional as u64,
                "discarded provisional Float replacements: {name}"
            );
            assert_eq!(
                owners.created,
                reference.created + provisional.min(2) as u64
            );
        }
    }

    #[test]
    fn instant_mixed_probe_preserves_late_failure_and_cancellation() {
        let mut failures = 0;
        let mut cancellations = 0;
        for page in [1, 17, 1024] {
            for counter in [false, true] {
                let control = Control::default();
                let source = AcquisitionSeries {
                    source: GeneratedSeries::new(16, page, interior_native_acquisition),
                    failure: None,
                    cancel_at: None,
                    cancellation: control.cancellation.clone(),
                    operations: RefCell::new(Vec::new()),
                };
                let account = EngineAccounting::default().query();
                let output = evaluate(
                    &source,
                    window(16),
                    RateFunction::Instant { counter },
                    Some(acquisition_window(16000)),
                    &control,
                    &account,
                )
                .unwrap();
                drop(output);
                source.assert_closed(&account);
                let operations = source.operations.into_inner();
                if page == 1 {
                    assert!(operations.contains(&AcquisitionOperation::Next(1, 12)));
                    assert!(operations.contains(&AcquisitionOperation::Next(2, 12)));
                }
                for operation in operations
                    .into_iter()
                    .filter(|operation| !matches!(operation, AcquisitionOperation::Close(_)))
                {
                    for cancel in [false, true] {
                        let control = Control::default();
                        let source = AcquisitionSeries {
                            source: GeneratedSeries::new(16, page, interior_native_acquisition),
                            failure: (!cancel).then_some(operation),
                            cancel_at: cancel.then_some(operation),
                            cancellation: control.cancellation.clone(),
                            operations: RefCell::new(Vec::new()),
                        };
                        let account = EngineAccounting::default().query();
                        let result = evaluate(
                            &source,
                            window(16),
                            RateFunction::Instant { counter },
                            Some(acquisition_window(16000)),
                            &control,
                            &account,
                        );
                        if cancel {
                            assert!(matches!(result, Err(StorageError::Interrupted(_))));
                            cancellations += 1;
                        } else {
                            assert!(matches!(&result, Err(StorageError::Provider(message))
                                if message.as_ref() == b"rate acquisition failed"));
                            failures += 1;
                        }
                        if matches!(
                            operation,
                            AcquisitionOperation::Open(1)
                                | AcquisitionOperation::Next(1, _)
                                | AcquisitionOperation::Seek(1, _)
                        ) {
                            assert_eq!(account.snapshot().statistics.samples.samples_read, 0);
                        }
                        drop(result);
                        source.assert_closed(&account);
                    }
                }
            }
        }
        assert!(failures >= 72);
        assert_eq!(failures, cancellations);
        println!(
            "mixed instant probe: {failures} provider failures and {cancellations} cancellations"
        );

        let control = Control::default();
        let source = AcquisitionSeries {
            source: GeneratedSeries::new(16, 1, |index| {
                if index == 8 {
                    native(index)
                } else {
                    crate::testing::test_storage::counter(index)
                }
            }),
            failure: Some(AcquisitionOperation::Next(1, 12)),
            cancel_at: None,
            cancellation: control.cancellation.clone(),
            operations: RefCell::new(Vec::new()),
        };
        let account = EngineAccounting::default().query();
        let mut step = InstantStep {
            counter: true,
            start_timestamps: false,
            floats: [None, None],
            histograms: [None, None],
        };
        let result = step.scan(
            &source,
            RateInput::from(window(16)).bounds(),
            Some(acquisition_window(16000)),
            &control,
            &account,
        );
        assert!(matches!(&result, Err(StorageError::Provider(message))
            if message.as_ref() == b"rate acquisition failed"));
        assert_eq!(
            step.floats
                .each_ref()
                .map(|point| point.as_ref().map(|held| held.point.time)),
            [Some(7000), Some(8000)]
        );
        assert!(step.histograms.iter().all(Option::is_none));
        assert_eq!(account.current_samples(), 2);
        assert_eq!(account.snapshot().statistics.samples.samples_read, 0);
        drop((result, step));
        source.assert_closed(&account);
    }

    #[test]
    fn instant_acquisition_native_and_uncertified_windows_keep_complete_behavior() {
        let mut completed = 0;
        for page in [1, 17, 1024] {
            for counter in [false, true] {
                for start_timestamps in [false, true] {
                    for (shape, sample) in [
                        crate::testing::test_storage::counter as fn(usize) -> Sample,
                        native,
                        mixed_acquisition,
                        stale_histogram_acquisition,
                        interior_native_acquisition,
                        interior_stale_native_acquisition,
                        all_stale_native_acquisition,
                    ]
                    .into_iter()
                    .enumerate()
                    {
                        for mode in 0..5 {
                            let source = GeneratedSeries::new(4, page, sample);
                            let original = GeneratedSeries::new(4, page, sample);
                            let account = EngineAccounting::default().query();
                            let original_account = EngineAccounting::default().query();
                            let control = Control::default();
                            let mut input = RateInput::from(window(4));
                            input.window.start_timestamps = start_timestamps;
                            let mut matrix = acquisition_window(4000);
                            match mode {
                                0 => {}
                                1 => matrix.statistics = true,
                                2 => matrix.buffer_ms = Some(2000),
                                3 => matrix.reduce_delta = false,
                                4 => input.window.start_ms = -1,
                                _ => unreachable!(),
                            }
                            assert_eq!(matrix.can_reuse_acquisition(input.bounds()), mode == 0);
                            let function = RateFunction::Instant { counter };
                            let expected = generic_instant_reference(
                                &original,
                                input,
                                function,
                                matrix,
                                &control,
                                &original_account,
                            )
                            .unwrap();
                            let output = evaluate(
                                &source,
                                input,
                                function,
                                Some(matrix),
                                &control,
                                &account,
                            )
                            .unwrap();
                            assert_instant_outputs_equal(&output, &expected);
                            let before = original_account.snapshot();
                            let current = account.snapshot();
                            assert_eq!(
                                current.statistics.samples.total_queryable_samples,
                                before.statistics.samples.total_queryable_samples
                            );
                            assert_eq!(
                                current.statistics.samples.samples_read,
                                before.statistics.samples.samples_read
                            );
                            assert!(
                                current.statistics.samples.peak_samples
                                    <= before.statistics.samples.peak_samples
                            );
                            for (left, right) in before.memory.iter().zip(&current.memory) {
                                assert!(
                                    right.peak <= left.peak,
                                    "shape={shape}, mode={mode}, page={page}"
                                );
                            }
                            let expected_walks = original.counters.opened.load(Ordering::Relaxed);
                            assert_eq!(
                                source.counters.opened.load(Ordering::Relaxed),
                                if shape == 0 && mode == 0 {
                                    1
                                } else {
                                    expected_walks
                                }
                            );
                            assert_eq!(source.counters.peak.load(Ordering::Relaxed), 1);
                            assert_eq!(source.counters.active.load(Ordering::Relaxed), 0);
                            drop(output);
                            drop(expected);
                            account.snapshot().assert_memory_released();
                            original_account.snapshot().assert_memory_released();
                            assert_eq!(original.counters.active.load(Ordering::Relaxed), 0);
                            completed += 1;
                        }
                    }
                }
            }
        }
        assert_eq!(completed, 420);
        println!(
            "instant complete420-native-uncertified-results-progress-statistics-memory-release"
        );
    }

    #[test]
    fn completed_instant_float_acquisition_preserves_results_before_walk_guard() {
        type ExtraCase = (&'static str, usize, fn(usize) -> Sample);
        let extra: [ExtraCase; 3] = [
            ("empty", 0, crate::testing::test_storage::counter),
            ("singleton", 1, crate::testing::test_storage::counter),
            ("nan-tail", 4, |index| Sample {
                value: SampleValue::Float(if index == 3 {
                    f64::from_bits(0x7ff8_0000_0000_0042)
                } else {
                    index as f64
                }),
                ..crate::testing::test_storage::counter(index)
            }),
        ];
        let mut guarded = Vec::new();
        let mut completed = 0;
        for page in [1, 17, 1024] {
            for counter in [false, true] {
                for start_timestamps in [false, true] {
                    let shapes = acquisition_float_cases()
                        .map(|(name, sample, _)| (name, 4, sample))
                        .into_iter()
                        .chain(extra);
                    for (name, count, sample) in shapes {
                        let source = GeneratedSeries::new(count, page, sample);
                        let original = GeneratedSeries::new(count, page, sample);
                        let account = EngineAccounting::default().query();
                        let original_account = EngineAccounting::default().query();
                        let control = Control::default();
                        let mut input = window(count.max(1));
                        input.start_timestamps = start_timestamps;
                        let matrix = acquisition_window(input.end_ms);
                        let function = RateFunction::Instant { counter };
                        let expected = generic_instant_reference(
                            &original,
                            input.into(),
                            function,
                            matrix,
                            &control,
                            &original_account,
                        )
                        .unwrap();
                        let output =
                            evaluate(&source, input, function, Some(matrix), &control, &account)
                                .unwrap();
                        let bits = |value: &RateOutput| match value.value.as_ref() {
                            None => None,
                            Some(OwnedValue::Float(value)) => Some(value.to_bits()),
                            Some(_) => panic!("float-only instant fixture"),
                        };
                        assert_eq!(bits(&output), bits(&expected), "{name}, counter={counter}");
                        assert_eq!(output.annotations, expected.annotations);
                        assert_eq!(output.nonempty, count != 0);
                        assert_eq!(output.nonempty, expected.nonempty);
                        assert_eq!(output.progress, expected.progress);
                        let live = (0..count)
                            .filter(|&index| !sample(index).as_ref().value.is_stale())
                            .count() as u64;
                        assert_eq!(output.progress.unwrap().sample_units, live);
                        assert_eq!(account.snapshot().statistics.samples.samples_read, live);
                        assert_eq!(
                            account.snapshot().statistics.samples,
                            original_account.snapshot().statistics.samples
                        );
                        assert_eq!(account.current_samples(), u64::from(output.value.is_some()));
                        assert_eq!(source.counters.active.load(Ordering::Relaxed), 0);
                        assert_eq!(source.counters.peak.load(Ordering::Relaxed), 1);
                        let walks = source.counters.opened.load(Ordering::Relaxed);
                        if count != 0 {
                            guarded.push((name, page, counter, start_timestamps, walks, live));
                        } else {
                            assert_eq!(walks, 1);
                        }
                        drop(output);
                        drop(expected);
                        account.snapshot().assert_memory_released();
                        original_account.snapshot().assert_memory_released();
                        assert_eq!(original.counters.active.load(Ordering::Relaxed), 0);
                        assert_eq!(
                            original.counters.opened.load(Ordering::Relaxed),
                            if count == 0 { 1 } else { 2 }
                        );
                        completed += 1;
                    }
                }
            }
        }
        assert_eq!(completed, 192);
        assert_eq!(guarded.len(), 180);
        println!(
            "instant complete192-values-annotations-progress-statistics-leases-release guarded180 instant_step_bytes={} rate_step_bytes={}",
            std::mem::size_of::<InstantStep>(),
            std::mem::size_of::<Step>()
        );
        for &(name, page, counter, start, walks, reads) in &guarded {
            println!(
                "instant acquisition name={name} page={page} counter={counter} start={start} walks={walks} reads={reads}"
            );
        }
        for (name, page, counter, start, walks, _) in guarded {
            assert_eq!(
                walks, 1,
                "completed instant acquisition replayed: {name}, page={page}, counter={counter}, start={start}"
            );
        }
    }

    #[test]
    fn instant_float_owners_preserve_complete_results_before_acquisition_guard() {
        let mut guarded = Vec::new();
        let mut completed = 0;
        for page in [1, 17, 1024] {
            for counter in [false, true] {
                for start_timestamps in [false, true] {
                    for matrix in [false, true] {
                        for count in [0, 1, 2, 4, 4096] {
                            let account = EngineAccounting::default().query();
                            let control = Control::default();
                            let source = GeneratedSeries::new(
                                count,
                                page,
                                crate::testing::test_storage::counter,
                            );
                            let mut input = window(count.max(1));
                            input.start_timestamps = start_timestamps;
                            let (result, owners) =
                                crate::testing::test_storage::observe_sample_owners(
                                    &account,
                                    &control,
                                    false,
                                    || {
                                        evaluate(
                                            &source,
                                            input,
                                            RateFunction::Instant { counter },
                                            matrix.then(|| acquisition_window(input.end_ms)),
                                            &control,
                                            &account,
                                        )
                                    },
                                );
                            let output = result.unwrap();
                            let value = output.value.as_ref().map(|value| {
                                let OwnedValue::Float(value) = value else {
                                    panic!("Float-only owner fixture")
                                };
                                value.to_bits()
                            });
                            assert_eq!(value, (count >= 2).then_some(1.0f64.to_bits()));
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
                                count.min(2) as u64 + u64::from(count >= 2)
                            );
                            assert_eq!(account.current_samples(), u64::from(count >= 2));
                            assert_eq!(owners.released, count as u64);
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
                                "instant owner outcome page={page} counter={counter} start={start_timestamps} matrix={matrix} count={count} observations={observed:?}"
                            );
                            guarded.push((
                                count,
                                page,
                                counter,
                                start_timestamps,
                                matrix,
                                owners.created,
                            ));
                            completed += 1;
                        }
                    }
                }
            }
        }
        assert_eq!(completed, 120);
        println!("instant owners complete120-values-annotations-progress-observations-release");
        for (count, page, counter, start, matrix, created) in guarded {
            assert_eq!(
                created,
                count.min(2) as u64 + u64::from(count >= 2),
                "repeated endpoint ownership: count={count} page={page} counter={counter} start={start} matrix={matrix}"
            );
        }
    }

    #[test]
    fn streaming_instant_floats_charge_occupied_slots_until_expiry() {
        for counter in [false, true] {
            let account = EngineAccounting::default().query();
            let control = Control::default();
            let row = crate::eval::streaming::Row::new(&control, &account);
            let mut step = InstantStep::new(counter, false);
            let (_, owners) = crate::testing::test_storage::observe_sample_owners(
                &account,
                &control,
                false,
                || {
                    for index in 0..4096 {
                        step.receive_with(
                            &crate::testing::test_storage::counter(index).as_ref(),
                            HistogramWork::streaming(&row),
                        )
                        .unwrap();
                    }
                },
            );
            // Each input charges one unit of work, but only two floats can be live.
            assert_eq!(row.work.get(), 4096);
            assert_eq!((owners.created, owners.released), (2, 0));
            assert_eq!(account.current_samples(), 2);
            step.expire(4_095_000);
            assert_eq!(account.current_samples(), 1);
            step.expire(4_096_000);
            assert_eq!(account.current_samples(), 0);
        }
    }

    #[test]
    fn streaming_instant_pair_rotates_starts_and_expires_the_right_owner() {
        let control = Control::default();
        let point = |time_ms, start_time_ms, value| SampleRef {
            time_ms,
            start_time_ms,
            value: SampleValueRef::Float(value),
        };
        for (counter, starts, expected) in
            [(true, true, 5.0), (true, false, 1.0), (false, true, 2.0)]
        {
            let account = EngineAccounting::default().query();
            let row = crate::eval::streaming::Row::new(&control, &account);
            let mut step = InstantStep::new(counter, starts);
            for sample in [
                point(1000, 0, 100.0),
                point(4000, 3100, 8.0),
                point(5000, 0, f64::from_bits(crate::model::value::STALE_NAN_BITS)),
                point(6000, 4000, 10.0),
            ] {
                step.receive_with(&sample, HistogramWork::streaming(&row))
                    .unwrap();
            }
            assert_eq!(row.work.get(), 3);
            // The live pair spans 2 s. A new counter starts at the preceding
            // sample time, so irate is 10/2 with starts and (10-8)/2 without.
            // A gauge always gives the unscaled difference, 10-8.
            let output = step.finish_window(0, &control, &account).unwrap();
            assert!(matches!(output.value, Some(OwnedValue::Float(value)) if value == expected));
            drop(output);
            step.expire(4000);
            assert_eq!(account.current_samples(), 1);
            step.expire(6000);
            assert_eq!(account.current_samples(), 0);
        }

        // The middle lease must expire with its point even if the oldest
        // lease belongs to the query that supplies the third value.
        let engine = EngineAccounting::default();
        let a = engine.query();
        let b = engine.query();
        let mut step = InstantStep::new(true, false);
        for (time, account) in [(1000, &a), (4000, &b), (6000, &a)] {
            let row = crate::eval::streaming::Row::new(&control, account);
            step.receive_with(&point(time, 0, 1.0), HistogramWork::streaming(&row))
                .unwrap();
        }
        assert_eq!((a.current_samples(), b.current_samples()), (1, 1));
        step.expire(4000);
        assert_eq!((a.current_samples(), b.current_samples()), (1, 0));
        drop(step);
        assert_eq!(a.current_samples(), 0);
    }

    #[test]
    fn instant_float_owner_expiry_precedes_checked_copy_failure() {
        for counter in [false, true] {
            let account = EngineAccounting::default().query();
            let control = Control::default();
            let mut step = Step::new(window(3).into(), RateFunction::Instant { counter });
            for index in 0..2 {
                step.receive(
                    crate::testing::test_storage::counter(index).as_ref(),
                    &control,
                    &account,
                )
                .unwrap();
            }
            assert_eq!(account.current_samples(), 2);
            let (result, owners) = crate::testing::test_storage::observe_sample_owners(
                &account,
                &control,
                true,
                || {
                    step.receive(
                        crate::testing::test_storage::counter(2).as_ref(),
                        &control,
                        &account,
                    )
                },
            );
            assert!(matches!(result, Err(StorageError::Interrupted(_))));
            assert_eq!(owners.created, 0);
            assert_eq!(owners.released, 1);
            assert_eq!(account.current_samples(), 1);
            let Step::Instant(ref tail) = step else {
                unreachable!()
            };
            assert_eq!(tail.floats[0].as_ref().unwrap().point.time, 2000);
            assert!(matches!(
                tail.floats[0].as_ref().unwrap().point.value,
                OwnedValue::Float(2.0)
            ));
            assert!(tail.floats[1].is_none());
            assert!(tail.histograms.iter().all(Option::is_none));
            drop(step);
            assert_eq!(account.current_samples(), 0);
            account.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn instant_float_endpoint_owners_follow_query_state_across_cloned_handles() {
        for counter in [false, true] {
            let engine = EngineAccounting::default();
            let a = engine.query();
            let alias_a = a.clone();
            let b = engine.query();
            let alias_b = b.clone();
            let control = Control::default();
            let mut step = Step::new(window(5).into(), RateFunction::Instant { counter });
            for (index, account, expected) in [
                (0, &a, (1, 0)),
                (1, &alias_a, (2, 0)),
                (2, &b, (1, 1)),
                (3, &alias_b, (0, 2)),
                (4, &b, (0, 2)),
            ] {
                step.receive(
                    crate::testing::test_storage::counter(index).as_ref(),
                    &control,
                    account,
                )
                .unwrap();
                assert_eq!((a.current_samples(), b.current_samples()), expected);
            }
            let output = step.finish_pass(&control, &b).unwrap().unwrap();
            assert!(matches!(output.value, Some(OwnedValue::Float(1.0))));
            assert!(output.annotations.iter().all(Option::is_none));
            assert_eq!((a.current_samples(), b.current_samples()), (0, 1));
            assert_eq!(b.snapshot().statistics.samples.peak_samples, 3);
            drop((output, step));
            assert_eq!((a.current_samples(), b.current_samples()), (0, 0));
            a.snapshot().assert_memory_released();
            b.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn instant_float_rate_counts_the_output_while_both_endpoints_are_borrowed() {
        for page in [1, 17, 1024] {
            for counter in [false, true] {
                let account = EngineAccounting::default().query();
                let source = GeneratedSeries::new(3, page, crate::testing::test_storage::counter);
                let output = evaluate(
                    &source,
                    window(3),
                    RateFunction::Instant { counter },
                    None,
                    &Control::default(),
                    &account,
                )
                .unwrap();
                assert!(matches!(output.value, Some(OwnedValue::Float(_))));
                assert_eq!(account.snapshot().statistics.samples.peak_samples, 3);
                assert_eq!(account.current_samples(), 1);
                drop(output);
                assert_eq!(account.current_samples(), 0);
                assert_eq!(source.counters.active.load(Ordering::Relaxed), 0);
            }
        }
    }

    #[test]
    fn streamed_native_endpoints_and_replay_ordinals_preserve_u32_rollover() {
        let account = EngineAccounting::default().query();
        let control = Control::default();
        let prefix = u64::from(u32::MAX);
        let window = RateWindow {
            start_ms: 0,
            end_ms: (prefix + 2) as i64,
            range_ns: (prefix + 2) as i64 * 1_000_000,
            start_timestamps: false,
        };
        let mut step = NativeStep::new(window.into(), RateKind::Increase);
        let histogram = FloatHistogram {
            count: 1.0,
            sum: 1.0,
            zero_count: 1.0,
            reset_hint: NOT_RESET,
            ..FloatHistogram::default()
        };
        let mut sample = SampleRef {
            time_ms: 1,
            start_time_ms: 0,
            value: SampleValueRef::FloatHistogram(histogram.as_ref()),
        };
        for time in [1, 2, prefix as i64] {
            sample.time_ms = time;
            step.receive(sample, &control, &account).unwrap();
        }
        step.count = prefix;
        sample.time_ms = (prefix + 1) as i64;
        step.receive(sample, &control, &account).unwrap();
        assert_eq!(step.count, prefix + 1);
        assert_eq!(step.first.as_ref().unwrap().time, 1);
        assert_eq!(step.second.as_ref().unwrap().time, 2);
        assert_eq!(step.last().time, (prefix + 1) as i64);

        step.phase = NativePass::Schemas;
        step.index = prefix;
        step.receive(sample, &control, &account).unwrap();
        assert_eq!(step.index, prefix + 1);
        step.receive(sample, &control, &account).unwrap();
        assert_eq!(step.index, prefix + 2);
        drop(step);
        account.snapshot().assert_memory_released();
    }

    #[test]
    fn instant_typed_tails_preserve_source_equal_time_insertion() {
        for counter in [false, true] {
            let engine = EngineAccounting::default();
            let account = engine.query();
            let control = Control::default();
            let mut step = Step::new(window(2).into(), RateFunction::Instant { counter });
            for (time_ms, value) in [(0, 0.0), (10, 10.0)] {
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
            for time_ms in [10, 20] {
                let mut sample = native(0);
                sample.time_ms = time_ms;
                step.receive(sample.as_ref(), &control, &account).unwrap();
            }
            let result = step.finish_pass(&control, &account).unwrap().unwrap();
            assert!(result.value.is_none());
            assert_eq!(
                result.annotations[0],
                Some(AnnotationKind::MixedFloatsHistograms)
            );
            assert!(result.annotations[1..].iter().all(Option::is_none));
            drop((result, step));
            account.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn instant_equal_selected_times_finish_before_histogram_warnings() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let control = Control::default();
        let mut step = Step::new(window(2).into(), RateFunction::Instant { counter: true });
        for value in [0.0, 10.0] {
            step.receive(
                SampleRef {
                    time_ms: value as i64,
                    start_time_ms: 0,
                    value: SampleValueRef::Float(value),
                },
                &control,
                &account,
            )
            .unwrap();
        }
        let mut sample = native(0);
        sample.time_ms = 10;
        step.receive(sample.as_ref(), &control, &account).unwrap();
        let result = step.finish_pass(&control, &account).unwrap().unwrap();
        assert!(result.value.is_none());
        assert!(result.annotations.iter().all(Option::is_none));
        drop((result, step));
        account.snapshot().assert_memory_released();
    }

    #[test]
    fn native_rate_history_length_keeps_constant_workspace_and_one_cursor() {
        for page in [1, 17, 1024] {
            for function in [
                RateFunction::Extrapolated(RateKind::Rate),
                RateFunction::Extrapolated(RateKind::Increase),
                RateFunction::Extrapolated(RateKind::Delta),
                RateFunction::Instant { counter: true },
                RateFunction::Instant { counter: false },
            ] {
                let mut previous_peak = None;
                for count in [2048, 100_000] {
                    let source = GeneratedSeries::new(count, page, native);
                    let engine = EngineAccounting::default();
                    let account = engine.query();
                    let result = evaluate(
                        &source,
                        window(count),
                        function,
                        None,
                        &Control::default(),
                        &account,
                    )
                    .unwrap();
                    let Some(OwnedValue::Histogram(value)) = &result.value else {
                        panic!("native result required");
                    };
                    let interval = (count - 1) as f64;
                    let (increment, factor) = match function {
                        RateFunction::Extrapolated(kind) => {
                            let to_zero = interval * (3.0 / (3.0 * interval));
                            let to_start = if kind != RateKind::Delta && to_zero < 1.0 {
                                to_zero
                            } else {
                                1.0
                            };
                            let mut factor = (interval + to_start) / interval;
                            if kind == RateKind::Rate {
                                factor /= count as f64;
                            }
                            (interval, factor)
                        }
                        RateFunction::Instant { .. } => (1.0, 1.0),
                    };
                    assert_eq!(
                        value.as_ref().count.to_bits(),
                        (3.0 * increment * factor).to_bits()
                    );
                    assert_eq!(
                        value.as_ref().sum.to_bits(),
                        (5.0 * increment * factor).to_bits()
                    );
                    assert_eq!(
                        value.as_ref().positive_buckets.unwrap(),
                        &[increment * factor, 2.0 * increment * factor]
                    );
                    assert_eq!(value.as_ref().reset_hint, GAUGE);
                    let snapshot = account.snapshot();
                    assert!(snapshot.work > snapshot.samples_fetched);
                    assert_eq!(source.counters.peak.load(Ordering::Relaxed), 1);
                    assert_eq!(source.counters.active.load(Ordering::Relaxed), 0);
                    assert_eq!(
                        source.counters.opened.load(Ordering::Relaxed),
                        source.counters.closed.load(Ordering::Relaxed)
                    );
                    let peak = snapshot.memory[MemoryKind::Workspace as usize].peak;
                    if let Some(previous_peak) = previous_peak {
                        assert_eq!(peak, previous_peak);
                    }
                    previous_peak = Some(peak);
                    assert_eq!(
                        snapshot.memory[MemoryKind::BorrowedView as usize].current,
                        0
                    );
                    assert_eq!(
                        snapshot.memory[MemoryKind::ProviderHeld as usize].current,
                        0
                    );
                    assert!(snapshot.memory[MemoryKind::Workspace as usize].current > 0);
                    drop(account);
                    drop(result);
                    engine.snapshot().assert_memory_released();
                }
            }
        }
    }

    #[test]
    fn native_singleton_start_timestamp_retains_hint_and_uncompacted_buckets() {
        fn sample(_: usize) -> Sample {
            Sample {
                time_ms: 5000,
                start_time_ms: 3000,
                value: SampleValue::FloatHistogram(FloatHistogram {
                    reset_hint: NOT_RESET,
                    count: 7.0,
                    sum: 14.0,
                    positive_spans: Some(
                        vec![Span {
                            offset: 0,
                            length: 3,
                        }]
                        .into(),
                    ),
                    positive_buckets: Some(vec![3.0, 0.0, 4.0].into()),
                    ..FloatHistogram::default()
                }),
            }
        }
        for page in [1, 17, 1024] {
            let source = GeneratedSeries::new(1, page, sample);
            let account = EngineAccounting::default().query();
            let mut window = window(10);
            let function = RateFunction::Extrapolated(RateKind::Rate);
            assert!(
                evaluate(
                    &source,
                    window,
                    function,
                    None,
                    &Control::default(),
                    &account
                )
                .unwrap()
                .value
                .is_none()
            );
            window.start_timestamps = true;
            let result = evaluate(
                &source,
                window,
                function,
                None,
                &Control::default(),
                &account,
            )
            .unwrap();
            assert!(result.annotations.iter().all(Option::is_none));
            let Some(OwnedValue::Histogram(value)) = result.value else {
                panic!("native singleton");
            };
            assert_eq!(value.as_ref().reset_hint, NOT_RESET);
            assert_eq!(value.as_ref().positive_spans.unwrap()[0].length, 3);
            assert_eq!(
                value.as_ref().positive_buckets.unwrap(),
                &[3.0 * 0.1, 0.0, 4.0 * 0.1]
            );
            assert_eq!(value.as_ref().count.to_bits(), (7.0f64 * 0.1).to_bits());
            drop(value);
            account.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn native_rate_failure_and_cancellation_release_every_owner() {
        for function in [
            RateFunction::Extrapolated(RateKind::Rate),
            RateFunction::Instant { counter: true },
        ] {
            let mut source = GeneratedSeries::new(100, 2, native);
            source.fail_page = Some(1);
            let account = EngineAccounting::default().query();
            let matrix = Some(MatrixWindow {
                first_end_ms: window(100).end_ms,
                end_ms: window(100).end_ms,
                statistics: true,
                reduce_delta: true,
                resume: None,
                range_ms: window(100).end_ms,
                buffer_ms: None,
                step_ms: 1,
                data_bounds: TimeBounds {
                    start_ms: 0,
                    end_ms: window(100).end_ms,
                },
            });
            assert!(matches!(
                evaluate(
                    &source,
                    window(100),
                    function,
                    matrix,
                    &Control::default(),
                    &account
                ),
                Err(StorageError::Provider(_))
            ));
            assert_eq!(source.counters.active.load(Ordering::Relaxed), 0);
            account.snapshot().assert_memory_released();
            let control = Control::default();
            control.cancellation.cancel();
            assert!(matches!(
                evaluate(&source, window(100), function, None, &control, &account),
                Err(StorageError::Interrupted(_))
            ));
            assert_eq!(
                source.counters.opened.load(Ordering::Relaxed),
                source.counters.closed.load(Ordering::Relaxed)
            );
            account.snapshot().assert_memory_released();
        }
    }
}
