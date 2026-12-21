// SPDX-License-Identifier: GPL-3.0-or-later
//! Owned samples: the test storage generates them, the query helper decodes its JSON into them and unit tests
//! build them. The engine reads only their borrowed forms (`SampleRef`, `IntegerHistogramRef`).

use crate::{
    histogram::{FloatHistogram, IntegerHistogramRef, Span},
    model::value::{SampleRef, SampleValueRef},
};
use std::sync::Arc;

#[derive(Debug)]
pub enum SampleValue {
    Float(f64),
    IntegerHistogram(IntegerHistogram),
    FloatHistogram(FloatHistogram),
}

#[derive(Debug)]
pub struct Sample {
    pub time_ms: i64,
    pub start_time_ms: i64,
    pub value: SampleValue,
}

impl Sample {
    pub fn as_ref(&self) -> SampleRef<'_> {
        SampleRef {
            time_ms: self.time_ms,
            start_time_ms: self.start_time_ms,
            value: match &self.value {
                SampleValue::Float(value) => SampleValueRef::Float(*value),
                SampleValue::IntegerHistogram(value) => {
                    SampleValueRef::IntegerHistogram(value.as_ref())
                }
                SampleValue::FloatHistogram(value) => {
                    SampleValueRef::FloatHistogram(value.as_ref())
                }
            },
        }
    }
}

#[derive(Debug, Default)]
pub struct IntegerHistogram {
    pub reset_hint: u8,
    pub schema: i32,
    pub zero_threshold: f64,
    pub zero_count: u64,
    pub count: u64,
    pub sum: f64,
    pub positive_spans: Option<Vec<Span>>,
    pub negative_spans: Option<Vec<Span>>,
    pub positive_buckets: Option<Vec<i64>>,
    pub negative_buckets: Option<Vec<i64>>,
    pub custom_values: Option<Arc<[f64]>>,
}

impl IntegerHistogram {
    pub fn as_ref(&self) -> IntegerHistogramRef<'_> {
        IntegerHistogramRef {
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
}
