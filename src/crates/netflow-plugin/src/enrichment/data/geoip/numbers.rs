use serde::de::{self, Deserializer, Visitor};
use std::fmt;

// maxminddb rejects a number whose stored type differs from the requested one,
// which drops the whole record. MMDB writers choose the stored type themselves
// (some store 10.0 as an integer), so accept any type that can hold the value.

pub(super) fn deserialize_asn_number<'de, D>(deserializer: D) -> Result<Option<u32>, D::Error>
where
    D: Deserializer<'de>,
{
    deserializer.deserialize_any(AsnNumberVisitor).map(Some)
}

pub(super) fn deserialize_coordinate<'de, D>(deserializer: D) -> Result<Option<f64>, D::Error>
where
    D: Deserializer<'de>,
{
    deserializer.deserialize_any(CoordinateVisitor).map(Some)
}

struct AsnNumberVisitor;

impl Visitor<'_> for AsnNumberVisitor {
    type Value = u32;

    fn expecting(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        formatter.write_str("an integer AS number that fits in 32 bits")
    }

    fn visit_i64<E: de::Error>(self, value: i64) -> Result<u32, E> {
        u32::try_from(value).map_err(|_| E::invalid_value(de::Unexpected::Signed(value), &self))
    }

    fn visit_u64<E: de::Error>(self, value: u64) -> Result<u32, E> {
        u32::try_from(value).map_err(|_| E::invalid_value(de::Unexpected::Unsigned(value), &self))
    }

    fn visit_u128<E: de::Error>(self, value: u128) -> Result<u32, E> {
        u32::try_from(value)
            .map_err(|_| E::invalid_value(de::Unexpected::Other("128-bit integer"), &self))
    }
}

// The valid range is checked by normalized_coordinate(), so that a bad
// coordinate does not discard the rest of the record.
struct CoordinateVisitor;

impl Visitor<'_> for CoordinateVisitor {
    type Value = f64;

    fn expecting(&self, formatter: &mut fmt::Formatter<'_>) -> fmt::Result {
        formatter.write_str("a numeric coordinate")
    }

    fn visit_i64<E: de::Error>(self, value: i64) -> Result<f64, E> {
        Ok(value as f64)
    }

    fn visit_u64<E: de::Error>(self, value: u64) -> Result<f64, E> {
        Ok(value as f64)
    }

    fn visit_u128<E: de::Error>(self, value: u128) -> Result<f64, E> {
        Ok(value as f64)
    }

    fn visit_f64<E: de::Error>(self, value: f64) -> Result<f64, E> {
        Ok(value)
    }
}
