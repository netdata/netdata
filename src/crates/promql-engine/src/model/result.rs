// SPDX-License-Identifier: GPL-3.0-or-later
//! Borrowed provisional output and an independently owned convenience collector.
use crate::{
    base::accounting::{QueryAccounting, QueryObservations},
    base::statistics::OwnedSamples,
    eval::execution::ExecutionError,
    frontend::ast::ValueType,
    histogram::FloatHistogram,
    histogram::work::HistogramWork,
    model::annotations::Annotations,
    model::value::{SampleRef, SampleValueRef},
    plan::rules::EvaluationError,
    storage::{LabelRef, LabelsRef},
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
) -> Result<usize, usize> {
    let (mut left, mut right) = (0, labels.label_count());
    while left < right {
        let middle = left + (right - left) / 2;
        account.work(1);
        match crate::model::label_sets::compare(labels.label_at(middle).name, name, account) {
            std::cmp::Ordering::Less => left = middle + 1,
            std::cmp::Ordering::Greater => right = middle,
            std::cmp::Ordering::Equal => {
                return Ok(middle);
            }
        }
    }
    Err(left)
}

/// Labels in the order of their unique names. No label has an empty value, so the code that reads a set does not look
/// for one: `accept_labels` (`storage/bounded.rs`) drops such a label from every series, and `set` deletes the label
/// that it would leave without a value. Only `signature` in `functions/info` pushes one, into a key.
#[derive(Debug)]
pub struct OwnedLabels(pub Vec<OwnedLabel>);

pub(crate) fn append_bytes_checked(target: &mut Vec<u8>, bytes: &[u8], account: &QueryAccounting) {
    HistogramWork::new(account).extend(target, bytes)
}

fn copy_label_with(label: LabelRef<'_>, work: HistogramWork<'_>) -> OwnedLabel {
    debug_assert!(!label.value.is_empty(), "a label without a value");
    let mut name = Vec::with_capacity(label.name.len());
    let mut value = Vec::with_capacity(label.value.len());
    work.extend(&mut name, label.name);
    work.extend(&mut value, label.value);
    OwnedLabel { name, value }
}

impl OwnedLabels {
    pub fn new() -> Self {
        Self(Vec::new())
    }

    #[cfg(test)]
    pub fn copy_from(labels: LabelsRef<'_>) -> Self {
        Self::copy_labels_with(labels.iter().copied(), HistogramWork::default())
    }

    pub(crate) fn copy_from_checked(labels: LabelsRef<'_>, account: &QueryAccounting) -> Self {
        Self::copy_labels_with(labels.iter().copied(), HistogramWork::new(account))
    }

    fn copy_labels_with<'a>(
        labels: impl ExactSizeIterator<Item = LabelRef<'a>>,
        work: HistogramWork<'_>,
    ) -> Self {
        let mut result = Self::new();
        for label in labels {
            work.step(1);
            result.0.push(copy_label_with(label, work));
        }
        work.step(1);
        result
    }

    pub(crate) fn copy_filtered_checked(
        &self,
        account: &QueryAccounting,
        mut keep: impl FnMut(&OwnedLabel) -> bool,
    ) -> Self {
        let work = HistogramWork::new(account);
        let mut result = Self::new();
        for label in &*self.0 {
            work.step(1);
            if keep(label) {
                result.0.push(copy_label_with(
                    LabelRef {
                        name: &label.name,
                        value: &label.value,
                    },
                    work,
                ));
            }
        }
        work.step(1);
        result
    }

    #[cfg(test)]
    pub fn push(&mut self, name: &[u8], value: &[u8]) {
        let label = copy_label_with(LabelRef { name, value }, HistogramWork::default());
        self.0.push(label);
    }

    pub(crate) fn copy_checked(&self, account: &QueryAccounting) -> Self {
        Self::copy_labels_with(
            self.0.iter().map(|label| LabelRef {
                name: &label.name,
                value: &label.value,
            }),
            HistogramWork::new(account),
        )
    }

    pub(crate) fn position(&self, name: &[u8], account: &QueryAccounting) -> Result<usize, usize> {
        label_position(self, name, account)
    }

    pub(crate) fn get_checked(&self, name: &[u8], account: &QueryAccounting) -> &[u8] {
        self.position(name, account)
            .map_or(&b""[..], |position| &self.0[position].value)
    }

    pub(crate) fn set(&mut self, name: &[u8], value: &[u8], account: &QueryAccounting) {
        let position = self.position(name, account);
        if value.is_empty() {
            if let Ok(position) = position {
                for next in position..self.0.len() - 1 {
                    account.work(1);
                    self.0.swap(next, next + 1);
                }
                account.work(1);
                drop(self.0.pop());
            }
        } else {
            match position {
                Ok(position) => {
                    self.0[position].value.clear();
                    append_bytes_checked(&mut self.0[position].value, value, account);
                }
                Err(position) => {
                    let mut owned_name = Vec::new();
                    let mut owned_value = Vec::new();
                    append_bytes_checked(&mut owned_name, name, account);
                    append_bytes_checked(&mut owned_value, value, account);
                    self.0.push(OwnedLabel {
                        name: owned_name,
                        value: owned_value,
                    });
                    for next in (position + 1..self.0.len()).rev() {
                        account.work(1);
                        self.0.swap(next - 1, next);
                    }
                }
            }
        }
    }

    /// For a reader that counts what it does with the labels.
    pub(crate) fn views(&self) -> Vec<LabelRef<'_>> {
        (0..self.label_count())
            .map(|index| self.label_at(index))
            .collect()
    }

    pub(crate) fn views_checked<'a>(&'a self, account: &QueryAccounting) -> Vec<LabelRef<'a>> {
        let mut result = Vec::new();
        for label in &*self.0 {
            account.work(1);
            result.push(LabelRef {
                name: &label.name,
                value: &label.value,
            });
        }
        result
    }

    pub(crate) fn same(&self, other: &(impl LabelSet + ?Sized)) -> bool {
        self.label_count() == other.label_count()
            && (0..self.label_count()).all(|index| self.label_at(index) == other.label_at(index))
    }

    pub(crate) fn compare_checked(
        &self,
        other: &Self,
        account: &QueryAccounting,
    ) -> std::cmp::Ordering {
        for (left, right) in self.0.iter().zip(other.0.iter()) {
            for (left, right) in [(&left.name, &right.name), (&left.value, &right.value)] {
                let order = crate::model::label_sets::compare(left, right, account);
                if !order.is_eq() {
                    return order;
                }
            }
        }
        self.0.len().cmp(&other.0.len())
    }

    pub(crate) fn retain_labels_checked(
        &mut self,
        account: &QueryAccounting,
        mut keep: impl FnMut(&OwnedLabel) -> bool,
    ) {
        account.work(1);
        let mut index = 0;
        for next in 0..self.0.len() {
            account.work(1);
            if keep(&self.0[next]) {
                account.work(1);
                self.0.swap(index, next);
                index += 1;
            }
        }
        account.work((self.0.len() - index) as u64 + 1);
        self.0.truncate(index);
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

    /// As [`ValueParts::hand_over`](crate::base::statistics::ValueParts::hand_over).
    pub(crate) fn hand_over(&mut self) {
        self.payload.samples.resize(0);
    }

    fn mutation(&mut self) -> HistogramMutation<'_> {
        HistogramMutation(&mut self.payload)
    }

    pub(crate) fn copy_from_sample_with(
        &mut self,
        source: SampleValueRef<'_>,
        work: HistogramWork<'_>,
    ) {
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
    ) {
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

    pub(crate) fn copy_to_schema_checked(
        &self,
        schema: i32,
        account: &QueryAccounting,
    ) -> Result<Self, crate::histogram::work::HistogramEvaluationError> {
        let value = self
            .as_ref()
            .copy_to_schema_with(schema, crate::histogram::work::HistogramWork::new(account))?;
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

    #[cfg(test)]
    pub(crate) fn copy(&self) -> Self {
        let account = crate::base::accounting::QueryAccounting::default();
        self.copy_with(HistogramWork::new(&account))
    }

    #[cfg(test)]
    pub(crate) fn copy_checked(&self, account: &QueryAccounting) -> Self {
        self.copy_with(HistogramWork::new(account))
    }

    pub(crate) fn has_overflow_with(&self, work: HistogramWork<'_>) -> bool {
        self.as_ref().has_overflow_with(work)
    }

    pub(crate) fn copy_with(&self, work: HistogramWork<'_>) -> Self {
        Self::new(self.payload.value.copy_with(work), work.account())
    }

    pub(crate) fn normalize_copy_fields(&mut self) {
        self.mutation().value.normalize_copy_fields();
    }

    pub(crate) fn mul_with_work(&mut self, factor: f64, work: HistogramWork<'_>) {
        self.payload.value.mul_with(factor, work)
    }

    pub(crate) fn div_with_work(&mut self, divisor: f64, work: HistogramWork<'_>) {
        self.payload.value.div_with(divisor, work)
    }

    pub(crate) fn compact_checked(&mut self, account: &QueryAccounting) {
        let mut mutation = self.mutation();
        let payload = &mut *mutation;
        payload.value.compact_with(0, HistogramWork::new(account))
    }

    pub(crate) fn set_reset_hint(&mut self, hint: u8) {
        self.payload.value.reset_hint = hint;
    }

    pub(crate) fn trim_checked(
        &mut self,
        threshold: f64,
        upper: bool,
        account: &QueryAccounting,
    ) -> Result<(), crate::storage::StorageError> {
        let mut mutation = self.mutation();
        let payload = &mut *mutation;
        payload.value.trim_buckets_with(
            threshold,
            upper,
            crate::histogram::work::HistogramWork::new(account),
        )?;
        Ok(())
    }

    #[cfg(test)]
    pub(crate) fn kahan_add(
        &mut self,
        other: crate::histogram::FloatHistogramRef<'_>,
        correction: &mut Option<Self>,
    ) -> Result<crate::histogram::HistogramArithmetic, crate::histogram::HistogramError> {
        let account = crate::base::accounting::QueryAccounting::default();
        self.kahan_add_with(other, correction, HistogramWork::new(&account))
            .map_err(crate::histogram::work::HistogramEvaluationError::arithmetic)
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
        Self::copy_from_checked(value, account)
    }

    #[cfg(test)]
    pub(crate) fn copy_from_checked(value: SampleValueRef<'_>, account: &QueryAccounting) -> Self {
        Self::copy_from_with(value, crate::histogram::work::HistogramWork::new(account))
    }

    pub fn copy_from_with(
        value: SampleValueRef<'_>,
        work: crate::histogram::work::HistogramWork<'_>,
    ) -> Self {
        if let SampleValueRef::Float(value) = value {
            work.step(1);
            return Self::Float(value);
        }
        work.step(1);
        let value = match value {
            SampleValueRef::Float(_) => unreachable!(),
            SampleValueRef::IntegerHistogram(value) => value.to_float_with(work),
            SampleValueRef::FloatHistogram(value) => value.to_owned_with(work),
        };
        Self::Histogram(OwnedHistogram::new(value, work.account()))
    }

    pub(crate) fn from_sample_with(value: SampleValueRef<'_>, work: HistogramWork<'_>) -> Self {
        let SampleValueRef::FloatHistogram(histogram) = value else {
            return Self::copy_from_with(value, work);
        };
        Self::Histogram(OwnedHistogram::new(
            histogram.to_owned_fields_with(work),
            work.account(),
        ))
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
        /// Can be empty from the second chunk of a series on.
        labels: LabelsRef<'a>,
        points: &'a [SampleRef<'a>],
    },
}

/// Takes the result of a query while the engine evaluates it. A query that fails is not committed.
pub trait OutputSink {
    fn begin(&mut self, header: OutputHeader);

    fn chunk(&mut self, chunk: OutputChunk<'_>) -> Result<(), ExecutionError>;

    /// The final labels of the series `source`, and the first series that has them. They come after all chunks, in the
    /// order of the IDs, when a later step could still change a name (delayed name removal).
    fn final_identity(
        &mut self,
        source: usize,
        canonical: usize,
        labels: LabelsRef<'_>,
    ) -> Result<(), ExecutionError>;

    fn commit(&mut self, observations: &QueryObservations) -> Result<(), ExecutionError>;
}

/// Two series that become one have a value at the same time.
pub fn duplicate_series() -> ExecutionError {
    EvaluationError::Invalid(crate::histogram::call::DUPLICATE_LABELSET).into()
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn native_value_units_follow_copy_compaction_and_mutation_unwind() {
        let account = crate::base::accounting::QueryAccounting::default();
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
        let OwnedValue::Histogram(mut value) = OwnedValue::from_sample_with(
            SampleValueRef::FloatHistogram(input.as_ref()),
            HistogramWork::new(&account),
        ) else {
            unreachable!()
        };
        assert_eq!(account.current_samples(), 13);
        let copy = value.copy_checked(&account);
        assert_eq!(account.current_samples(), 26);
        value.compact_checked(&account);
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
        base::accounting::QueryAccounting,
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
                let account = QueryAccounting::default();
                let mut source = label_fields(count);
                let expected = source.clone();
                let labels: Vec<_> = source
                    .iter()
                    .map(|(name, value)| LabelRef { name, value })
                    .collect();
                let copied = if checked {
                    OwnedLabels::copy_from_checked(&labels, &account)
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
    fn filtered_label_copies_visit_each_label_once() {
        for count in [0, 1, 3, 9, 17, 32] {
            for mode in 0..3 {
                let account = QueryAccounting::default();
                let fields = label_fields(count);
                let mut source = OwnedLabels::new();
                for (name, value) in &fields {
                    source.push(name, value);
                }
                let mut visits = 0;
                let copied = source.copy_filtered_checked(&account, |label| {
                    let index = visits;
                    visits += 1;
                    assert_eq!(&*label.name, &fields[index].0);
                    mode == 2 || mode == 1 && index % 2 == 0
                });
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
    }

    #[test]
    fn compact_label_mutations_restore_ordinary_geometric_capacity_and_overlap() {
        for count in [0, 1, 2, 3, 4, 5, 8, 9, 16, 17, 32] {
            for set in [false, true] {
                let account = QueryAccounting::default();
                let fields = label_fields(count);
                let labels: Vec<_> = fields
                    .iter()
                    .map(|(name, value)| LabelRef { name, value })
                    .collect();
                let mut copied = OwnedLabels::copy_from(&labels);
                for index in 0..count + 6 {
                    let name = format!("z{index:02}");
                    if set {
                        copied.set(name.as_bytes(), b"x", &account);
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
    fn checked_label_set_preserves_order_and_replacement_and_removal() {
        let account = QueryAccounting::default();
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
            labels.set(name, value, &account);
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
    fn checked_retention_preserves_order() {
        let account = crate::base::accounting::QueryAccounting::default();
        let mut labels = OwnedLabels::new();
        for name in [b"a", b"b", b"c", b"d", b"e"] {
            labels.push(name, b"value");
        }
        labels.retain_labels_checked(&account, |label| {
            label.name[0] == b'b' || label.name[0] == b'e'
        });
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
        empty.retain_labels_checked(&account, |_| {
            panic!("empty labels do not invoke the predicate")
        });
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
            &QueryAccounting::default(),
        ) else {
            unreachable!()
        };
        owned
    }

    #[test]
    fn float_output_slots_remain_compact() {
        assert_eq!(size_of::<OwnedHistogram>(), size_of::<usize>());
        assert!(size_of::<OwnedValue>() <= 16);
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
            let account = QueryAccounting::default();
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
        let account = QueryAccounting::default();
        let source = histogram(CUSTOM_BUCKETS_SCHEMA, &[1.0, 2.0, 3.0], Some(&[1.0, 2.0]));
        let operand = histogram(CUSTOM_BUCKETS_SCHEMA, &[1.0, 2.0, 3.0], Some(&[2.0, 3.0]));
        let mut sum = own(&source);
        let flags = sum
            .arithmetic_with(operand.as_ref(), false, HistogramWork::new(&account))
            .unwrap();
        assert!(flags.nhcb_bounds_reconciled);
        assert_eq!(sum.as_ref().custom_values, Some(&[2.0][..]));
        assert_eq!(sum.as_ref().positive_buckets, Some(&[4.0, 8.0][..]));
    }
}
