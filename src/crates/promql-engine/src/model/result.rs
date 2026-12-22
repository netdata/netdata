// SPDX-License-Identifier: GPL-3.0-or-later
//! Borrowed provisional output and an independently owned convenience collector.
use crate::{
    base::accounting::{QueryAccounting, QueryObservations},
    base::statistics::OwnedSamples,
    frontend::ast::ValueType,
    histogram::FloatHistogram,
    histogram::work::HistogramWork,
    model::annotations::Annotations,
    model::value::{SampleRef, SampleValueRef},
    storage::{Control, Interrupted, LabelRef, LabelsRef},
};

#[derive(Debug)]
pub struct OwnedLabel {
    pub name: Vec<u8>,
    pub value: Vec<u8>,
}

pub(crate) trait LabelSet {
    fn label_count(&self) -> usize;
    fn label_at(&self, index: usize) -> LabelRef<'_>;
    fn keeps_label(&self, _name: &[u8]) -> bool {
        true
    }
}

impl LabelSet for OwnedLabels {
    fn label_count(&self) -> usize {
        self.0.len()
    }
    fn label_at(&self, index: usize) -> LabelRef<'_> {
        let label = &self.0[index];
        LabelRef {
            name: &label.name,
            value: &label.value,
        }
    }
}

impl LabelSet for [LabelRef<'_>] {
    fn label_count(&self) -> usize {
        self.len()
    }
    fn label_at(&self, index: usize) -> LabelRef<'_> {
        self[index]
    }
}

pub(crate) fn label_position(
    labels: &(impl LabelSet + ?Sized),
    name: &[u8],
    account: &QueryAccounting,
    control: &Control,
) -> Result<Result<usize, usize>, Interrupted> {
    control.check()?;
    let (mut left, mut right) = (0, labels.label_count());
    while left < right {
        control.check()?;
        let middle = left + (right - left) / 2;
        account.work(1);
        match crate::model::label_sets::compare(
            labels.label_at(middle).name,
            name,
            control,
            account,
        )? {
            std::cmp::Ordering::Less => left = middle + 1,
            std::cmp::Ordering::Greater => right = middle,
            std::cmp::Ordering::Equal => {
                control.check()?;
                return Ok(Ok(middle));
            }
        }
    }
    control.check()?;
    Ok(Err(left))
}

/// Labels in the order of their unique names. No label has an empty value, so the code that reads a set does not look
/// for one: `accept_labels` (`storage/observed.rs`) drops such a label from every series, and `set` deletes the label
/// that it would leave without a value. Only `signature` in `functions/info` pushes one, into a key.
#[derive(Debug)]
pub struct OwnedLabels(pub Vec<OwnedLabel>);
pub(crate) fn append_bytes_checked(
    target: &mut Vec<u8>,
    bytes: &[u8],
    account: &QueryAccounting,
    control: &Control,
) -> Result<(), Interrupted> {
    append_bytes_with(target, bytes, HistogramWork::new(control, account))
}
fn append_bytes_with(
    target: &mut Vec<u8>,
    bytes: &[u8],
    work: HistogramWork<'_>,
) -> Result<(), Interrupted> {
    for chunk in bytes.chunks(1024) {
        work.step(chunk.len())?;
        target.extend_from_slice(chunk);
    }
    Ok(())
}
fn copy_label_with(
    label: LabelRef<'_>,
    work: HistogramWork<'_>,
) -> Result<OwnedLabel, Interrupted> {
    debug_assert!(!label.value.is_empty(), "a label without a value");
    let mut name = Vec::with_capacity(label.name.len());
    let mut value = Vec::with_capacity(label.value.len());
    append_bytes_with(&mut name, label.name, work)?;
    append_bytes_with(&mut value, label.value, work)?;
    Ok(OwnedLabel { name, value })
}
impl OwnedLabels {
    pub fn new() -> Self {
        Self(Vec::new())
    }
    #[cfg(test)]
    pub fn copy_from(labels: LabelsRef<'_>) -> Self {
        Self::copy_labels_with(labels.iter().copied(), HistogramWork::default())
            .expect("inert label copy")
    }
    pub(crate) fn copy_from_checked(
        labels: LabelsRef<'_>,
        account: &QueryAccounting,
        control: &crate::storage::Control,
    ) -> Result<Self, Interrupted> {
        Self::copy_labels_with(labels.iter().copied(), HistogramWork::new(control, account))
    }
    fn copy_labels_with<'a>(
        labels: impl ExactSizeIterator<Item = LabelRef<'a>>,
        work: HistogramWork<'_>,
    ) -> Result<Self, Interrupted> {
        let mut result = Self::new();
        for label in labels {
            work.step(1)?;
            result.0.push(copy_label_with(label, work)?);
        }
        work.step(1)?;
        Ok(result)
    }
    pub(crate) fn copy_filtered_checked(
        &self,
        account: &QueryAccounting,
        control: &Control,
        mut keep: impl FnMut(&OwnedLabel) -> Result<bool, Interrupted>,
    ) -> Result<Self, Interrupted> {
        let work = HistogramWork::new(control, account);
        let mut result = Self::new();
        for label in &*self.0 {
            work.step(1)?;
            if keep(label)? {
                result.0.push(copy_label_with(
                    LabelRef {
                        name: &label.name,
                        value: &label.value,
                    },
                    work,
                )?);
            }
        }
        work.step(1)?;
        Ok(result)
    }
    #[cfg(test)]
    pub fn push(&mut self, name: &[u8], value: &[u8]) {
        let label = copy_label_with(LabelRef { name, value }, HistogramWork::default());
        self.0.push(label.expect("inert label copy"));
    }
    pub(crate) fn copy_checked(
        &self,
        account: &QueryAccounting,
        control: &Control,
    ) -> Result<Self, Interrupted> {
        Self::copy_labels_with(
            self.0.iter().map(|label| LabelRef {
                name: &label.name,
                value: &label.value,
            }),
            HistogramWork::new(control, account),
        )
    }
    pub(crate) fn position(
        &self,
        name: &[u8],
        account: &QueryAccounting,
        control: &Control,
    ) -> Result<Result<usize, usize>, Interrupted> {
        label_position(self, name, account, control)
    }
    pub(crate) fn get_checked(
        &self,
        name: &[u8],
        account: &QueryAccounting,
        control: &Control,
    ) -> Result<&[u8], Interrupted> {
        Ok(self
            .position(name, account, control)?
            .map_or(&b""[..], |position| &self.0[position].value))
    }
    pub(crate) fn set(
        &mut self,
        name: &[u8],
        value: &[u8],
        account: &QueryAccounting,
        control: &Control,
    ) -> Result<(), Interrupted> {
        let position = self.position(name, account, control)?;
        if value.is_empty() {
            if let Ok(position) = position {
                for next in position..self.0.len() - 1 {
                    control.check()?;
                    account.work(1);
                    self.0.swap(next, next + 1);
                }
                control.check()?;
                account.work(1);
                drop(self.0.pop());
            }
        } else {
            match position {
                Ok(position) => {
                    self.0[position].value.clear();
                    append_bytes_checked(&mut self.0[position].value, value, account, control)?;
                }
                Err(position) => {
                    let mut owned_name = Vec::new();
                    let mut owned_value = Vec::new();
                    append_bytes_checked(&mut owned_name, name, account, control)?;
                    append_bytes_checked(&mut owned_value, value, account, control)?;
                    self.0.push(OwnedLabel {
                        name: owned_name,
                        value: owned_value,
                    });
                    for next in (position + 1..self.0.len()).rev() {
                        control.check()?;
                        account.work(1);
                        self.0.swap(next - 1, next);
                    }
                }
            }
        }
        control.check()
    }
    pub(crate) fn views_checked<'a>(
        &'a self,
        account: &QueryAccounting,
        control: &Control,
    ) -> Result<Vec<LabelRef<'a>>, Interrupted> {
        let mut result = Vec::new();
        for label in &*self.0 {
            control.check()?;
            account.work(1);
            result.push(LabelRef {
                name: &label.name,
                value: &label.value,
            });
        }
        control.check()?;
        Ok(result)
    }
    pub fn same(&self, other: &Self) -> bool {
        self.0.len() == other.0.len()
            && self
                .0
                .iter()
                .zip(other.0.iter())
                .all(|(a, b)| *a.name == *b.name && *a.value == *b.value)
    }
    pub fn compare(&self, other: &Self) -> std::cmp::Ordering {
        for (left, right) in self.0.iter().zip(other.0.iter()) {
            let order = left
                .name
                .cmp(&right.name)
                .then_with(|| left.value.cmp(&right.value));
            if !order.is_eq() {
                return order;
            }
        }
        self.0.len().cmp(&other.0.len())
    }
    pub(crate) fn compare_checked(
        &self,
        other: &Self,
        account: &QueryAccounting,
        control: &Control,
    ) -> Result<std::cmp::Ordering, Interrupted> {
        for (left, right) in self.0.iter().zip(other.0.iter()) {
            for (left, right) in [(&left.name, &right.name), (&left.value, &right.value)] {
                let order = crate::model::label_sets::compare(left, right, control, account)?;
                if !order.is_eq() {
                    return Ok(order);
                }
            }
        }
        control.check()?;
        Ok(self.0.len().cmp(&other.0.len()))
    }
    pub(crate) fn retain_labels_checked<E: From<Interrupted>>(
        &mut self,
        account: &QueryAccounting,
        control: &Control,
        keep: impl FnMut(&OwnedLabel) -> Result<bool, E>,
    ) -> Result<(), E> {
        self.retain_labels_steps(keep, || {
            control.check().map_err(E::from)?;
            account.work(1);
            Ok(())
        })
    }
    fn retain_labels_steps<E>(
        &mut self,
        mut keep: impl FnMut(&OwnedLabel) -> Result<bool, E>,
        mut step: impl FnMut() -> Result<(), E>,
    ) -> Result<(), E> {
        step()?;
        let mut index = 0;
        for next in 0..self.0.len() {
            step()?;
            if keep(&self.0[next])? {
                step()?;
                self.0.swap(index, next);
                index += 1;
            }
        }
        // Normal suffix release is observable; interruption leaves infallible owner cleanup.
        while self.0.len() > index {
            step()?;
            drop(self.0.pop());
        }
        step()
    }
}

#[derive(Debug)]
pub enum OwnedValue {
    Float(f64),
    Histogram(OwnedHistogram),
}

#[derive(Debug)]
pub struct OwnedHistogram {
    payload: Box<HistogramPayload>,
}

#[derive(Debug)]
struct HistogramPayload {
    value: FloatHistogram,
    samples: OwnedSamples,
}

struct HistogramMutation<'a>(&'a mut HistogramPayload);
impl std::ops::Deref for HistogramMutation<'_> {
    type Target = HistogramPayload;
    fn deref(&self) -> &Self::Target {
        self.0
    }
}
impl std::ops::DerefMut for HistogramMutation<'_> {
    fn deref_mut(&mut self) -> &mut Self::Target {
        self.0
    }
}
impl Drop for HistogramMutation<'_> {
    fn drop(&mut self) {
        self.0.samples.resize(crate::base::statistics::weight(
            SampleValueRef::FloatHistogram(self.0.value.as_ref()),
        ));
    }
}
impl OwnedHistogram {
    pub(crate) fn new(value: FloatHistogram, account: &QueryAccounting) -> Self {
        let samples = OwnedSamples::new(
            account,
            crate::base::statistics::weight(SampleValueRef::FloatHistogram(value.as_ref())),
        );
        Self {
            payload: Box::new(HistogramPayload { value, samples }),
        }
    }
    pub fn as_ref(&self) -> crate::histogram::FloatHistogramRef<'_> {
        self.payload.value.as_ref()
    }
    fn mutation(&mut self) -> HistogramMutation<'_> {
        HistogramMutation(&mut self.payload)
    }
    pub(crate) fn copy_from_sample_with(
        &mut self,
        source: SampleValueRef<'_>,
        work: HistogramWork<'_>,
    ) -> Result<(), Interrupted> {
        let mut mutation = self.mutation();
        let payload = &mut *mutation;
        match source {
            SampleValueRef::FloatHistogram(value) => value.copy_to_with(&mut payload.value, work),
            SampleValueRef::IntegerHistogram(value) => {
                value.to_float_into_with(&mut payload.value, work)
            }
            SampleValueRef::Float(_) => unreachable!("classified histogram value"),
        }
    }

    pub(crate) fn retain_from_sample_with(
        &mut self,
        source: SampleValueRef<'_>,
        work: HistogramWork<'_>,
    ) -> Result<(), Interrupted> {
        let mut mutation = self.mutation();
        let payload = &mut *mutation;
        match source {
            SampleValueRef::FloatHistogram(value) => {
                value.retain_fields_to_with(&mut payload.value, work)
            }
            SampleValueRef::IntegerHistogram(value) => {
                value.to_float_into_with(&mut payload.value, work)
            }
            SampleValueRef::Float(_) => unreachable!("classified histogram value"),
        }
    }

    pub(crate) fn replace_expired_with(
        mut self,
        source: crate::histogram::FloatHistogramRef<'_>,
        work: HistogramWork<'_>,
    ) -> Result<Self, Interrupted> {
        let payload = &mut *self.payload;
        payload.samples.resize(0);
        source.retain_fields_to_with(&mut payload.value, work)?;
        payload.samples.resize(crate::base::statistics::weight(
            SampleValueRef::FloatHistogram(payload.value.as_ref()),
        ));
        Ok(self)
    }

    pub(crate) fn can_replace_expired(
        &self,
        source: crate::histogram::FloatHistogramRef<'_>,
        account: &QueryAccounting,
    ) -> bool {
        fn same_capacity<T>(owned: &Option<Vec<T>>, source: Option<&[T]>) -> bool {
            match (owned, source) {
                (None, None) => true,
                (Some(owned), Some(source)) => {
                    owned.capacity()
                        == if source.is_empty() {
                            0
                        } else {
                            source.len().max(4)
                        }
                }
                _ => false,
            }
        }
        let value = &self.payload.value;
        self.payload.samples.accounting().same_query(account)
            && value.custom_values.is_none()
            && source.custom_values.is_none()
            && same_capacity(&value.positive_spans, source.positive_spans)
            && same_capacity(&value.negative_spans, source.negative_spans)
            && same_capacity(&value.positive_buckets, source.positive_buckets)
            && same_capacity(&value.negative_buckets, source.negative_buckets)
    }
    pub(crate) fn copy_to_schema_checked(
        &self,
        schema: i32,
        control: &crate::storage::Control,
        account: &QueryAccounting,
    ) -> Result<Self, crate::histogram::work::HistogramEvaluationError> {
        let value = self.as_ref().copy_to_schema_with(
            schema,
            crate::histogram::work::HistogramWork::new(control, account),
        )?;
        Ok(Self::new(value, account))
    }
    pub(crate) fn arithmetic_with(
        &mut self,
        other: crate::histogram::FloatHistogramRef<'_>,
        subtract: bool,
        work: HistogramWork<'_>,
    ) -> Result<
        crate::histogram::HistogramArithmetic,
        crate::histogram::work::HistogramEvaluationError,
    > {
        let mut mutation = self.mutation();
        let payload = &mut *mutation;
        payload.value.add_or_sub_with(other, subtract, work)
    }

    pub(crate) fn arithmetic_checked(
        &mut self,
        other: crate::histogram::FloatHistogramRef<'_>,
        subtract: bool,
        control: &crate::storage::Control,
        account: &QueryAccounting,
    ) -> Result<
        crate::histogram::HistogramArithmetic,
        crate::histogram::work::HistogramEvaluationError,
    > {
        let mut mutation = self.mutation();
        let payload = &mut *mutation;
        payload.value.add_or_sub_with(
            other,
            subtract,
            crate::histogram::work::HistogramWork::new(control, account),
        )
    }
    #[cfg(test)]
    pub(crate) fn copy(&self) -> Self {
        let account = crate::base::accounting::EngineAccounting::default().query();
        self.copy_with(HistogramWork::new(&Control::default(), &account))
            .expect("inert histogram work")
    }
    #[cfg(test)]
    pub(crate) fn copy_checked(
        &self,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Self, Interrupted> {
        self.copy_with(HistogramWork::new(control, account))
    }
    pub(crate) fn has_overflow_with(&self, work: HistogramWork<'_>) -> Result<bool, Interrupted> {
        self.as_ref().has_overflow_with(work)
    }

    pub(crate) fn copy_with(&self, work: HistogramWork<'_>) -> Result<Self, Interrupted> {
        Ok(Self::new(
            self.payload.value.copy_with(work)?,
            work.account(),
        ))
    }
    pub(crate) fn normalize_copy_fields(&mut self) {
        self.mutation().value.normalize_copy_fields();
    }
    #[cfg(test)]
    pub(crate) fn div(&mut self, divisor: f64) {
        self.payload.value.div(divisor);
    }
    pub(crate) fn mul_with_work(
        &mut self,
        factor: f64,
        work: HistogramWork<'_>,
    ) -> Result<(), Interrupted> {
        self.payload.value.mul_with(factor, || {
            work.step(1)?;
            Ok(())
        })
    }

    pub(crate) fn mul_checked(
        &mut self,
        factor: f64,
        control: &crate::storage::Control,
        account: &QueryAccounting,
    ) -> Result<(), crate::storage::Interrupted> {
        self.payload.value.mul_with(factor, || {
            control.check()?;
            account.work(1);
            Ok(())
        })
    }
    pub(crate) fn div_with_work(
        &mut self,
        divisor: f64,
        work: HistogramWork<'_>,
    ) -> Result<(), Interrupted> {
        self.payload.value.div_with(divisor, || {
            work.step(1)?;
            Ok(())
        })
    }

    pub(crate) fn div_checked(
        &mut self,
        divisor: f64,
        control: &crate::storage::Control,
        account: &QueryAccounting,
    ) -> Result<(), crate::storage::Interrupted> {
        self.payload.value.div_with(divisor, || {
            control.check()?;
            account.work(1);
            Ok(())
        })
    }
    pub(crate) fn compact_checked(
        &mut self,
        control: &crate::storage::Control,
        account: &QueryAccounting,
    ) -> Result<(), crate::storage::Interrupted> {
        let mut mutation = self.mutation();
        let payload = &mut *mutation;
        payload.value.compact_with(0, |work| {
            control.check()?;
            account.work(work as u64);
            Ok(())
        })
    }
    pub(crate) fn set_reset_hint(&mut self, hint: u8) {
        self.payload.value.reset_hint = hint;
    }
    pub(crate) fn trim_checked(
        &mut self,
        threshold: f64,
        upper: bool,
        control: &crate::storage::Control,
        account: &QueryAccounting,
    ) -> Result<(), crate::storage::StorageError> {
        let mut mutation = self.mutation();
        let payload = &mut *mutation;
        payload.value.trim_buckets_with(
            threshold,
            upper,
            crate::histogram::work::HistogramWork::new(control, account),
        )?;
        Ok(())
    }
    #[cfg(test)]
    pub(crate) fn has_overflow_checked(
        &self,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<bool, Interrupted> {
        self.as_ref()
            .has_overflow_with(HistogramWork::new(control, account))
    }
    #[cfg(test)]
    pub(crate) fn kahan_add(
        &mut self,
        other: crate::histogram::FloatHistogramRef<'_>,
        correction: &mut Option<Self>,
    ) -> Result<crate::histogram::HistogramArithmetic, crate::histogram::HistogramError> {
        let account = crate::base::accounting::EngineAccounting::default().query();
        let control = Control::default();
        self.kahan_add_with(other, correction, HistogramWork::new(&control, &account))
            .map_err(crate::histogram::work::HistogramEvaluationError::arithmetic)
    }
    #[cfg(test)]
    pub(crate) fn kahan_add_checked(
        &mut self,
        other: crate::histogram::FloatHistogramRef<'_>,
        correction: &mut Option<Self>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<
        crate::histogram::HistogramArithmetic,
        crate::histogram::work::HistogramEvaluationError,
    > {
        self.kahan_add_with(other, correction, HistogramWork::new(control, account))
    }
    pub(crate) fn kahan_add_with(
        &mut self,
        other: crate::histogram::FloatHistogramRef<'_>,
        correction: &mut Option<Self>,
        work: HistogramWork<'_>,
    ) -> Result<
        crate::histogram::HistogramArithmetic,
        crate::histogram::work::HistogramEvaluationError,
    > {
        // Keep the correction box and its sample count while the helper owns its arrays.
        let mut retained = correction.take();
        let mut value = retained
            .as_mut()
            .map(|histogram| std::mem::take(&mut histogram.payload.value));
        let mut mutation = self.mutation();
        let payload = &mut *mutation;
        let result = payload.value.kahan_add_with(other, &mut value, work);
        *correction = value.map(|value| {
            if let Some(mut histogram) = retained {
                histogram.payload.value = value;
                let units = crate::base::statistics::weight(SampleValueRef::FloatHistogram(
                    histogram.payload.value.as_ref(),
                ));
                histogram.payload.samples.resize(units);
                histogram
            } else {
                Self::new(value, work.account())
            }
        });
        result
    }
}
impl OwnedValue {
    pub(crate) fn clear_subquery_reset_hint(&mut self) {
        use crate::histogram::{COUNTER_RESET, NOT_RESET, UNKNOWN_RESET};
        // Consecutive subquery evaluations can skip raw samples between them.
        if let Self::Histogram(value) = self
            && matches!(value.as_ref().reset_hint, COUNTER_RESET | NOT_RESET)
        {
            value.set_reset_hint(UNKNOWN_RESET);
        }
    }

    pub(crate) fn kind_bit(&self) -> u8 {
        match self {
            Self::Float(_) => 1,
            Self::Histogram(_) => 2,
        }
    }
    #[cfg(test)]
    pub fn copy_from(value: SampleValueRef<'_>, account: &QueryAccounting) -> Self {
        Self::copy_from_checked(value, &crate::storage::Control::default(), account)
            .expect("open control")
    }
    #[cfg(test)]
    pub(crate) fn copy_from_checked(
        value: SampleValueRef<'_>,
        control: &crate::storage::Control,
        account: &QueryAccounting,
    ) -> Result<Self, crate::storage::Interrupted> {
        Self::copy_from_with(
            value,
            crate::histogram::work::HistogramWork::new(control, account),
        )
    }
    pub(crate) fn copy_from_with(
        value: SampleValueRef<'_>,
        work: crate::histogram::work::HistogramWork<'_>,
    ) -> Result<Self, crate::storage::Interrupted> {
        if let SampleValueRef::Float(value) = value {
            // A constant-time copy leaves deadline cadence to the enclosing loop.
            work.step_cancellable(1)?;
            return Ok(Self::Float(value));
        }
        work.step(1)?;
        let value = match value {
            SampleValueRef::Float(_) => unreachable!(),
            SampleValueRef::IntegerHistogram(value) => value.to_float_with(work)?,
            SampleValueRef::FloatHistogram(value) => value.to_owned_with(work)?,
        };
        Ok(Self::Histogram(OwnedHistogram::new(value, work.account())))
    }
    fn copy_result_with(
        value: SampleValueRef<'_>,
        work: HistogramWork<'_>,
    ) -> Result<Self, Interrupted> {
        Self::from_sample_with(value, work)
    }
    pub(crate) fn from_sample_checked(
        value: SampleValueRef<'_>,
        control: &crate::storage::Control,
        account: &QueryAccounting,
    ) -> Result<Self, Interrupted> {
        Self::from_sample_with(value, HistogramWork::new(control, account))
    }
    pub(crate) fn from_sample_with(
        value: SampleValueRef<'_>,
        work: HistogramWork<'_>,
    ) -> Result<Self, Interrupted> {
        let SampleValueRef::FloatHistogram(histogram) = value else {
            return Self::copy_from_with(value, work);
        };
        Ok(Self::Histogram(OwnedHistogram::new(
            histogram.to_owned_fields_with(work)?,
            work.account(),
        )))
    }
    pub fn as_ref(&self) -> SampleValueRef<'_> {
        match self {
            Self::Float(value) => SampleValueRef::Float(*value),
            Self::Histogram(value) => SampleValueRef::FloatHistogram(value.as_ref()),
        }
    }
}

#[derive(Clone, Copy, Debug)]
pub struct OutputHeader {
    pub value_type: ValueType,
    pub start_ms: i64,
    pub end_ms: i64,
    pub step_ms: i64,
}

#[derive(Debug)]
pub enum OutputChunk<'a> {
    Annotations(&'a Annotations),
    Scalar {
        time_ms: i64,
        value: f64,
    },
    String {
        time_ms: i64,
        value: &'a [u8],
    },
    Series {
        /// Query-local identity survives duplicate projected labelsets.
        series_id: usize,
        labels: LabelsRef<'a>,
        points: &'a [SampleRef<'a>],
    },
}

pub trait OutputSink {
    fn begin(&mut self, header: OutputHeader) -> Result<(), Vec<u8>>;
    fn chunk(&mut self, chunk: OutputChunk<'_>) -> Result<(), Vec<u8>>;
    fn commit(&mut self, observations: &QueryObservations) -> Result<(), Vec<u8>>;
    fn abort(&mut self);
    fn supports_final_identity(&self) -> bool {
        false
    }
    /// The sink retains the first labels for each series ID until commit or abort.
    /// Later chunks for that ID may then omit the identical labels.
    #[doc(hidden)]
    fn retains_series_labels(&self) -> bool {
        false
    }
    fn final_identity(
        &mut self,
        _source: usize,
        _canonical: usize,
        _labels: LabelsRef<'_>,
        _control: &Control,
        _account: &QueryAccounting,
    ) -> Result<(), OutputError> {
        Err(OutputError::FinalIdentityUnavailable)
    }
    fn begin_checked(
        &mut self,
        header: OutputHeader,
        control: &Control,
        _account: &QueryAccounting,
    ) -> Result<(), OutputError> {
        control.check()?;
        self.begin(header).map_err(OutputError::Failure)
    }
    fn chunk_checked(
        &mut self,
        chunk: OutputChunk<'_>,
        control: &Control,
        _account: &QueryAccounting,
    ) -> Result<(), OutputError> {
        control.check()?;
        self.chunk(chunk).map_err(OutputError::Failure)
    }
    fn commit_checked(
        &mut self,
        observations: &QueryObservations,
        control: &Control,
        _account: &QueryAccounting,
    ) -> Result<(), OutputError> {
        control.check()?;
        self.commit(observations).map_err(OutputError::Failure)
    }
}

#[derive(Debug)]
pub enum OutputError {
    DuplicateSeries,
    FinalIdentityUnavailable,
    Failure(Vec<u8>),
    Interrupted(Interrupted),
}
impl From<Interrupted> for OutputError {
    fn from(error: Interrupted) -> Self {
        Self::Interrupted(error)
    }
}

#[derive(Debug)]
pub struct OutputPoint {
    pub time_ms: i64,
    pub value: OwnedValue,
}
#[derive(Debug)]
pub struct ResultSeries {
    pub series_id: usize,
    pub labels: OwnedLabels,
    pub points: Vec<OutputPoint>,
}
#[derive(Debug)]
pub struct CollectedResult {
    pub header: OutputHeader,
    pub scalar: Option<(i64, f64)>,
    pub string: Option<(i64, Vec<u8>)>,
    pub series: Vec<ResultSeries>,
    pub annotations: Annotations,
    float_samples: OwnedSamples,
}

pub struct Collector {
    account: QueryAccounting,
    result: Option<CollectedResult>,
    committed: bool,
    positional_ids: bool,
    merged: bool,
}
impl Collector {
    pub fn new(account: &QueryAccounting) -> Self {
        Self {
            account: account.clone(),
            result: None,
            committed: false,
            positional_ids: true,
            merged: false,
        }
    }
    pub fn take(&mut self) -> Option<CollectedResult> {
        if self.committed {
            self.result.take()
        } else {
            None
        }
    }
    fn begin_output(&mut self, header: OutputHeader) {
        self.committed = false;
        self.positional_ids = true;
        self.merged = false;
        self.result = Some(CollectedResult {
            header,
            scalar: None,
            string: None,
            series: Vec::new(),
            annotations: Annotations::default(),
            float_samples: OwnedSamples::new(&self.account, 0),
        });
    }
    fn chunk_with(
        &mut self,
        chunk: OutputChunk<'_>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), Interrupted> {
        let work = HistogramWork::new(control, account);
        work.step(1)?;
        let result = self.result.as_mut().expect("output begins before chunks");
        match chunk {
            OutputChunk::Annotations(annotations) => result.annotations = annotations.clone(),
            OutputChunk::Scalar { time_ms, value } => {
                if result.scalar.is_none() {
                    result.float_samples.add(1);
                }
                result.scalar = Some((time_ms, value));
            }
            OutputChunk::String { time_ms, value } => {
                let mut bytes = Vec::with_capacity(value.len());
                append_bytes_with(&mut bytes, value, work)?;
                result.string = Some((time_ms, bytes));
            }
            OutputChunk::Series {
                series_id,
                labels,
                points,
            } => {
                let found = if self.positional_ids {
                    work.step(1)?;
                    // Positional identities prove both direct hits and missing new IDs.
                    (series_id < result.series.len()).then_some(series_id)
                } else {
                    let mut found = None;
                    for (index, series) in result.series.iter().enumerate() {
                        work.step(1)?;
                        if series.series_id == series_id {
                            found = Some(index);
                            break;
                        }
                    }
                    found
                };
                let index = if let Some(index) = found {
                    index
                } else {
                    let index = result.series.len();
                    result.series.push(ResultSeries {
                        series_id,
                        labels: OwnedLabels::copy_labels_with(labels.iter().copied(), work)?,
                        points: Vec::new(),
                    });
                    self.positional_ids &= series_id == index;
                    index
                };
                for point in points {
                    work.step(1)?;
                    result.series[index].points.push(OutputPoint {
                        time_ms: point.time_ms,
                        value: OwnedValue::copy_result_with(point.value, work)?,
                    });
                    if matches!(point.value, SampleValueRef::Float(_)) {
                        result.float_samples.add(1);
                    }
                }
            }
        }
        control.check()?;
        Ok(())
    }
    fn commit_with(
        &mut self,
        control: Option<&Control>,
        account: &QueryAccounting,
    ) -> Result<(), Interrupted> {
        if self.merged
            && let Some(result) = self.result.as_mut()
        {
            let mut retained = 0;
            for position in 0..result.series.len() {
                if let Some(control) = control {
                    control.check()?;
                }
                let row = &mut result.series[position];
                if row.points.is_empty() {
                    continue;
                }
                if result.header.value_type == ValueType::Vector && row.points.len() == 2 {
                    // Same-kind overlaps were rejected. A mixed instant exposes the histogram.
                    row.points.remove(0);
                    result
                        .float_samples
                        .resize(result.float_samples.units() - 1);
                }
                if retained != position {
                    result.series.swap(retained, position);
                }
                retained += 1;
            }
            result.series.truncate(retained);
            self.positional_ids = false;
        }
        if let Some(result) = self.result.as_mut()
            && result.header.value_type == ValueType::Matrix
        {
            // A failed sort can already have moved rows away from their ID positions.
            self.positional_ids = false;
            // Source sort.Sort determines observable provenance among equal projected labels.
            crate::support::go_sort::try_sort_by_with(
                &mut result.series,
                |left, right| match control {
                    Some(control) => left.labels.compare_checked(&right.labels, account, control),
                    None => Ok(left.labels.compare(&right.labels)),
                },
                || {
                    if let Some(control) = control {
                        control.check()?;
                    }
                    account.work(1);
                    Ok(())
                },
            )?;
        }
        if let Some(control) = control {
            control.check()?;
        }
        self.committed = true;
        Ok(())
    }
}
// Merge backwards into the destination's final capacity. Source points keep their
// existing histogram ownership and their signed millisecond timestamps.
fn merge_result_points(
    target: &mut Vec<OutputPoint>,
    source: &mut Vec<OutputPoint>,
    control: &Control,
) -> Result<(), OutputError> {
    let mut left = target.len();
    let mut end = left + source.len();
    target.reserve(source.len());
    for _ in 0..source.len() {
        control.check()?;
        target.push(OutputPoint {
            time_ms: 0,
            value: OwnedValue::Float(0.0),
        });
    }
    while let Some(right) = source.last() {
        control.check()?;
        end -= 1;
        if left > 0 {
            let key = |p: &OutputPoint| (p.time_ms, p.value.as_ref().kind_bit());
            match key(&target[left - 1]).cmp(&key(right)) {
                std::cmp::Ordering::Equal => return Err(OutputError::DuplicateSeries),
                std::cmp::Ordering::Greater => {
                    left -= 1;
                    target.swap(end, left);
                    continue;
                }
                std::cmp::Ordering::Less => {}
            }
        }
        target[end] = source.pop().expect("remaining source point");
    }
    Ok(())
}

impl OutputSink for Collector {
    fn supports_final_identity(&self) -> bool {
        true
    }
    fn final_identity(
        &mut self,
        source: usize,
        canonical: usize,
        labels: LabelsRef<'_>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), OutputError> {
        control.check()?;
        let result = self.result.as_mut().expect("finalize before commit");
        let find = |id| -> Result<usize, OutputError> {
            if self.positional_ids && id < result.series.len() {
                return Ok(id);
            }
            for (index, row) in result.series.iter().enumerate() {
                control.check()?;
                if row.series_id == id {
                    return Ok(index);
                }
            }
            Err(OutputError::FinalIdentityUnavailable)
        };
        let src = find(source)?;
        if source == canonical {
            result.series[src].labels = OwnedLabels::copy_labels_with(
                labels.iter().copied(),
                HistogramWork::new(control, account),
            )?;
        } else {
            let dst = find(canonical)?;
            let mut points = std::mem::take(&mut result.series[src].points);
            let target = &mut result.series[dst].points;
            merge_result_points(target, &mut points, control)?;
            self.merged = true;
        }
        Ok(())
    }

    fn begin(&mut self, header: OutputHeader) -> Result<(), Vec<u8>> {
        self.begin_output(header);
        Ok(())
    }
    fn chunk(&mut self, chunk: OutputChunk<'_>) -> Result<(), Vec<u8>> {
        // Output that no query produces counts into an account of its own.
        let account = crate::base::accounting::EngineAccounting::default().query();
        self.chunk_with(chunk, &Control::default(), &account)
            .expect("output copy without a control");
        Ok(())
    }
    fn commit(&mut self, _: &QueryObservations) -> Result<(), Vec<u8>> {
        let account = self.account.clone();
        self.commit_with(None, &account)
            .expect("inert output ordering");
        Ok(())
    }
    fn begin_checked(
        &mut self,
        header: OutputHeader,
        control: &Control,
        _account: &QueryAccounting,
    ) -> Result<(), OutputError> {
        control.check()?;
        self.begin_output(header);
        Ok(())
    }
    fn chunk_checked(
        &mut self,
        chunk: OutputChunk<'_>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), OutputError> {
        self.chunk_with(chunk, control, account)
            .map_err(OutputError::from)
    }
    fn commit_checked(
        &mut self,
        _: &QueryObservations,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), OutputError> {
        self.commit_with(Some(control), account)
            .map_err(OutputError::from)
    }
    fn abort(&mut self) {
        self.committed = false;
        self.result = None;
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    mod collector_lookup {
        use super::*;

        fn header(value_type: ValueType) -> OutputHeader {
            OutputHeader {
                value_type,
                start_ms: 0,
                end_ms: 2000,
                step_ms: 1000,
            }
        }

        fn put(
            collector: &mut Collector,
            checked: bool,
            context: (&QueryAccounting, &Control),
            series_id: usize,
            label: &[u8],
            point: (i64, f64),
        ) -> Result<(), OutputError> {
            let labels = [LabelRef {
                name: b"id",
                value: label,
            }];
            let points = [SampleRef {
                time_ms: point.0,
                start_time_ms: 0,
                value: SampleValueRef::Float(point.1),
            }];
            let chunk = OutputChunk::Series {
                series_id,
                labels: &labels,
                points: &points,
            };
            if checked {
                collector.chunk_checked(chunk, context.1, context.0)
            } else {
                collector.chunk(chunk).map_err(OutputError::Failure)
            }
        }

        fn finish(
            collector: &mut Collector,
            checked: bool,
            account: &QueryAccounting,
            control: &Control,
        ) -> Result<(), OutputError> {
            if checked {
                collector.commit_checked(&account.snapshot(), control, account)
            } else {
                collector
                    .commit(&account.snapshot())
                    .map_err(OutputError::Failure)
            }
        }

        fn float_bits(point: &OutputPoint) -> u64 {
            let OwnedValue::Float(value) = &point.value else {
                panic!("expected an independently owned float")
            };
            value.to_bits()
        }

        #[test]
        fn final_identity_interruption_or_overlap_leaves_no_committed_result() {
            for cancel in [false, true] {
                let engine = EngineAccounting::default();
                let account = engine.query();
                let control = Control::default();
                let mut collector = Collector::new(&account);
                collector.begin(header(ValueType::Matrix)).unwrap();
                for id in [5, 9] {
                    put(
                        &mut collector,
                        true,
                        (&account, &control),
                        id,
                        b"before",
                        (1000, 7.0),
                    )
                    .unwrap();
                }
                collector
                    .final_identity(5, 5, &[], &control, &account)
                    .unwrap();
                if cancel {
                    control.cancellation.cancel();
                }
                let result = collector.final_identity(9, 5, &[], &control, &account);
                if cancel {
                    assert!(matches!(
                        result,
                        Err(OutputError::Interrupted(Interrupted::Cancelled))
                    ));
                } else {
                    assert!(matches!(result, Err(OutputError::DuplicateSeries)));
                }
                collector.abort();
                assert!(collector.take().is_none());
            }
        }

        #[test]
        fn final_identity_uses_the_collected_timestamps() {
            for count in [2049usize, 100000] {
                let engine = EngineAccounting::default();
                let account = engine.query();
                let control = Control::default();
                let mut collector = Collector::new(&account);
                collector.begin(header(ValueType::Matrix)).unwrap();
                for tick in 0..count {
                    put(
                        &mut collector,
                        true,
                        (&account, &control),
                        tick % 2,
                        b"temporary",
                        (tick as i64, tick as f64),
                    )
                    .unwrap();
                }
                for source in [0, 1] {
                    collector
                        .final_identity(source, 0, &[], &control, &account)
                        .unwrap();
                }
                finish(&mut collector, true, &account, &control).unwrap();
                let answer = collector.take().unwrap();
                let [series] = &*answer.series else {
                    panic!("both inputs have one final key")
                };
                assert!(series.labels.0.is_empty());
                assert_eq!(series.points.len(), count);
                for (tick, point) in series.points.iter().enumerate() {
                    assert_eq!(
                        (point.time_ms, float_bits(point)),
                        (tick as i64, (tick as f64).to_bits())
                    );
                }
            }
        }

        #[test]
        fn dense_rows_preserve_complete_results_before_linear_work_bound() {
            let mut measurements = Vec::new();
            for length in [1usize, 16, 256] {
                let engine = EngineAccounting::default();
                let account = engine.query();
                let control = Control::default();
                let mut collector = Collector::new(&account);
                collector.begin(header(ValueType::Matrix)).unwrap();
                for tick in 0..3 {
                    for offset in 0..length {
                        let series_id = if tick == 1 {
                            length - offset - 1
                        } else {
                            offset
                        };
                        let label = if tick == 0 {
                            format!("{series_id:05}")
                        } else {
                            "ignored".into()
                        };
                        put(
                            &mut collector,
                            true,
                            (&account, &control),
                            series_id,
                            label.as_bytes(),
                            (tick * 1000, (tick * 1000) as f64 + series_id as f64),
                        )
                        .unwrap();
                    }
                }
                let work = account.snapshot().work;
                assert!(collector.take().is_none());
                finish(&mut collector, true, &account, &control).unwrap();
                let output = collector.take().unwrap();
                assert_eq!(output.series.len(), length);
                for (series_id, row) in output.series.iter().enumerate() {
                    assert_eq!(row.series_id, series_id);
                    assert_eq!(&*row.labels.0[0].name, b"id");
                    assert_eq!(
                        &*row.labels.0[0].value,
                        format!("{series_id:05}").as_bytes()
                    );
                    assert_eq!(row.points.len(), 3);
                    for (tick, point) in row.points.iter().enumerate() {
                        assert_eq!(point.time_ms, tick as i64 * 1000);
                        assert_eq!(
                            float_bits(point),
                            (tick as f64 * 1000.0 + series_id as f64).to_bits()
                        );
                    }
                }
                drop((output, collector));
                assert_eq!(account.current_samples(), 0);
                measurements.push((length, work));
            }
            for (length, work) in measurements {
                assert!(
                    work <= 64 * length as u64,
                    "repeated identity scans: N={length}, work={work}"
                );
            }
        }

        #[test]
        fn arbitrary_ids_keep_first_labels_and_point_arrival_order() {
            let cases = [
                (
                    vec![0, 1, 9, 0, usize::MAX, 1, 2, 9],
                    vec![
                        (0, vec![0, 3]),
                        (1, vec![1, 5]),
                        (9, vec![2, 7]),
                        (usize::MAX, vec![4]),
                        (2, vec![6]),
                    ],
                ),
                (
                    vec![2, 0, 1, 2, 0],
                    vec![(2, vec![0, 3]), (0, vec![1, 4]), (1, vec![2])],
                ),
                (
                    vec![usize::MAX, 0, usize::MAX],
                    vec![(usize::MAX, vec![0, 2]), (0, vec![1])],
                ),
            ];
            for checked in [false, true] {
                for (ids, expected) in &cases {
                    let engine = EngineAccounting::default();
                    let account = engine.query();
                    let control = Control::default();
                    let mut collector = Collector::new(&account);
                    collector.begin(header(ValueType::Vector)).unwrap();
                    for (ordinal, &series_id) in ids.iter().enumerate() {
                        let mut label = format!("packet{ordinal}").into_bytes();
                        put(
                            &mut collector,
                            checked,
                            (&account, &control),
                            series_id,
                            &label,
                            (ordinal as i64 * 1000, ordinal as f64),
                        )
                        .unwrap();
                        label.fill(b'x');
                    }
                    finish(&mut collector, checked, &account, &control).unwrap();
                    let output = collector.take().unwrap();
                    assert_eq!(output.series.len(), expected.len());
                    for (row, (series_id, positions)) in output.series.iter().zip(expected) {
                        assert_eq!(row.series_id, *series_id);
                        assert_eq!(
                            &*row.labels.0[0].value,
                            format!("packet{}", positions[0]).as_bytes()
                        );
                        assert_eq!(row.points.len(), positions.len());
                        for (point, &position) in row.points.iter().zip(positions) {
                            assert_eq!(point.time_ms, position as i64 * 1000);
                            assert_eq!(float_bits(point), (position as f64).to_bits());
                        }
                    }
                    drop((output, collector));
                    assert_eq!(account.current_samples(), 0);
                }
            }
        }

        #[test]
        fn sorted_output_transfer_abort_and_rebegin_preserve_identity() {
            for checked in [false, true] {
                let engine = EngineAccounting::default();
                let account = engine.query();
                let control = Control::default();
                let mut collector = Collector::new(&account);
                collector.begin(header(ValueType::Matrix)).unwrap();
                for (series_id, label) in [(0, b"z"), (1, b"a")] {
                    put(
                        &mut collector,
                        checked,
                        (&account, &control),
                        series_id,
                        label,
                        (0, series_id as f64),
                    )
                    .unwrap();
                }
                finish(&mut collector, checked, &account, &control).unwrap();
                put(
                    &mut collector,
                    checked,
                    (&account, &control),
                    0,
                    b"ignored",
                    (1000, 10.0),
                )
                .unwrap();
                finish(&mut collector, checked, &account, &control).unwrap();
                let cancelled = Control::default();
                cancelled.cancellation.cancel();
                assert!(matches!(
                    collector.begin_checked(header(ValueType::Vector), &cancelled, &account),
                    Err(OutputError::Interrupted(Interrupted::Cancelled))
                ));
                let old = collector.take().unwrap();
                assert_eq!(
                    old.series
                        .iter()
                        .map(|row| row.series_id)
                        .collect::<Vec<_>>(),
                    [1, 0]
                );
                assert_eq!(&*old.series[1].labels.0[0].value, b"z");
                assert_eq!(
                    old.series[0]
                        .points
                        .iter()
                        .map(float_bits)
                        .collect::<Vec<_>>(),
                    [1.0f64.to_bits()]
                );
                assert_eq!(
                    old.series[1]
                        .points
                        .iter()
                        .map(float_bits)
                        .collect::<Vec<_>>(),
                    [0.0f64.to_bits(), 10.0f64.to_bits()]
                );
                collector.begin(header(ValueType::Vector)).unwrap();
                put(
                    &mut collector,
                    checked,
                    (&account, &control),
                    0,
                    b"aborted",
                    (0, 20.0),
                )
                .unwrap();
                collector.abort();
                assert!(collector.take().is_none());
                collector.begin(header(ValueType::Vector)).unwrap();
                for series_id in 0..2 {
                    put(
                        &mut collector,
                        checked,
                        (&account, &control),
                        series_id,
                        b"same",
                        (0, 100.0 + series_id as f64),
                    )
                    .unwrap();
                }
                finish(&mut collector, checked, &account, &control).unwrap();
                let new = collector.take().unwrap();
                drop(collector);
                assert_eq!(
                    new.series
                        .iter()
                        .map(|row| row.series_id)
                        .collect::<Vec<_>>(),
                    [0, 1]
                );
                assert_eq!(
                    new.series
                        .iter()
                        .map(|row| float_bits(&row.points[0]))
                        .collect::<Vec<_>>(),
                    [100.0f64.to_bits(), 101.0f64.to_bits()]
                );
                assert_eq!(old.series[1].points[1].time_ms, 1000);
                assert_eq!(account.current_samples(), 5);
                drop((old, new));
                assert_eq!(account.current_samples(), 0);
            }
        }

        #[test]
        fn interrupted_matrix_sort_retains_correct_ids_after_partial_swaps() {
            let mut interrupted_reordered = 0;
            for remaining in [1, 2, 4, 8, 16, 32, 64, 128] {
                let engine = EngineAccounting::default();
                let account = engine.query();
                let control = Control::default();
                let mut collector = Collector::new(&account);
                collector.begin(header(ValueType::Matrix)).unwrap();
                for series_id in 0..8 {
                    put(
                        &mut collector,
                        true,
                        (&account, &control),
                        series_id,
                        &[b'h' - series_id as u8],
                        (0, series_id as f64),
                    )
                    .unwrap();
                }
                let outcome = crate::testing::test_storage::interrupt_after_work(
                    &account,
                    &control,
                    remaining,
                    || collector.commit_checked(&account.snapshot(), &control, &account),
                );
                if matches!(
                    outcome,
                    Err(OutputError::Interrupted(Interrupted::Cancelled))
                ) {
                    if collector
                        .result
                        .as_ref()
                        .unwrap()
                        .series
                        .iter()
                        .enumerate()
                        .any(|(index, row)| row.series_id != index)
                    {
                        interrupted_reordered += 1;
                    }
                } else {
                    outcome.unwrap();
                }
                let retry = Control::default();
                for series_id in 0..8 {
                    put(
                        &mut collector,
                        true,
                        (&account, &retry),
                        series_id,
                        b"ignored",
                        (1000, 100.0 + series_id as f64),
                    )
                    .unwrap();
                }
                finish(&mut collector, true, &account, &retry).unwrap();
                let output = collector.take().unwrap();
                for (index, row) in output.series.iter().enumerate() {
                    assert_eq!(row.series_id, 7 - index);
                    assert_eq!(row.points.len(), 2);
                    assert_eq!(float_bits(&row.points[0]), (row.series_id as f64).to_bits());
                    assert_eq!(
                        float_bits(&row.points[1]),
                        (100.0 + row.series_id as f64).to_bits()
                    );
                }
                drop((output, collector));
                assert_eq!(account.current_samples(), 0);
            }
            assert!(
                interrupted_reordered > 0,
                "must reach cancellation after an actual sort swap"
            );
        }

        #[test]
        fn direct_hit_and_absence_retain_cancelled_and_deadline_entry_checks() {
            for series_id in [0, 1] {
                for deadline in [false, true] {
                    let engine = EngineAccounting::default();
                    let account = engine.query();
                    let control = Control::default();
                    let mut collector = Collector::new(&account);
                    collector.begin(header(ValueType::Vector)).unwrap();
                    put(
                        &mut collector,
                        true,
                        (&account, &control),
                        0,
                        b"original",
                        (0, 1.0),
                    )
                    .unwrap();
                    let before = account.snapshot();
                    let mut interrupted = Control::default();
                    let expected = if deadline {
                        interrupted.deadline = Some(std::time::Instant::now());
                        Interrupted::Deadline
                    } else {
                        interrupted.cancellation.cancel();
                        Interrupted::Cancelled
                    };
                    assert!(
                        matches!(collector.begin_checked(header(ValueType::Matrix), &interrupted, &account),
                        Err(OutputError::Interrupted(error)) if error == expected)
                    );
                    assert!(
                        matches!(put(&mut collector, true, (&account, &interrupted), series_id, b"ignored", (1000, 2.0)),
                        Err(OutputError::Interrupted(error)) if error == expected)
                    );
                    assert_eq!(account.snapshot().work, before.work);
                    finish(&mut collector, true, &account, &control).unwrap();
                    let output = collector.take().unwrap();
                    assert_eq!(output.series.len(), 1);
                    assert_eq!(output.series[0].points.len(), 1);
                    assert_eq!(float_bits(&output.series[0].points[0]), 1.0f64.to_bits());
                    assert_eq!(&*output.series[0].labels.0[0].value, b"original");
                    drop((output, collector));
                    assert_eq!(account.current_samples(), 0);
                }
            }
        }
    }

    #[test]
    fn native_value_units_follow_copy_compaction_and_mutation_unwind() {
        let account = crate::base::accounting::EngineAccounting::default().query();
        let control = Control::default();
        let input = FloatHistogram {
            positive_spans: Some(vec![crate::histogram::Span {
                offset: 0,
                length: 4,
            }]),
            positive_buckets: Some(vec![1.0, 0.0, 0.0, 0.0]),
            count: 1.0,
            sum: 1.0,
            ..FloatHistogram::default()
        };
        let OwnedValue::Histogram(mut value) = OwnedValue::from_sample_checked(
            SampleValueRef::FloatHistogram(input.as_ref()),
            &control,
            &account,
        )
        .unwrap() else {
            unreachable!()
        };
        assert_eq!(account.current_samples(), 13);
        let copy = value.copy_checked(&control, &account).unwrap();
        assert_eq!(account.current_samples(), 26);
        value.compact_checked(&control, &account).unwrap();
        assert_eq!(account.current_samples(), 25);
        drop(copy);
        assert_eq!(account.current_samples(), 12);
        let outcome = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
            let mut mutation = value.mutation();
            mutation.value.positive_buckets = None;
            panic!("injected histogram mutation unwind");
        }));
        assert!(outcome.is_err());
        assert_eq!(account.current_samples(), 11);
        assert_eq!(account.snapshot().statistics.samples.peak_samples, 26);
        drop(value);
        assert_eq!(account.current_samples(), 0);
    }
    use crate::{
        base::accounting::EngineAccounting,
        histogram::{CUSTOM_BUCKETS_SCHEMA, Span},
    };

    fn label_fields(count: usize) -> Vec<(Vec<u8>, Vec<u8>)> {
        (0..count)
            .map(|index| {
                (
                    format!("k{index:02}").into_bytes(),
                    vec![index as u8, 0, 255, index as u8],
                )
            })
            .collect()
    }

    #[test]
    fn label_copies_outlive_their_source() {
        for checked in [false, true] {
            for count in [0, 1, 2, 3, 4, 8, 9, 16, 17, 32] {
                let engine = EngineAccounting::default();
                let account = engine.query();
                let control = Control::default();
                let mut source = label_fields(count);
                let expected = source.clone();
                let labels: Vec<_> = source
                    .iter()
                    .map(|(name, value)| LabelRef { name, value })
                    .collect();
                let copied = if checked {
                    OwnedLabels::copy_from_checked(&labels, &account, &control).unwrap()
                } else {
                    OwnedLabels::copy_from(&labels)
                };
                drop(labels);
                for (name, value) in &mut source {
                    name.fill(b'x');
                    value.fill(b'y');
                }
                source.clear();
                assert_eq!(copied.0.len(), count);
                for (actual, (name, value)) in copied.0.iter().zip(&expected) {
                    assert_eq!(&*actual.name, name);
                    assert_eq!(&*actual.value, value);
                }
                let observed = account.snapshot();
                assert_eq!(
                    observed.work,
                    if checked { count as u64 * 8 + 1 } else { 0 }
                );
            }
        }
    }

    #[test]
    fn bounded_filtered_label_copies_keep_single_predicate_visits_and_failure_priority() {
        for count in [0, 1, 3, 9, 17, 32] {
            for mode in 0..3 {
                let engine = EngineAccounting::default();
                let account = engine.query();
                let control = Control::default();
                let fields = label_fields(count);
                let mut source = OwnedLabels::new();
                for (name, value) in &fields {
                    source.push(name, value);
                }
                let mut visits = 0;
                let copied = source
                    .copy_filtered_checked(&account, &control, |label| {
                        let index = visits;
                        visits += 1;
                        assert_eq!(&*label.name, &fields[index].0);
                        Ok(mode == 2 || mode == 1 && index % 2 == 0)
                    })
                    .unwrap();
                let expected: Vec<_> = fields
                    .iter()
                    .enumerate()
                    .filter(|(index, _)| mode == 2 || mode == 1 && index % 2 == 0)
                    .map(|(_, field)| field)
                    .collect();
                assert_eq!(visits, count);
                assert_eq!(copied.0.len(), expected.len());
                for (actual, (name, value)) in copied.0.iter().zip(&expected) {
                    assert_eq!(&*actual.name, name);
                    assert_eq!(&*actual.value, value);
                }
                let observation = account.snapshot();
                assert_eq!(observation.work, (count + expected.len() * 7 + 1) as u64);
            }
        }
        let engine = EngineAccounting::default();
        let account = engine.query();
        let control = Control::default();
        let fields = label_fields(17);
        let labels: Vec<_> = fields
            .iter()
            .map(|(name, value)| LabelRef { name, value })
            .collect();
        let source = OwnedLabels::copy_from(&labels);
        let mut visits = 0;
        let failure = source.copy_filtered_checked(&account, &control, |_| {
            visits += 1;
            if visits == 9 {
                control.cancellation.cancel();
                Err(Interrupted::Deadline)
            } else {
                Ok(true)
            }
        });
        assert!(matches!(failure, Err(Interrupted::Deadline)));
        assert_eq!(visits, 9);
    }

    #[test]
    fn label_copy_is_interruptible_before_and_after_growth() {
        for threshold in [1, 64, 65, 68, 1092, 2116, 2118] {
            let engine = EngineAccounting::default();
            let account = engine.query();
            let control = Control::default();
            let mut fields = label_fields(9);
            fields[8].1 = vec![255; 2050];
            let labels: Vec<_> = fields
                .iter()
                .map(|(name, value)| LabelRef { name, value })
                .collect();
            let outcome = crate::testing::test_storage::interrupt_after_work(
                &account,
                &control,
                threshold,
                || OwnedLabels::copy_from_checked(&labels, &account, &control),
            );
            assert!(
                matches!(outcome, Err(Interrupted::Cancelled)),
                "{threshold}"
            );
        }
        let engine = EngineAccounting::default();
        let account = engine.query();
        let control = Control::default();
        control.cancellation.cancel();
        assert!(matches!(
            OwnedLabels::copy_from_checked(&[], &account, &control),
            Err(Interrupted::Cancelled)
        ));
    }

    #[test]
    fn collector_keeps_one_label_set_across_chunks_and_source_replacement() {
        for count in [9, 17] {
            let engine = EngineAccounting::default();
            let account = engine.query();
            let control = Control::default();
            let mut collector = Collector::new(&account);
            collector
                .begin(OutputHeader {
                    value_type: ValueType::Matrix,
                    start_ms: 0,
                    end_ms: 2000,
                    step_ms: 1000,
                })
                .unwrap();
            let mut source = label_fields(count);
            let expected = source.clone();
            for tick in 0..3 {
                let fields = if tick == 0 { &source } else { &expected };
                let labels: Vec<_> = fields
                    .iter()
                    .map(|(name, value)| LabelRef { name, value })
                    .collect();
                collector
                    .chunk_checked(
                        OutputChunk::Series {
                            series_id: 99,
                            labels: &labels,
                            points: &[SampleRef {
                                time_ms: tick * 1000,
                                start_time_ms: 0,
                                value: SampleValueRef::Float(tick as f64 + 1.0),
                            }],
                        },
                        &control,
                        &account,
                    )
                    .unwrap();
                drop(labels);
                if tick == 0 {
                    for (name, value) in &mut source {
                        name.fill(b'x');
                        value.fill(b'y');
                    }
                    source.clear();
                }
            }
            collector
                .commit_checked(&account.snapshot(), &control, &account)
                .unwrap();
            let result = collector.take().unwrap();
            assert_eq!(result.series.len(), 1);
            let row = &result.series[0];
            assert_eq!(row.series_id, 99);
            assert_eq!(row.labels.0.len(), count);
            for (actual, (name, value)) in row.labels.0.iter().zip(&expected) {
                assert_eq!(&*actual.name, name);
                assert_eq!(&*actual.value, value);
            }
            assert_eq!(row.points.len(), 3);
            for (tick, point) in row.points.iter().enumerate() {
                assert_eq!(point.time_ms, tick as i64 * 1000);
                let OwnedValue::Float(value) = point.value else {
                    panic!("float result")
                };
                assert_eq!(value.to_bits(), (tick as f64 + 1.0).to_bits());
            }
        }
    }

    #[test]
    fn compact_label_mutations_restore_ordinary_geometric_capacity_and_overlap() {
        for count in [0, 1, 2, 3, 4, 5, 8, 9, 16, 17, 32] {
            for set in [false, true] {
                let engine = EngineAccounting::default();
                let account = engine.query();
                let control = Control::default();
                let fields = label_fields(count);
                let labels: Vec<_> = fields
                    .iter()
                    .map(|(name, value)| LabelRef { name, value })
                    .collect();
                let mut copied = OwnedLabels::copy_from(&labels);
                for index in 0..count + 6 {
                    let name = format!("z{index:02}");
                    if set {
                        copied
                            .set(name.as_bytes(), b"x", &account, &control)
                            .unwrap();
                    } else {
                        copied.push(name.as_bytes(), b"x");
                    }
                    assert_eq!(
                        copied.0.capacity(),
                        (count + index + 1).next_power_of_two().max(4)
                    );
                    assert_eq!(&*copied.0[count + index].name, name.as_bytes());
                    assert_eq!(&*copied.0[count + index].value, b"x");
                }
                for (actual, (name, value)) in copied.0.iter().zip(&fields) {
                    assert_eq!(&*actual.name, name);
                    assert_eq!(&*actual.value, value);
                }
                drop(copied);
                let mut ordinary = OwnedLabels::new();
                let mut untracked = OwnedLabels(Vec::default());
                let mut plain = Vec::new();
                for index in 0..33 {
                    ordinary.push(b"k", b"v");
                    untracked.push(b"k", b"v");
                    plain.push(OwnedLabel {
                        name: Vec::default(),
                        value: Vec::default(),
                    });
                    assert_eq!(
                        ordinary.0.capacity(),
                        (index + 1_usize).next_power_of_two().max(4)
                    );
                    assert_eq!(untracked.0.capacity(), plain.capacity());
                }
            }
        }
        let fields = label_fields(17);
        let labels: Vec<_> = fields
            .iter()
            .map(|(name, value)| LabelRef { name, value })
            .collect();
        let mut copied = OwnedLabels::copy_from(&labels);
        copied.push(b"z", b"x");
    }

    #[test]
    fn compact_label_insertion_keeps_the_existing_post_value_cancellation_phase() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let control = Control::default();
        let fields = label_fields(9);
        let labels: Vec<_> = fields
            .iter()
            .map(|(name, value)| LabelRef { name, value })
            .collect();
        let mut copied = OwnedLabels::copy_from(&labels);
        let work = account.snapshot().work;
        assert_eq!(copied.position(b"a", &account, &control).unwrap(), Err(0));
        let lookup_work = account.snapshot().work - work;
        let value = vec![255; 2050];
        let outcome = crate::testing::test_storage::interrupt_after_work(
            &account,
            &control,
            lookup_work + 1 + value.len() as u64,
            || copied.set(b"a", &value, &account, &control),
        );
        assert_eq!(outcome, Err(Interrupted::Cancelled));
        assert_eq!(copied.0.len(), 10);
        assert_eq!(&*copied.0[9].name, b"a");
        assert_eq!(&*copied.0[9].value, &value);
        for (actual, (name, value)) in copied.0.iter().zip(&fields) {
            assert_eq!(&*actual.name, name);
            assert_eq!(&*actual.value, value);
        }
        assert_eq!(copied.0.capacity(), 16);
    }

    #[test]
    fn checked_label_lookup_observes_long_names_and_empty_interruptions() {
        for length in [8192, 16_384] {
            let engine = EngineAccounting::default();
            let account = engine.query();
            let control = Control::default();
            let name = vec![b'a'; length];
            let mut labels = OwnedLabels::new();
            labels.push(&name, b"value");
            let result = crate::testing::test_storage::interrupt_during(&account, &control, || {
                labels.position(&name, &account, &control)
            });
            assert_eq!(result, Err(Interrupted::Cancelled));
        }
        let account = EngineAccounting::default().query();
        let labels = OwnedLabels::new();
        for deadline in [false, true] {
            let mut control = Control::default();
            if deadline {
                control.deadline = Some(std::time::Instant::now());
            } else {
                control.cancellation.cancel();
            }
            assert_eq!(
                labels.position(b"a", &account, &control),
                Err(if deadline {
                    Interrupted::Deadline
                } else {
                    Interrupted::Cancelled
                })
            );
        }
    }

    #[test]
    fn checked_label_set_preserves_order_and_replacement_and_removal() {
        let account = EngineAccounting::default().query();
        let control = Control::default();
        let mut labels = OwnedLabels::new();
        for name in [b"d", b"f"] {
            labels.push(name, b"old");
        }
        for (name, value) in [
            (b"b".as_slice(), b"new".as_slice()),
            (b"e", b"new"),
            (b"g", b"new"),
            (b"e", b"updated"),
            (b"f", b""),
            (b"z", b""),
        ] {
            labels.set(name, value, &account, &control).unwrap();
        }
        assert_eq!(
            labels
                .0
                .iter()
                .map(|label| (&*label.name, &*label.value))
                .collect::<Vec<_>>(),
            [
                (b"b".as_slice(), b"new".as_slice()),
                (b"d", b"old"),
                (b"e", b"updated"),
                (b"g", b"new"),
            ]
        );
    }

    #[test]
    fn checked_label_set_interrupts_insertion_and_removal_moves() {
        for insert in [false, true] {
            let engine = EngineAccounting::default();
            let account = engine.query();
            let control = Control::default();
            let mut labels = OwnedLabels::new();
            for index in 0..10_000 {
                labels.push(format!("label_{index:05}").as_bytes(), b"value");
            }
            let result = crate::testing::test_storage::interrupt_during(&account, &control, || {
                if insert {
                    labels.set(b"a", b"value", &account, &control)
                } else {
                    labels.set(b"label_00000", b"", &account, &control)
                }
            });
            assert_eq!(result, Err(Interrupted::Cancelled));
            assert_eq!(labels.0.len(), if insert { 10_001 } else { 10_000 });
            assert!(account.snapshot().work >= 8192);
        }
    }

    #[test]
    fn checked_retention_interrupts_selection_and_swaps() {
        for (count, keep, phase) in [
            (10_000, false, "selection"),
            (10_000, true, "swaps"),
            (6_000, false, "release"),
        ] {
            let engine = crate::base::accounting::EngineAccounting::default();
            let account = engine.query();
            let control = Control::default();
            let mut labels = OwnedLabels::new();
            for index in 0..count {
                labels.push(format!("label_{index:05}").as_bytes(), b"value");
            }
            let mut visited = 0;
            let result = crate::testing::test_storage::interrupt_during(&account, &control, || {
                labels.retain_labels_checked(&account, &control, |_| {
                    visited += 1;
                    Ok::<_, Interrupted>(keep)
                })
            });
            assert_eq!(result, Err(Interrupted::Cancelled), "{phase}");
            if phase == "release" {
                assert_eq!(visited, count);
                assert!(!labels.0.is_empty() && labels.0.len() < count);
            } else {
                assert!(visited > 0 && visited < count);
            }
        }
    }

    #[test]
    fn checked_retention_preserves_order_and_checks_empty_entry_and_deadlines() {
        let account = crate::base::accounting::EngineAccounting::default().query();
        let mut labels = OwnedLabels::new();
        for name in [b"a", b"b", b"c", b"d", b"e"] {
            labels.push(name, b"value");
        }
        labels
            .retain_labels_checked(&account, &Control::default(), |label| {
                Ok::<_, Interrupted>(label.name[0] == b'b' || label.name[0] == b'e')
            })
            .unwrap();
        assert_eq!(
            labels
                .0
                .iter()
                .map(|label| &*label.name)
                .collect::<Vec<_>>(),
            [b"b", b"e"]
        );
        drop(labels);
        let mut empty = OwnedLabels::new();
        for deadline in [false, true] {
            let mut control = Control::default();
            if deadline {
                control.deadline = Some(std::time::Instant::now());
            } else {
                control.cancellation.cancel();
            }
            let result = empty.retain_labels_checked(&account, &control, |_| {
                panic!("empty labels do not invoke the predicate")
            });
            assert_eq!(
                result,
                Err(if deadline {
                    Interrupted::Deadline
                } else {
                    Interrupted::Cancelled
                })
            );
        }
    }
    #[test]
    fn collected_equal_label_rows_keep_source_sort_provenance_in_both_entry_points() {
        for checked in [false, true] {
            let engine = EngineAccounting::default();
            let account = engine.query();
            let control = Control::default();
            let mut collector = Collector::new(&account);
            collector
                .begin(OutputHeader {
                    value_type: ValueType::Matrix,
                    start_ms: 0,
                    end_ms: 0,
                    step_ms: 1000,
                })
                .unwrap();
            for series_id in [1, 2] {
                collector
                    .chunk(OutputChunk::Series {
                        series_id,
                        labels: &[],
                        points: &[SampleRef {
                            time_ms: 0,
                            start_time_ms: 0,
                            value: SampleValueRef::Float(series_id as f64),
                        }],
                    })
                    .unwrap();
            }
            if checked {
                collector
                    .commit_checked(&account.snapshot(), &control, &account)
                    .unwrap();
            } else {
                collector.commit(&account.snapshot()).unwrap();
            }
            let result = collector.take().unwrap();
            assert_eq!(
                result
                    .series
                    .iter()
                    .map(|row| row.series_id)
                    .collect::<Vec<_>>(),
                [1, 2]
            );
        }
    }

    fn histogram(schema: i32, buckets: &[f64], bounds: Option<&[f64]>) -> FloatHistogram {
        FloatHistogram {
            schema,
            count: buckets.iter().sum(),
            sum: 5.0,
            positive_spans: Some(vec![Span {
                offset: 0,
                length: buckets.len() as u32,
            }]),
            positive_buckets: Some(buckets.to_vec()),
            custom_values: bounds.map(|bounds| bounds.to_vec().into()),
            ..FloatHistogram::default()
        }
    }
    fn own(histogram: &FloatHistogram) -> OwnedHistogram {
        let OwnedValue::Histogram(owned) = OwnedValue::copy_from(
            SampleValueRef::FloatHistogram(histogram.as_ref()),
            &EngineAccounting::default().query(),
        ) else {
            unreachable!()
        };
        owned
    }

    #[test]
    fn checked_native_copy_and_overflow_scan_are_interruptible() {
        for copy in [true, false] {
            let engine = EngineAccounting::default();
            let account = engine.query();
            let control = Control::default();
            let source = histogram(0, &vec![1.0; 16_384], None);
            let value = own(&source);
            let result = crate::testing::test_storage::interrupt_during(&account, &control, || {
                if copy {
                    value.copy_checked(&control, &account).map(drop)
                } else {
                    value.has_overflow_checked(&control, &account).map(|_| ())
                }
            });
            assert_eq!(result, Err(Interrupted::Cancelled));
        }
    }

    #[test]
    fn checked_kahan_restores_the_compensation_box_after_interrupted_reduction_or_merge() {
        for (schema, length, other_schema, other_length) in
            [(0, 16_384, 0, 16_384), (2, 16_384, 0, 1), (0, 1, 2, 16_384)]
        {
            let engine = EngineAccounting::default();
            let account = engine.query();
            let control = Control::default();
            let source = histogram(schema, &vec![1.0; length], None);
            let operand = histogram(other_schema, &vec![1.0; other_length], None);
            let mut sum = own(&source);
            let mut correction = None;
            sum.kahan_add(source.as_ref(), &mut correction).unwrap();
            let pointer = &*correction.as_ref().unwrap().payload as *const HistogramPayload;
            let result = crate::testing::test_storage::interrupt_during(&account, &control, || {
                sum.kahan_add_checked(operand.as_ref(), &mut correction, &control, &account)
            });
            assert!(matches!(
                result,
                Err(
                    crate::histogram::work::HistogramEvaluationError::Interrupted(
                        Interrupted::Cancelled
                    )
                )
            ));
            assert_eq!(
                &*correction.as_ref().unwrap().payload as *const HistogramPayload,
                pointer
            );
        }
    }

    #[test]
    fn checked_collector_interrupts_copy_lookup_and_final_comparison_work() {
        use crate::testing::test_storage::interrupt_during;
        for operation in [
            "string",
            "name",
            "value",
            "points",
            "buckets",
            "bounds",
            "lookup",
            "comparison",
        ] {
            let engine = EngineAccounting::default();
            let account = engine.query();
            let control = Control::default();
            let mut collector = Collector::new(&account);
            collector
                .begin(OutputHeader {
                    value_type: if operation == "comparison" {
                        ValueType::Matrix
                    } else {
                        ValueType::Vector
                    },
                    start_ms: 0,
                    end_ms: 0,
                    step_ms: 0,
                })
                .unwrap();
            let bytes = vec![b'a'; 32_768];
            let buckets = vec![1.0; 16_384];
            let points = vec![
                SampleRef {
                    time_ms: 0,
                    start_time_ms: 0,
                    value: SampleValueRef::Float(1.0)
                };
                9000
            ];
            let histogram = FloatHistogram {
                schema: if operation == "bounds" {
                    CUSTOM_BUCKETS_SCHEMA
                } else {
                    0
                },
                positive_buckets: (operation == "buckets").then(|| buckets.clone()),
                custom_values: (operation == "bounds").then(|| buckets.clone().into()),
                ..FloatHistogram::default()
            };
            if operation == "lookup" {
                // A nonpositional chunk keeps this fixture on its long lookup path.
                collector
                    .chunk(OutputChunk::Series {
                        series_id: usize::MAX,
                        labels: &[],
                        points: &[],
                    })
                    .unwrap();
                let result = collector.result.as_mut().unwrap();
                for series_id in 0..9000 {
                    result.series.push(ResultSeries {
                        series_id,
                        labels: OwnedLabels::new(),
                        points: Vec::new(),
                    });
                }
            } else if operation == "comparison" {
                for (series_id, value) in [b"a".as_slice(), b"b"].into_iter().enumerate() {
                    collector
                        .chunk(OutputChunk::Series {
                            series_id,
                            labels: &[LabelRef {
                                name: &bytes,
                                value,
                            }],
                            points: &[],
                        })
                        .unwrap();
                }
            }
            let labels = [LabelRef {
                name: if operation == "name" {
                    &bytes
                } else {
                    b"label"
                },
                value: if operation == "value" {
                    &bytes
                } else {
                    b"value"
                },
            }];
            let histogram_point = [SampleRef {
                time_ms: 0,
                start_time_ms: 0,
                value: SampleValueRef::FloatHistogram(histogram.as_ref()),
            }];
            let outcome = interrupt_during(&account, &control, || {
                if operation == "comparison" {
                    collector.commit_checked(&account.snapshot(), &control, &account)
                } else {
                    let chunk = if operation == "string" {
                        OutputChunk::String {
                            time_ms: 0,
                            value: &bytes,
                        }
                    } else {
                        OutputChunk::Series {
                            series_id: if operation == "lookup" { 9000 } else { 0 },
                            labels: &labels,
                            points: if operation == "points" {
                                &points
                            } else if operation == "buckets" || operation == "bounds" {
                                &histogram_point
                            } else {
                                &[]
                            },
                        }
                    };
                    collector.chunk_checked(chunk, &control, &account)
                }
            });
            assert!(
                matches!(
                    outcome,
                    Err(OutputError::Interrupted(Interrupted::Cancelled))
                ),
                "{operation}: {outcome:?}"
            );
            assert!(collector.take().is_none());
            assert!(account.snapshot().work >= 8192, "{operation}");
            collector.abort();
        }
    }

    #[test]
    fn checked_native_result_copy_preserves_bits_and_present_empty_fields() {
        for schema in [0, CUSTOM_BUCKETS_SCHEMA] {
            let engine = EngineAccounting::default();
            let account = engine.query();
            let control = Control::default();
            let source = FloatHistogram {
                reset_hint: crate::histogram::GAUGE,
                schema,
                zero_threshold: -0.0,
                zero_count: f64::from_bits(0x7ff8_0000_0000_0123),
                count: f64::NEG_INFINITY,
                sum: f64::from_bits(0xfff8_0000_0000_0456),
                positive_spans: Some(Vec::new()),
                negative_spans: None,
                positive_buckets: None,
                negative_buckets: Some(Vec::new()),
                custom_values: Some(Vec::new().into()),
            };
            let mut collector = Collector::new(&account);
            collector
                .begin_checked(
                    OutputHeader {
                        value_type: ValueType::Vector,
                        start_ms: 0,
                        end_ms: 0,
                        step_ms: 0,
                    },
                    &control,
                    &account,
                )
                .unwrap();
            collector
                .chunk_checked(
                    OutputChunk::Series {
                        series_id: 17,
                        labels: &[],
                        points: &[SampleRef {
                            time_ms: 0,
                            start_time_ms: 0,
                            value: SampleValueRef::FloatHistogram(source.as_ref()),
                        }],
                    },
                    &control,
                    &account,
                )
                .unwrap();
            collector
                .commit_checked(&account.snapshot(), &control, &account)
                .unwrap();
            let result = collector.take().unwrap();
            drop((source, collector));
            let SampleValueRef::FloatHistogram(value) = result.series[0].points[0].value.as_ref()
            else {
                panic!("native result");
            };
            assert_eq!(result.series[0].series_id, 17);
            assert_eq!(
                (value.reset_hint, value.schema),
                (crate::histogram::GAUGE, schema)
            );
            assert_eq!(value.zero_threshold.to_bits(), (-0.0f64).to_bits());
            assert_eq!(value.zero_count.to_bits(), 0x7ff8_0000_0000_0123);
            assert_eq!(value.count.to_bits(), f64::NEG_INFINITY.to_bits());
            assert_eq!(value.sum.to_bits(), 0xfff8_0000_0000_0456);
            assert_eq!(value.positive_spans, Some(&[][..]));
            assert_eq!(value.negative_spans, None);
            assert_eq!(value.positive_buckets, None);
            assert_eq!(value.negative_buckets, Some(&[][..]));
            assert_eq!(value.custom_values, Some(&[][..]));
            assert!(!control.cancellation.cancelled());
        }
    }

    #[test]
    fn collected_native_results_preserve_transformed_fields_after_source_release() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let mut value = own(&histogram(CUSTOM_BUCKETS_SCHEMA, &[1.0, 2.0], Some(&[1.0])));
        value.div(0.0);
        let zero_bits = value.as_ref().zero_count.to_bits();
        assert!(value.as_ref().zero_count.is_nan());
        let mut collector = Collector::new(&account);
        collector
            .begin(OutputHeader {
                value_type: ValueType::Vector,
                start_ms: 1000,
                end_ms: 1000,
                step_ms: 0,
            })
            .unwrap();
        collector
            .chunk(OutputChunk::Series {
                series_id: 7,
                labels: &[],
                points: &[SampleRef {
                    time_ms: 1000,
                    start_time_ms: 0,
                    value: SampleValueRef::FloatHistogram(value.as_ref()),
                }],
            })
            .unwrap();
        collector.commit(&account.snapshot()).unwrap();
        drop(value);
        let result = collector.take().unwrap();
        drop(collector);
        drop(account);
        let OwnedValue::Histogram(value) = &result.series[0].points[0].value else {
            unreachable!()
        };
        let value = value.as_ref();
        assert_eq!(value.zero_count.to_bits(), zero_bits);
        assert_eq!(value.count, f64::INFINITY);
        assert_eq!(value.sum, f64::INFINITY);
        assert!(value.positive_spans.is_none());
        assert!(value.positive_buckets.is_none());
        assert_eq!(value.custom_values, Some(&[1.0][..]));
    }

    #[test]
    fn native_maps_are_interruptible() {
        use crate::storage::{Control, Interrupted};
        let engine = EngineAccounting::default();
        let account = engine.query();
        for operation in 0..3 {
            let control = Control::default();
            let mut value = own(&histogram(0, &[0.0, 1.0, 0.0, 2.0, 0.0], None));
            let mut polls = 0;
            let mut poll = |work| {
                polls += 1;
                account.work(work as u64);
                if polls == 4 {
                    control.cancellation.cancel();
                }
                control.check()
            };
            let payload = &mut *value.payload;
            let outcome = match operation {
                0 => payload.value.mul_with(2.0, || poll(1)),
                1 => payload.value.div_with(2.0, || poll(1)),
                _ => payload.value.compact_with(0, poll),
            };
            assert_eq!(outcome, Err(Interrupted::Cancelled));
            assert_eq!(polls, 4);
        }
        assert!(account.snapshot().work >= 12);
    }

    #[test]
    fn float_output_slots_remain_compact() {
        assert_eq!(size_of::<OwnedHistogram>(), size_of::<usize>());
        assert!(size_of::<OwnedValue>() <= 16);
        assert!(size_of::<OutputPoint>() <= 24);
    }

    #[test]
    fn scalar_native_sum_keeps_its_compensation() {
        let operand = FloatHistogram {
            count: 1.0,
            sum: 2.0,
            ..FloatHistogram::default()
        };
        let mut sum = own(&operand);
        let mut correction = None;
        for _ in 0..1024 {
            sum.kahan_add(operand.as_ref(), &mut correction).unwrap();
        }
        assert_eq!((sum.as_ref().count, sum.as_ref().sum), (1025.0, 2050.0));
    }

    #[test]
    fn incompatible_input_preserves_the_compensation() {
        let operand = histogram(0, &[1.0], None);
        let mut sum = own(&operand);
        let mut correction = None;
        sum.kahan_add(operand.as_ref(), &mut correction).unwrap();
        let custom = histogram(CUSTOM_BUCKETS_SCHEMA, &[1.0, 2.0], Some(&[1.0]));
        assert_eq!(
            sum.kahan_add(custom.as_ref(), &mut correction),
            Err(crate::histogram::HistogramError::IncompatibleSchema)
        );
        assert_eq!(sum.as_ref().positive_buckets, Some(&[2.0][..]));
        assert_eq!(
            correction.as_ref().unwrap().as_ref().positive_buckets,
            Some(&[0.0][..])
        );
    }

    #[test]
    fn mutable_copies_are_independent_and_share_their_bounds() {
        for drop_original_first in [false, true] {
            let engine = EngineAccounting::default();
            let account = engine.query();
            let source = histogram(CUSTOM_BUCKETS_SCHEMA, &[1.0, 2.0, 3.0], Some(&[1.0, 2.0]));
            let original = own(&source);
            let mut copy = original.copy();
            let bounds = original.payload.value.custom_values.as_ref().unwrap();
            assert!(bounds.same_allocation(copy.payload.value.custom_values.as_ref().unwrap()));
            copy.payload.value.positive_buckets.as_mut().unwrap()[0] = 7.0;
            assert_eq!(
                original.as_ref().positive_buckets,
                Some(&[1.0, 2.0, 3.0][..])
            );
            let remaining = if drop_original_first {
                drop(original);
                copy
            } else {
                drop(copy);
                original
            };
            drop(account);
            drop(source);
            assert_eq!(remaining.as_ref().custom_values, Some(&[1.0, 2.0][..]));
        }
    }

    #[test]
    fn an_empty_histogram_accepts_a_new_sum_and_compensation() {
        let mut sum = own(&FloatHistogram::default());
        let operand = histogram(0, &[1.0, 2.0, 3.0], None);
        let mut correction = None;
        sum.kahan_add(operand.as_ref(), &mut correction).unwrap();
        assert!(correction.is_some());
        assert_eq!(sum.as_ref().positive_buckets, Some(&[1.0, 2.0, 3.0][..]));
    }

    #[test]
    fn ordinary_custom_add_observes_intersection_and_temporary_compensation() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let source = histogram(CUSTOM_BUCKETS_SCHEMA, &[1.0, 2.0, 3.0], Some(&[1.0, 2.0]));
        let operand = histogram(CUSTOM_BUCKETS_SCHEMA, &[1.0, 2.0, 3.0], Some(&[2.0, 3.0]));
        let mut sum = own(&source);
        let flags = sum
            .arithmetic_checked(operand.as_ref(), false, &Control::default(), &account)
            .unwrap();
        assert!(flags.nhcb_bounds_reconciled);
        assert_eq!(sum.as_ref().custom_values, Some(&[2.0][..]));
        assert_eq!(sum.as_ref().positive_buckets, Some(&[4.0, 8.0][..]));
    }
}
