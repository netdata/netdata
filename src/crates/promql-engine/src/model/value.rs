// SPDX-License-Identifier: GPL-3.0-or-later
use crate::histogram::{FloatHistogramRef, IntegerHistogramRef};

pub const STALE_NAN_BITS: u64 = 0x7ff0_0000_0000_0002;

#[derive(Clone, Copy, Debug)]
pub enum SampleValueRef<'a> {
    Float(f64),
    #[cfg_attr(
        not(any(test, feature = "fixtures")),
        expect(
            dead_code,
            reason = "made by the storage of tests and helpers; the Agent stores only floats"
        )
    )]
    IntegerHistogram(IntegerHistogramRef<'a>),
    FloatHistogram(FloatHistogramRef<'a>),
}

#[derive(Clone, Copy, Debug)]
pub struct SampleRef<'a> {
    pub time_ms: i64,
    pub start_time_ms: i64,
    pub value: SampleValueRef<'a>,
}

impl SampleValueRef<'_> {
    pub(crate) fn kind_bit(self) -> u8 {
        match self {
            Self::Float(_) => 1,
            Self::IntegerHistogram(_) | Self::FloatHistogram(_) => 2,
        }
    }

    pub fn is_stale(self) -> bool {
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
