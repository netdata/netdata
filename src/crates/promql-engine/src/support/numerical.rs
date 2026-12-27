// SPDX-License-Identifier: GPL-3.0-or-later
//! Prometheus's compensated summation (util/kahansum) and near-equality (util/almost); see NOTICE.
use go_std::math::{source_add, source_neg, source_sub};

/// Neumaier's compensation preserves upstream's chronological arithmetic order.
#[inline]
pub fn compensated_add(increment: f64, sum: f64, compensation: f64) -> (f64, f64) {
    let total = sum + increment;
    if !total.is_finite() || !compensation.is_finite() {
        return exceptional_add(increment, sum, compensation);
    }
    // A finite total proves both inputs finite. Subtracting it from the
    // larger magnitude cannot overflow. Keep Go's exact rounding order.
    let residual = if sum.abs() >= increment.abs() {
        (sum - total) + increment
    } else {
        sum + (increment - total)
    };
    (total, residual + compensation)
}

// Only this path needs the prescribed NaN sign and payload priority.
#[cold]
fn exceptional_add(increment: f64, sum: f64, compensation: f64) -> (f64, f64) {
    let total = source_add(sum, increment);
    let correction = if total.is_infinite() {
        0.0
    } else if sum.abs() >= increment.abs() {
        source_add(source_add(source_sub(sum, total), increment), compensation)
    } else {
        // Go adds the difference into the stored sum before the old correction.
        source_add(source_add(sum, source_sub(increment, total)), compensation)
    };
    (total, correction)
}

pub fn compensated_sub(decrement: f64, sum: f64, compensation: f64) -> (f64, f64) {
    compensated_add(source_neg(decrement), sum, compensation)
}

pub fn almost_equal(left: f64, right: f64, epsilon: f64) -> bool {
    let stale = crate::model::value::STALE_NAN_BITS;
    if left.to_bits() == stale || right.to_bits() == stale {
        return left.to_bits() == stale && right.to_bits() == stale;
    }
    if (left.is_nan() && right.is_nan()) || left == right {
        return true;
    }
    let absolute_sum = left.abs() + right.abs();
    let difference = (left - right).abs();
    let min_normal = f64::from_bits(0x0010_0000_0000_0000);
    if left == 0.0 || right == 0.0 || absolute_sum < min_normal {
        return difference < epsilon * min_normal;
    }
    difference / absolute_sum.min(f64::MAX) < epsilon
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn compensated_add_preserves_ordered_bits_at_finite_boundaries() {
        let values = [
            0.0,
            -0.0,
            f64::from_bits(1),
            -f64::from_bits(1),
            f64::MIN_POSITIVE,
            -f64::MIN_POSITIVE,
            1.0,
            -1.0,
            1e16,
            -1e16,
            f64::MAX,
            -f64::MAX,
            f64::INFINITY,
            f64::NEG_INFINITY,
            f64::from_bits(0xfff0_0000_0000_0012),
            f64::from_bits(0x7ff8_0000_0000_0042),
        ];
        for sum in values {
            for increment in values {
                for correction in values {
                    // Prometheus util/kahansum.Inc, with each operation checked independently.
                    let total = source_add(sum, increment);
                    let expected = if total.is_infinite() {
                        0.0
                    } else if sum.abs() >= increment.abs() {
                        source_add(source_add(source_sub(sum, total), increment), correction)
                    } else {
                        source_add(source_add(sum, source_sub(increment, total)), correction)
                    };
                    let (value, error) = compensated_add(increment, sum, correction);
                    assert_eq!(
                        (value.to_bits(), error.to_bits()),
                        (total.to_bits(), expected.to_bits()),
                        "sum {sum:?}, increment {increment:?}, correction {correction:?}"
                    );
                }
            }
        }
    }

    #[test]
    fn compensated_nan_provenance_matches_pinned_go_amd64() {
        // Original util/kahansum.Inc capture; values are not Rust stability pins.
        let cases = [
            (
                0x7ff8_0000_0000_0001,
                0x7ff8_0000_0000_0042,
                0x7ff8_0000_0000_0042,
            ),
            (
                0x7ff8_0000_0000_0042,
                0x7ff8_0000_0000_0001,
                0x7ff8_0000_0000_0001,
            ),
            (
                0x7ff8_0000_0000_0001,
                0x7ff0_0000_0000_0044,
                0x7ff8_0000_0000_0044,
            ),
            (
                0x7ff0_0000_0000_0044,
                0x7ff8_0000_0000_0001,
                0x7ff8_0000_0000_0001,
            ),
            (
                0xfff8_0000_0000_0043,
                0x7ff8_0000_0000_0001,
                0x7ff8_0000_0000_0001,
            ),
            (
                0x7ff0_0000_0000_0000,
                0xfff0_0000_0000_0000,
                0xfff8_0000_0000_0000,
            ),
        ];
        for (increment, sum, expected) in cases {
            let (value, compensation) =
                compensated_add(f64::from_bits(increment), f64::from_bits(sum), 0.0);
            assert_eq!(
                value.to_bits(),
                expected,
                "increment={increment:x} sum={sum:x}"
            );
            assert_eq!(compensation.to_bits(), expected);
        }
    }
}
