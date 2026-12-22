// SPDX-License-Identifier: GPL-3.0-or-later
// Histogram value operations derive from the pinned Prometheus model; see NOTICE.
pub(crate) mod accumulator;
mod arithmetic;
mod bounds;
mod bounds_table;
pub(crate) mod call;
pub(crate) mod classic;
pub(crate) mod counter;
mod equality;
pub(crate) mod functions;
pub(crate) mod iterator;
pub(crate) mod layout;
pub(crate) mod polled_copy;
pub(crate) mod stats;
pub(crate) mod text;
mod trim;
pub(crate) mod work;

pub use crate::histogram::arithmetic::HistogramArithmetic;
pub use crate::histogram::bounds::bucket_bound;
#[cfg(any(test, feature = "fixtures"))]
pub use crate::histogram::counter::ZeroCount;
#[cfg(any(test, feature = "fixtures"))]
pub use crate::histogram::functions::HistogramFunctionResult;
pub use crate::histogram::functions::NativeHistogramInfo;
#[cfg(feature = "fixtures")]
pub use crate::histogram::functions::{histogram_avg, histogram_count, histogram_sum};
#[cfg(any(test, feature = "fixtures"))]
pub use crate::histogram::iterator::ReverseFloatBucketIterator;
pub use crate::histogram::iterator::{AllFloatBucketIterator, Bucket, FloatBucketIterator};
pub use crate::histogram::layout::HistogramError;
use crate::histogram::layout::{compact_float_pair_with, reduce_float_copy_with};
use crate::histogram::work::{HistogramEvaluationError, HistogramWork};
use crate::storage::Interrupted;
use crate::support::numerical::{source_div, source_mul};
use std::sync::Arc;

pub const CUSTOM_BUCKETS_SCHEMA: i32 = -53;
pub const UNKNOWN_RESET: u8 = 0;
pub const COUNTER_RESET: u8 = 1;
pub const NOT_RESET: u8 = 2;
pub const GAUGE: u8 = 3;

/// Immutable bounds, which the copies of a histogram share.
#[derive(Clone, Debug)]
pub struct HistogramBounds(Arc<Vec<f64>>);
impl HistogramBounds {
    #[cfg(test)]
    pub(crate) fn from_slice(values: &[f64]) -> Self {
        values.to_vec().into()
    }
    fn from_slice_with(values: &[f64], work: HistogramWork<'_>) -> Result<Self, Interrupted> {
        Ok(copy_slice_with(values, work)?.into())
    }
    #[cfg(test)]
    pub fn same_allocation(&self, other: &Self) -> bool {
        Arc::ptr_eq(&self.0, &other.0)
    }
}
impl std::ops::Deref for HistogramBounds {
    type Target = [f64];
    fn deref(&self) -> &Self::Target {
        &self.0
    }
}
impl From<Vec<f64>> for HistogramBounds {
    fn from(values: Vec<f64>) -> Self {
        Self(Arc::new(values))
    }
}

fn copy_slice_with<T: Copy>(values: &[T], work: HistogramWork<'_>) -> Result<Vec<T>, Interrupted> {
    work.step(1)?;
    let mut result = Vec::with_capacity(values.len());
    for chunk in values.chunks(1024) {
        work.step(chunk.len())?;
        result.extend_from_slice(chunk);
    }
    work.step(1)?;
    Ok(result)
}

fn retain_optional_with<T: Copy>(
    destination: &mut Option<Vec<T>>,
    source: Option<&[T]>,
    work: HistogramWork<'_>,
) -> Result<(), Interrupted> {
    work.step(1)?;
    let Some(source) = source else {
        *destination = None;
        return Ok(());
    };
    let destination = destination.get_or_insert_default();
    destination.clear();
    destination.reserve(source.len());
    for chunk in source.chunks(1024) {
        work.step(chunk.len())?;
        destination.extend_from_slice(chunk);
    }
    Ok(())
}

#[derive(Clone, Copy, Debug, Default, Eq, PartialEq)]
#[repr(C)]
pub struct Span {
    pub offset: i32,
    pub length: u32,
}

/// One owned sample payload; it does not retain any series history.
#[derive(Debug, Default)]
pub struct FloatHistogram {
    pub reset_hint: u8,
    pub schema: i32,
    pub zero_threshold: f64,
    pub zero_count: f64,
    pub count: f64,
    pub sum: f64,
    pub positive_spans: Option<Vec<Span>>,
    pub negative_spans: Option<Vec<Span>>,
    pub positive_buckets: Option<Vec<f64>>,
    pub negative_buckets: Option<Vec<f64>>,
    pub custom_values: Option<HistogramBounds>,
}

/// A cursor's histogram view cannot outlive its borrowed page.
#[derive(Clone, Copy, Debug)]
pub struct FloatHistogramRef<'a> {
    pub reset_hint: u8,
    pub schema: i32,
    pub zero_threshold: f64,
    pub zero_count: f64,
    pub count: f64,
    pub sum: f64,
    pub positive_spans: Option<&'a [Span]>,
    pub negative_spans: Option<&'a [Span]>,
    pub positive_buckets: Option<&'a [f64]>,
    pub negative_buckets: Option<&'a [f64]>,
    pub custom_values: Option<&'a [f64]>,
}

#[derive(Clone, Copy, Debug)]
pub struct IntegerHistogramRef<'a> {
    pub reset_hint: u8,
    pub schema: i32,
    pub zero_threshold: f64,
    pub zero_count: u64,
    pub count: u64,
    pub sum: f64,
    pub positive_spans: Option<&'a [Span]>,
    pub negative_spans: Option<&'a [Span]>,
    pub positive_buckets: Option<&'a [i64]>,
    pub negative_buckets: Option<&'a [i64]>,
    pub custom_values: Option<&'a [f64]>,
}

fn overwrite_with<T: Copy>(
    destination: &mut Option<Vec<T>>,
    source: Option<&[T]>,
    work: HistogramWork<'_>,
) -> Result<(), Interrupted> {
    work.step(1)?;
    let source = source.unwrap_or(&[]);
    if destination.is_none() && source.is_empty() {
        return Ok(());
    }
    let destination = destination.get_or_insert_default();
    destination.clear();
    destination.reserve(source.len());
    for chunk in source.chunks(1024) {
        work.step(chunk.len())?;
        destination.extend_from_slice(chunk);
    }
    Ok(())
}

fn clear_if_present<T>(destination: &mut Option<Vec<T>>) {
    if let Some(destination) = destination {
        destination.clear();
    }
}

impl FloatHistogram {
    pub fn as_ref(&self) -> FloatHistogramRef<'_> {
        FloatHistogramRef {
            reset_hint: self.reset_hint,
            schema: self.schema,
            zero_threshold: self.zero_threshold,
            zero_count: self.zero_count,
            count: self.count,
            sum: self.sum,
            positive_spans: self.positive_spans.as_deref(),
            negative_spans: self.negative_spans.as_deref(),
            positive_buckets: self.positive_buckets.as_deref(),
            negative_buckets: self.negative_buckets.as_deref(),
            custom_values: self.custom_values.as_deref(),
        }
    }

    pub fn uses_custom_buckets(&self) -> bool {
        self.schema == CUSTOM_BUCKETS_SCHEMA
    }

    pub(crate) fn normalize_copy_fields(&mut self) {
        // A uniquely owned map input needs Copy's field semantics without another bucket allocation.
        if self.uses_custom_buckets() {
            self.zero_threshold = 0.0;
            self.zero_count = 0.0;
            self.negative_spans = None;
            self.negative_buckets = None;
        } else {
            self.custom_values = None;
        }
        if self.positive_spans.as_ref().is_some_and(|v| v.is_empty()) {
            self.positive_spans = None;
        }
        if self.negative_spans.as_ref().is_some_and(|v| v.is_empty()) {
            self.negative_spans = None;
        }
        if self.positive_buckets.as_ref().is_some_and(|v| v.is_empty()) {
            self.positive_buckets = None;
        }
        if self.negative_buckets.as_ref().is_some_and(|v| v.is_empty()) {
            self.negative_buckets = None;
        }
    }

    pub(crate) fn compact_with<E>(
        &mut self,
        max_empty_buckets: i64,
        mut poll: impl FnMut(usize) -> Result<(), E>,
    ) -> Result<(), E> {
        compact_float_pair_with(
            &mut self.positive_buckets,
            &mut self.positive_spans,
            None,
            max_empty_buckets,
            &mut poll,
        )?;
        compact_float_pair_with(
            &mut self.negative_buckets,
            &mut self.negative_spans,
            None,
            max_empty_buckets,
            poll,
        )
    }

    pub(crate) fn copy_with(&self, work: HistogramWork<'_>) -> Result<Self, Interrupted> {
        let mut result = Self::default();
        self.as_ref().copy_fields_to_with(&mut result, work)?;
        result.custom_values = if self.uses_custom_buckets() {
            if let Some(values) = &self.custom_values {
                work.step(values.len())?;
                Some(values.clone())
            } else {
                None
            }
        } else {
            None
        };
        work.step(1)?;
        Ok(result)
    }

    pub(crate) fn mul_with<E>(
        &mut self,
        factor: f64,
        mut poll: impl FnMut() -> Result<(), E>,
    ) -> Result<(), E> {
        poll()?;
        self.zero_count = source_mul(self.zero_count, factor);
        self.count = source_mul(self.count, factor);
        self.sum = source_mul(self.sum, factor);
        for bucket in self.positive_buckets.iter_mut().flatten() {
            poll()?;
            *bucket = source_mul(*bucket, factor);
        }
        for bucket in self.negative_buckets.iter_mut().flatten() {
            poll()?;
            *bucket = source_mul(*bucket, factor);
        }
        if factor < 0.0 {
            self.reset_hint = GAUGE;
        }
        Ok(())
    }

    pub(crate) fn div_with<E>(
        &mut self,
        divisor: f64,
        mut poll: impl FnMut() -> Result<(), E>,
    ) -> Result<(), E> {
        poll()?;
        self.zero_count = source_div(self.zero_count, divisor);
        self.count = source_div(self.count, divisor);
        self.sum = source_div(self.sum, divisor);
        if divisor == 0.0 {
            // Upstream drops these allocations and returns before changing the hint.
            self.positive_spans = None;
            self.negative_spans = None;
            self.positive_buckets = None;
            self.negative_buckets = None;
            return Ok(());
        }
        for bucket in self.positive_buckets.iter_mut().flatten() {
            poll()?;
            *bucket = source_div(*bucket, divisor);
        }
        for bucket in self.negative_buckets.iter_mut().flatten() {
            poll()?;
            *bucket = source_div(*bucket, divisor);
        }
        if divisor < 0.0 {
            self.reset_hint = GAUGE;
        }
        Ok(())
    }
}

impl<'a> FloatHistogramRef<'a> {
    pub(crate) fn bucket_iterator_with(
        self,
        positive: bool,
        start: f64,
        target: i32,
        work: HistogramWork<'_>,
    ) -> Result<FloatBucketIterator<'a>, HistogramEvaluationError> {
        FloatBucketIterator::new_with(self, positive, start, target, work)
    }

    pub(crate) fn zero_bucket_with(
        self,
        work: HistogramWork<'_>,
    ) -> Result<Bucket, HistogramEvaluationError> {
        if self.schema == CUSTOM_BUCKETS_SCHEMA {
            return Err(work.source(
                format_args!("histograms with custom buckets have no zero bucket"),
                false,
            ));
        }
        Ok(Bucket {
            lower: -self.zero_threshold,
            upper: self.zero_threshold,
            lower_inclusive: true,
            upper_inclusive: true,
            count: self.zero_count,
        })
    }

    pub(crate) fn copy_to_schema_with(
        self,
        target: i32,
        work: HistogramWork<'_>,
    ) -> Result<FloatHistogram, HistogramEvaluationError> {
        work.step(1)?;
        if target == self.schema {
            return Ok(self.to_owned_with(work)?);
        }
        if self.schema == CUSTOM_BUCKETS_SCHEMA {
            return Err(work.source(
                format_args!("cannot reduce resolution to {target} when there are custom buckets"),
                false,
            ));
        }
        if target == CUSTOM_BUCKETS_SCHEMA {
            return Err(work.source(
                format_args!("cannot reduce resolution to custom buckets schema"),
                false,
            ));
        }
        if target > self.schema {
            return Err(work.source(
                format_args!("cannot copy from schema {} to {target}", self.schema),
                false,
            ));
        }
        let mut result = FloatHistogram {
            schema: target,
            zero_threshold: self.zero_threshold,
            zero_count: self.zero_count,
            count: self.count,
            sum: self.sum,
            ..FloatHistogram::default()
        };
        (result.positive_spans, result.positive_buckets) = reduce_float_copy_with(
            self.positive_spans,
            self.positive_buckets,
            self.schema,
            target,
            work,
        )?;
        (result.negative_spans, result.negative_buckets) = reduce_float_copy_with(
            self.negative_spans,
            self.negative_buckets,
            self.schema,
            target,
            work,
        )?;
        Ok(result)
    }
    pub(crate) fn copy_fields_to_with(
        self,
        destination: &mut FloatHistogram,
        work: HistogramWork<'_>,
    ) -> Result<(), Interrupted> {
        work.step(1)?;
        destination.reset_hint = self.reset_hint;
        destination.schema = self.schema;
        destination.count = self.count;
        destination.sum = self.sum;
        if self.schema == CUSTOM_BUCKETS_SCHEMA {
            destination.zero_threshold = 0.0;
            destination.zero_count = 0.0;
            clear_if_present(&mut destination.negative_spans);
            clear_if_present(&mut destination.negative_buckets);
        } else {
            destination.zero_threshold = self.zero_threshold;
            destination.zero_count = self.zero_count;
            overwrite_with(&mut destination.negative_spans, self.negative_spans, work)?;
            overwrite_with(
                &mut destination.negative_buckets,
                self.negative_buckets,
                work,
            )?;
        }
        overwrite_with(&mut destination.positive_spans, self.positive_spans, work)?;
        overwrite_with(
            &mut destination.positive_buckets,
            self.positive_buckets,
            work,
        )?;
        Ok(())
    }

    pub(crate) fn copy_to_with(
        self,
        destination: &mut FloatHistogram,
        work: HistogramWork<'_>,
    ) -> Result<(), Interrupted> {
        self.copy_fields_to_with(destination, work)?;
        // Retaining a provider view requires ownership independent of the page.
        destination.custom_values = if self.schema == CUSTOM_BUCKETS_SCHEMA {
            if let Some(values) = self.custom_values {
                Some(HistogramBounds::from_slice_with(values, work)?)
            } else {
                None
            }
        } else {
            None
        };
        work.step(1)?;
        Ok(())
    }

    pub(crate) fn to_owned_with(
        self,
        work: HistogramWork<'_>,
    ) -> Result<FloatHistogram, Interrupted> {
        let mut result = FloatHistogram::default();
        self.copy_to_with(&mut result, work)?;
        Ok(result)
    }
    pub(crate) fn to_owned_fields_with(
        self,
        work: HistogramWork<'_>,
    ) -> Result<FloatHistogram, Interrupted> {
        let mut result = FloatHistogram::default();
        self.retain_fields_to_with(&mut result, work)?;
        Ok(result)
    }
    pub(crate) fn retain_fields_to_with(
        self,
        destination: &mut FloatHistogram,
        work: HistogramWork<'_>,
    ) -> Result<(), Interrupted> {
        // Pointer retention preserves fields until a separate source Copy operation.
        work.step(1)?;
        destination.reset_hint = self.reset_hint;
        destination.schema = self.schema;
        destination.zero_threshold = self.zero_threshold;
        destination.zero_count = self.zero_count;
        destination.count = self.count;
        destination.sum = self.sum;
        retain_optional_with(&mut destination.positive_spans, self.positive_spans, work)?;
        retain_optional_with(&mut destination.negative_spans, self.negative_spans, work)?;
        retain_optional_with(
            &mut destination.positive_buckets,
            self.positive_buckets,
            work,
        )?;
        retain_optional_with(
            &mut destination.negative_buckets,
            self.negative_buckets,
            work,
        )?;
        destination.custom_values = self
            .custom_values
            .map(|values| HistogramBounds::from_slice_with(values, work))
            .transpose()?;
        work.step(1)?;
        Ok(())
    }
}

fn decode_deltas(
    destination: &mut Option<Vec<f64>>,
    deltas: Option<&[i64]>,
    work: HistogramWork<'_>,
) -> Result<(), Interrupted> {
    work.step(1)?;
    let deltas = deltas.unwrap_or(&[]);
    if destination.is_none() && deltas.is_empty() {
        return Ok(());
    }
    let destination = destination.get_or_insert_default();
    destination.clear();
    destination.reserve(deltas.len());
    let mut current = 0.0;
    for &delta in deltas {
        work.step(1)?;
        // Convert before adding: integer accumulation changes rounding above 2^53.
        current += delta as f64;
        destination.push(current);
    }
    Ok(())
}

impl IntegerHistogramRef<'_> {
    fn convert_fields_to_with(
        self,
        destination: &mut FloatHistogram,
        work: HistogramWork<'_>,
    ) -> Result<(), Interrupted> {
        work.step(1)?;
        destination.reset_hint = self.reset_hint;
        destination.schema = self.schema;
        destination.count = self.count as f64;
        destination.sum = self.sum;
        if self.schema == CUSTOM_BUCKETS_SCHEMA {
            destination.zero_threshold = 0.0;
            destination.zero_count = 0.0;
            clear_if_present(&mut destination.negative_spans);
            clear_if_present(&mut destination.negative_buckets);
        } else {
            destination.zero_threshold = self.zero_threshold;
            destination.zero_count = self.zero_count as f64;
            overwrite_with(&mut destination.negative_spans, self.negative_spans, work)?;
            decode_deltas(
                &mut destination.negative_buckets,
                self.negative_buckets,
                work,
            )?;
        }
        overwrite_with(&mut destination.positive_spans, self.positive_spans, work)?;
        decode_deltas(
            &mut destination.positive_buckets,
            self.positive_buckets,
            work,
        )?;
        Ok(())
    }

    pub(crate) fn to_float_into_with(
        self,
        destination: &mut FloatHistogram,
        work: HistogramWork<'_>,
    ) -> Result<(), Interrupted> {
        self.convert_fields_to_with(destination, work)?;
        destination.custom_values = if self.schema == CUSTOM_BUCKETS_SCHEMA {
            if let Some(values) = self.custom_values {
                Some(HistogramBounds::from_slice_with(values, work)?)
            } else {
                None
            }
        } else {
            None
        };
        work.step(1)?;
        Ok(())
    }

    #[cfg(test)]
    pub fn to_float(self) -> FloatHistogram {
        self.to_float_in()
    }
    #[cfg(test)]
    pub(crate) fn to_float_in(self) -> FloatHistogram {
        self.to_float_with(HistogramWork::default())
            .expect("inert histogram work")
    }
    pub(crate) fn to_float_with(
        self,
        work: HistogramWork<'_>,
    ) -> Result<FloatHistogram, Interrupted> {
        let mut result = FloatHistogram::default();
        self.to_float_into_with(&mut result, work)?;
        Ok(result)
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn standalone_histogram_panics_retain_original_diagnostics() {
        let cases = [
            (
                FloatHistogram {
                    zero_threshold: 0.01,
                    ..FloatHistogram::default()
                },
                -1.0,
                None,
            ),
            (
                FloatHistogram {
                    positive_spans: Some(vec![Span {
                        offset: 0,
                        length: 1,
                    }]),
                    positive_buckets: Some(vec![1.0]),
                    ..FloatHistogram::default()
                },
                2.0,
                Some(FloatHistogram {
                    positive_spans: Some(vec![Span {
                        offset: 0,
                        length: 1,
                    }]),
                    ..FloatHistogram::default()
                }),
            ),
        ];
        let messages: Vec<_> = cases
            .into_iter()
            .map(|(histogram, threshold, correction)| {
                let panic = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
                    histogram.zero_count_for_threshold(
                        threshold,
                        correction.as_ref().map(FloatHistogram::as_ref),
                    )
                }))
                .expect_err("original native helper panics");
                panic
                    .downcast_ref::<String>()
                    .map(String::as_str)
                    .or_else(|| panic.downcast_ref::<&str>().copied())
                    .expect("string panic diagnostic")
                    .to_owned()
            })
            .collect();
        assert_eq!(
            messages,
            [
                "new threshold -1.000000 is less than old threshold 0.010000",
                "runtime error: index out of range [0] with length 0",
            ]
        );
    }

    #[test]
    fn scaling_nan_provenance_retains_each_histogram_field() {
        // Original Go Mul/Div captures, including generated invalid arithmetic.
        let cases = [
            (
                0x7ff8_0000_0000_0042,
                0x7ff8_0000_0000_0001,
                0x7ff8_0000_0000_0042,
                0x7ff8_0000_0000_0042,
            ),
            (
                0x7ff8_0000_0000_0001,
                0x7ff8_0000_0000_0042,
                0x7ff8_0000_0000_0001,
                0x7ff8_0000_0000_0001,
            ),
            (
                0x7ff0_0000_0000_0044,
                0xfff0_0000_0000_0045,
                0x7ff8_0000_0000_0044,
                0x7ff8_0000_0000_0044,
            ),
            (
                0xfff0_0000_0000_0045,
                0x7ff8_0000_0000_0042,
                0xfff8_0000_0000_0045,
                0xfff8_0000_0000_0045,
            ),
            (
                0x0000_0000_0000_0000,
                0x7ff0_0000_0000_0000,
                0xfff8_0000_0000_0000,
                0x0000_0000_0000_0000,
            ),
            (
                0x7ff0_0000_0000_0000,
                0x0000_0000_0000_0000,
                0xfff8_0000_0000_0000,
                0x7ff0_0000_0000_0000,
            ),
            (
                0x7ff0_0000_0000_0000,
                0xfff0_0000_0000_0000,
                0xfff0_0000_0000_0000,
                0xfff8_0000_0000_0000,
            ),
            (
                0x0000_0000_0000_0000,
                0x8000_0000_0000_0000,
                0x8000_0000_0000_0000,
                0xfff8_0000_0000_0000,
            ),
        ];
        for (input, scalar, product, quotient) in cases {
            for divide in [false, true] {
                let value = f64::from_bits(input);
                let mut histogram = FloatHistogram {
                    zero_count: value,
                    count: value,
                    sum: value,
                    positive_spans: Some(vec![Span {
                        offset: 0,
                        length: 2,
                    }]),
                    positive_buckets: Some(vec![value, value]),
                    negative_spans: Some(vec![Span {
                        offset: 0,
                        length: 1,
                    }]),
                    negative_buckets: Some(vec![value]),
                    ..FloatHistogram::default()
                };
                let scalar = f64::from_bits(scalar);
                if divide {
                    histogram.div(scalar);
                } else {
                    histogram.mul(scalar);
                }
                let expected = if divide { quotient } else { product };
                let fields = [histogram.zero_count, histogram.count, histogram.sum];
                assert_eq!(
                    fields.map(f64::to_bits),
                    [expected; 3],
                    "{input:x} {scalar:?} divide={divide}"
                );
                if divide && scalar == 0.0 {
                    assert!(histogram.positive_spans.is_none());
                    assert!(histogram.negative_spans.is_none());
                    assert!(histogram.positive_buckets.is_none());
                    assert!(histogram.negative_buckets.is_none());
                } else {
                    for bucket in histogram
                        .positive_buckets
                        .iter()
                        .flatten()
                        .chain(histogram.negative_buckets.iter().flatten())
                    {
                        assert_eq!(bucket.to_bits(), expected);
                    }
                }
                assert_eq!(
                    histogram.reset_hint,
                    if scalar < 0.0 { GAUGE } else { UNKNOWN_RESET }
                );
            }
        }
    }

    #[test]
    fn bounds_keep_the_vector_they_are_made_of_and_clones_share_it() {
        let values = vec![1.0, 2.0];
        let address = values.as_ptr();
        let bounds = HistogramBounds::from(values);
        assert_eq!(bounds.as_ptr(), address);
        let alias = bounds.clone();
        assert!(bounds.same_allocation(&alias));
        drop(bounds);
        assert_eq!(&*alias, &[1.0, 2.0]);
    }

    #[test]
    fn empty_bounds_differ_from_absent_bounds() {
        let empty = FloatHistogram {
            schema: CUSTOM_BUCKETS_SCHEMA,
            custom_values: Some(HistogramBounds::from_slice(&[])),
            ..FloatHistogram::default()
        };
        assert_eq!(empty.as_ref().custom_values, Some([].as_slice()));
        let absent = FloatHistogram {
            schema: CUSTOM_BUCKETS_SCHEMA,
            ..FloatHistogram::default()
        };
        assert_eq!(absent.as_ref().custom_values, None);
    }

    #[test]
    fn reduction_keeps_arrays_attached_when_an_invalid_schema_panics() {
        let mut value = FloatHistogram {
            schema: i32::MAX,
            positive_spans: Some(vec![Span {
                offset: 0,
                length: 1,
            }]),
            positive_buckets: Some(vec![3.0]),
            ..FloatHistogram::default()
        };
        let result = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
            crate::testing::helper_api::reduce_float_in_place(
                &mut value.positive_spans,
                &mut value.positive_buckets,
                value.schema,
                -1,
            )
        }));
        assert!(result.is_err());
        assert_eq!(
            value.positive_spans.as_deref(),
            Some(
                [Span {
                    offset: 0,
                    length: 1
                }]
                .as_slice()
            )
        );
        assert_eq!(value.positive_buckets.as_deref(), Some([3.0].as_slice()));
    }

    #[test]
    fn owned_copy_keeps_mutable_arrays_independent_and_shares_immutable_bounds() {
        let mut source = FloatHistogram {
            schema: CUSTOM_BUCKETS_SCHEMA,
            sum: 12.0,
            positive_spans: Some(vec![Span {
                offset: 0,
                length: 2,
            }]),
            positive_buckets: Some(vec![-0.0, 3.0]),
            custom_values: Some(vec![1.0, 2.0].into()),
            ..FloatHistogram::default()
        };
        let copied = source.copy();
        let bounds = source.custom_values.as_ref().unwrap();
        assert!(bounds.same_allocation(copied.custom_values.as_ref().unwrap()));
        source.sum = 4.0;
        source.positive_spans.as_mut().unwrap()[0].offset = 2;
        source.positive_buckets.as_mut().unwrap()[0] = 7.0;
        assert_eq!(copied.sum, 12.0);
        assert_eq!(copied.positive_spans.as_ref().unwrap()[0].offset, 0);
        assert_eq!(
            copied.positive_buckets.as_ref().unwrap()[0].to_bits(),
            (-0.0f64).to_bits()
        );
    }

    #[test]
    fn retained_cursor_views_survive_release_of_every_provider_array() {
        let (copied, converted) = {
            let positive_spans = vec![Span {
                offset: 0,
                length: 2,
            }];
            let negative_spans = vec![Span {
                offset: -1,
                length: 1,
            }];
            let positive = vec![-0.0, 3.0];
            let negative = vec![2.0];
            let deltas = vec![3, 1];
            let negative_deltas = vec![2];
            let bounds = vec![1.0, 2.0];
            let float = FloatHistogramRef {
                reset_hint: GAUGE,
                schema: CUSTOM_BUCKETS_SCHEMA,
                zero_threshold: 99.0,
                zero_count: 12.0,
                count: 3.0,
                sum: -0.0,
                positive_spans: Some(&positive_spans),
                negative_spans: Some(&negative_spans),
                positive_buckets: Some(&positive),
                negative_buckets: Some(&negative),
                custom_values: Some(&bounds),
            };
            let integer = IntegerHistogramRef {
                reset_hint: NOT_RESET,
                schema: CUSTOM_BUCKETS_SCHEMA,
                zero_threshold: 99.0,
                zero_count: 12,
                count: 4,
                sum: -0.0,
                positive_spans: Some(&positive_spans),
                negative_spans: Some(&negative_spans),
                positive_buckets: Some(&deltas),
                negative_buckets: Some(&negative_deltas),
                custom_values: Some(&bounds),
            };
            (float.to_owned(), integer.to_float())
        };
        assert_eq!(
            copied.positive_buckets.as_ref().unwrap()[0].to_bits(),
            (-0.0f64).to_bits()
        );
        assert_eq!(copied.positive_buckets.as_ref().unwrap()[1], 3.0);
        assert_eq!(copied.custom_values.as_deref(), Some([1.0, 2.0].as_slice()));
        assert_eq!(copied.sum.to_bits(), (-0.0f64).to_bits());
        assert!(copied.negative_spans.is_none() && copied.negative_buckets.is_none());
        assert_eq!(copied.zero_threshold, 0.0);
        assert_eq!(
            converted.positive_buckets.as_deref(),
            Some([3.0, 4.0].as_slice())
        );
        assert_eq!(
            converted.custom_values.as_deref(),
            Some([1.0, 2.0].as_slice())
        );
        assert!(converted.negative_buckets.is_none());
    }
}
