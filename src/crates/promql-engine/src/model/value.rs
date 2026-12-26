// SPDX-License-Identifier: GPL-3.0-or-later
use crate::histogram::{FloatHistogramRef, IntegerHistogramRef};

/// The NaN that says that a series has no value any more.
pub const STALE_NAN_BITS: u64 = 0x7ff0_0000_0000_0002;

/// The value of a sample. The engine also reads histograms, but how a data source gives them is not public yet.
#[derive(Clone, Copy, Debug)]
#[non_exhaustive]
pub enum SampleValueRef<'a> {
    Float(f64),
    #[doc(hidden)]
    IntegerHistogram(IntegerHistogramRef<'a>),
    #[doc(hidden)]
    FloatHistogram(FloatHistogramRef<'a>),
}

/// A sample of a series.
#[derive(Clone, Copy, Debug)]
pub struct SampleRef<'a> {
    /// In milliseconds since 1970.
    pub time_ms: i64,
    /// When the counter started, 0 when that is not known.
    pub start_time_ms: i64,
    pub value: SampleValueRef<'a>,
}

impl SampleRef<'static> {
    #[inline]
    pub fn float(time_ms: i64, value: f64) -> Self {
        Self {
            time_ms,
            start_time_ms: 0,
            value: SampleValueRef::Float(value),
        }
    }

    /// Ends the series at this time. Without it, the last sample stays the current value as long as the lookback says.
    #[inline]
    pub fn stale(time_ms: i64) -> Self {
        Self::float(time_ms, f64::from_bits(STALE_NAN_BITS))
    }
}

impl SampleValueRef<'_> {
    #[inline]
    pub(crate) fn kind_bit(self) -> u8 {
        match self {
            Self::Float(_) => 1,
            Self::IntegerHistogram(_) | Self::FloatHistogram(_) => 2,
        }
    }

    #[inline]
    pub(crate) fn is_stale(self) -> bool {
        match self {
            Self::Float(value) => value.to_bits() == STALE_NAN_BITS,
            Self::IntegerHistogram(value) => value.sum.to_bits() == STALE_NAN_BITS,
            Self::FloatHistogram(value) => value.sum.to_bits() == STALE_NAN_BITS,
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{histogram::FloatHistogram, testing::samples::IntegerHistogram};

    #[test]
    fn stale_payload_is_distinct_from_ordinary_nan_in_every_sample_kind() {
        for bits in [
            STALE_NAN_BITS,
            0x7ff8_0000_0000_0001,
            0xfff8_0000_0000_0001,
            0x7ff0_0000_0000_0000,
        ] {
            let value = f64::from_bits(bits);
            let float = FloatHistogram {
                sum: value,
                ..FloatHistogram::default()
            };
            let integer = IntegerHistogram {
                sum: value,
                ..IntegerHistogram::default()
            };
            for sample in [
                SampleValueRef::Float(value),
                SampleValueRef::FloatHistogram(float.as_ref()),
                SampleValueRef::IntegerHistogram(integer.as_ref()),
            ] {
                assert_eq!(sample.is_stale(), bits == STALE_NAN_BITS);
            }
        }
    }
}
