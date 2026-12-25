// SPDX-License-Identifier: GPL-3.0-or-later
// The layout of Go internal/strconv/ftoa.go and Prometheus model/labels/float.go; see NOTICE.
use std::{fmt, io::Write};

/// Source projections used by PromQL numeric annotations and generated labels.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum FloatTextStyle {
    /// Go's shortest lowercase g representation, preserving signed zero.
    Shortest,
    /// Go's lowercase g representation rounded to two significant digits.
    TwoSignificant,
    /// Prometheus label formatting, with decimal zero and integer suffixes.
    OpenMetrics,
}

/// Inline numeric text; final destination ownership stays with the caller.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub struct FloatText {
    bytes: [u8; 32],
    len: usize,
}

impl FloatText {
    pub fn as_bytes(&self) -> &[u8] {
        &self.bytes[..self.len]
    }

    pub fn as_str(&self) -> &str {
        std::str::from_utf8(self.as_bytes()).expect("numeric text is ASCII")
    }

    fn push(&mut self, byte: u8) {
        self.bytes[self.len] = byte;
        self.len += 1;
    }

    fn extend(&mut self, bytes: &[u8]) {
        self.bytes[self.len..self.len + bytes.len()].copy_from_slice(bytes);
        self.len += bytes.len();
    }

    fn zeros(&mut self, count: i32) {
        for _ in 0..count {
            self.push(b'0');
        }
    }
}

impl fmt::Display for FloatText {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        f.write_str(self.as_str())
    }
}

/// Render binary64 text without heap allocation or input-sized scratch.
pub fn float_text(value: f64, style: FloatTextStyle) -> FloatText {
    let mut output = FloatText {
        bytes: [0; 32],
        len: 0,
    };
    let decimal = Decimal::new(value, style != FloatTextStyle::TwoSignificant);
    if let Some(special) = decimal.special {
        output.extend(special);
        return output;
    }
    general(
        &mut output,
        decimal.negative && !(value == 0.0 && style == FloatTextStyle::OpenMetrics),
        &decimal.digits[..decimal.count],
        decimal.point,
        if style == FloatTextStyle::TwoSignificant {
            2
        } else {
            decimal.count as i32
        },
        style != FloatTextStyle::TwoSignificant,
    );
    if style == FloatTextStyle::OpenMetrics
        && !output.as_bytes().iter().any(|&b| b == b'.' || b == b'e')
    {
        output.extend(b".0");
    }
    output
}

/// `zmij` writes no more bytes than this.
const MOST_DIGITS: usize = 24;

struct Decimal {
    digits: [u8; MOST_DIGITS],
    count: usize,
    point: i32,
    negative: bool,
    special: Option<&'static [u8]>,
}

impl Decimal {
    fn new(value: f64, is_shortest: bool) -> Self {
        let mut decimal = Self {
            digits: [b'0'; MOST_DIGITS],
            count: 0,
            point: 0,
            negative: value.is_sign_negative(),
            special: None,
        };
        if !value.is_finite() {
            decimal.special = Some(if value.is_nan() {
                b"NaN"
            } else if decimal.negative {
                b"-Inf"
            } else {
                b"+Inf"
            });
        } else if value == 0.0 {
            decimal.count = 1;
            decimal.point = 1;
        } else if is_shortest {
            // The digits of the standard library differ from Go's in some ties.
            decimal.read(zmij::Buffer::new().format_finite(value.abs()).as_bytes());
        } else {
            let mut text = [0; MOST_DIGITS];
            let mut rest = &mut text[..];
            write!(rest, "{:.1e}", value.abs()).expect("room for two digits and an exponent");
            let unused = rest.len();
            decimal.read(&text[..MOST_DIGITS - unused]);
        }
        decimal
    }

    /// Takes the digits and the place of the point from the text of a positive number.
    fn read(&mut self, text: &[u8]) {
        let mut fraction = false;
        for (index, &byte) in text.iter().enumerate() {
            match byte {
                b'.' => fraction = true,
                b'e' => {
                    let exponent = str::from_utf8(&text[index + 1..]).expect("ASCII");
                    self.point += exponent.parse::<i32>().expect("an exponent");
                    break;
                }
                b'0' if self.count == 0 => self.point -= i32::from(fraction),
                digit => {
                    self.digits[self.count] = digit;
                    self.count += 1;
                    self.point += i32::from(!fraction);
                }
            }
        }
        while self.digits[..self.count].ends_with(b"0") {
            self.count -= 1;
        }
    }
}

/// The value of a sample in an answer of Prometheus's API, without the quotes: fixed notation from 1e-6 to 1e21.
pub fn append_api(output: &mut Vec<u8>, value: f64) {
    if value.is_finite() {
        let mut buffer = zmij::Buffer::new();
        let text = buffer.format_finite(value).as_bytes();
        // Almost every value ends here. `zmij` changes to an exponent earlier than Prometheus.
        if !text.contains(&b'e') {
            output.extend_from_slice(text.strip_suffix(b".0").unwrap_or(text));
            return;
        }
    }
    if (1e-6..1e21).contains(&value.abs()) {
        append_fixed(output, value);
    } else {
        output.extend_from_slice(float_text(value, FloatTextStyle::Shortest).as_bytes());
    }
}

/// Go's shortest fixed notation writes padding directly into its owned destination.
pub fn append_fixed(output: &mut Vec<u8>, value: f64) {
    let decimal = Decimal::new(value, true);
    if let Some(special) = decimal.special {
        output.extend_from_slice(special);
        return;
    }
    if decimal.negative {
        output.push(b'-');
    }
    let digits = &decimal.digits[..decimal.count];
    let point = decimal.point;
    if point > 0 {
        let end = digits.len().min(point as usize);
        output.extend_from_slice(&digits[..end]);
        output.resize(output.len() + point as usize - end, b'0');
    } else {
        output.push(b'0');
    }
    if decimal.count as i32 > point {
        output.push(b'.');
        output.resize(output.len() + (-point).max(0) as usize, b'0');
        output.extend_from_slice(&digits[point.max(0) as usize..]);
    }
}

fn general(
    output: &mut FloatText,
    negative: bool,
    digits: &[u8],
    point: i32,
    mut precision: i32,
    shortest: bool,
) {
    let count = digits.len() as i32;
    let mut exponent_precision = precision;
    if exponent_precision > count && count >= point {
        exponent_precision = count;
    }
    if shortest {
        exponent_precision = 6;
    }
    if negative {
        output.push(b'-');
    }
    let mut exponent = point - 1;
    if exponent < -4 || exponent >= exponent_precision {
        precision = precision.min(count) - 1;
        output.push(digits.first().copied().unwrap_or(b'0'));
        if precision > 0 {
            output.push(b'.');
            let end = count.min(precision + 1);
            if end > 1 {
                output.extend(&digits[1..end as usize]);
            }
            output.zeros(precision + 1 - end.max(1));
        }
        output.push(b'e');
        if count == 0 {
            exponent = 0;
        }
        if exponent < 0 {
            output.push(b'-');
            exponent = -exponent;
        } else {
            output.push(b'+');
        }
        if exponent >= 100 {
            output.push((exponent / 100) as u8 + b'0');
        }
        output.push(((exponent / 10) % 10) as u8 + b'0');
        output.push((exponent % 10) as u8 + b'0');
        return;
    }
    if precision > point {
        precision = count;
    }
    precision = (precision - point).max(0);
    if point > 0 {
        let end = count.min(point);
        output.extend(&digits[..end as usize]);
        output.zeros(point - end);
    } else {
        output.push(b'0');
    }
    if precision > 0 {
        output.push(b'.');
        let leading = precision.min((-point).max(0));
        let offset = point + leading;
        let middle = (precision - leading).min((count - offset).max(0));
        let trailing = (precision - leading - middle).max(0);
        output.zeros(leading);
        output.extend(&digits[offset as usize..(offset + middle) as usize]);
        output.zeros(trailing);
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn original_go_general_rows() {
        // Original internal/strconv/ftoa_test.go assertions, compiled as binary64.
        for (value, style, expected) in [
            (200_000.0, FloatTextStyle::Shortest, "200000"),
            (2_000_000.0, FloatTextStyle::Shortest, "2e+06"),
            (400.0, FloatTextStyle::TwoSignificant, "4e+02"),
            (40.0, FloatTextStyle::TwoSignificant, "40"),
            (0.0004, FloatTextStyle::TwoSignificant, "0.0004"),
            (0.00004, FloatTextStyle::TwoSignificant, "4e-05"),
            (1e23, FloatTextStyle::Shortest, "1e+23"),
            (f64::from_bits(1), FloatTextStyle::Shortest, "5e-324"),
        ] {
            assert_eq!(float_text(value, style).as_str(), expected);
        }
    }

    #[test]
    fn source_specials_and_openmetrics_zero_projection() {
        // Captured original Go and Prometheus model/labels/float.go behaviors.
        for (bits, general, metric) in [
            (0, "0", "0.0"),
            (1 << 63, "-0", "0.0"),
            (0x3ff0_0000_0000_0000, "1", "1.0"),
            (0xbff0_0000_0000_0000, "-1", "-1.0"),
            (0x7ff0_0000_0000_0000, "+Inf", "+Inf"),
            (0xfff0_0000_0000_0000, "-Inf", "-Inf"),
            (0xfff0_0000_0000_0044, "NaN", "NaN"),
        ] {
            let value = f64::from_bits(bits);
            assert_eq!(
                float_text(value, FloatTextStyle::Shortest).as_str(),
                general
            );
            assert_eq!(
                float_text(value, FloatTextStyle::TwoSignificant).as_str(),
                general
            );
            assert_eq!(
                float_text(value, FloatTextStyle::OpenMetrics).as_str(),
                metric
            );
        }
    }

    #[test]
    fn api_values_change_to_an_exponent_where_prometheus_does() {
        for (value, expected) in [
            (0.0, "0"),
            (-0.0, "-0"),
            (-12.5, "-12.5"),
            (1e-5, "0.00001"),
            (1e-6, "0.000001"),
            (9.99e-7, "9.99e-07"),
            (123_456_789_012_345_680.0, "123456789012345680"),
            (999_999_999_999_999_900_000.0, "999999999999999900000"),
            (-1e21, "-1e+21"),
            (f64::NAN, "NaN"),
            (f64::NEG_INFINITY, "-Inf"),
        ] {
            let mut output = Vec::new();
            append_api(&mut output, value);
            assert_eq!(str::from_utf8(&output).unwrap(), expected);
        }
    }

    #[test]
    fn fixed_labels_preserve_specials_and_pad_without_exponent_notation() {
        for (value, expected) in [
            (0.0, "0"),
            (-0.0, "-0"),
            (1e-7, "0.0000001"),
            (2_000_000.0, "2000000"),
            (f64::INFINITY, "+Inf"),
            (f64::NEG_INFINITY, "-Inf"),
            (f64::from_bits(0xfff8_0000_0000_0042), "NaN"),
        ] {
            let mut output = Vec::new();
            append_fixed(&mut output, value);
            assert_eq!(&*output, expected.as_bytes());
        }
        let mut output = Vec::new();
        append_fixed(&mut output, f64::from_bits((1 << 63) | 1));
        let expected = format!("-0.{}5", "0".repeat(323));
        assert_eq!(&*output, expected.as_bytes());
        assert_eq!(output.len(), 327);
    }
}
