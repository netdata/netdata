// SPDX-License-Identifier: GPL-3.0-or-later
// The syntax of Go 1.27.1 internal/strconv/atof.go and atoi.go; see NOTICE. The standard library finds the value.

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum FloatError {
    Syntax,
    Range,
}

impl FloatError {
    pub fn description(self) -> &'static str {
        match self {
            Self::Syntax => "invalid syntax",
            Self::Range => "value out of range",
        }
    }
}

#[derive(Clone, Copy, Debug)]
pub struct ParsedFloat {
    pub value: f64,
    pub error: Option<FloatError>,
}

impl ParsedFloat {
    fn syntax() -> Self {
        Self {
            value: 0.0,
            error: Some(FloatError::Syntax),
        }
    }
}

/// The value of a hexadecimal digit, or 16.
pub fn digit(byte: u8) -> u32 {
    match byte {
        b'0'..=b'9' => u32::from(byte - b'0'),
        b'a'..=b'f' => u32::from(byte - b'a' + 10),
        b'A'..=b'F' => u32::from(byte - b'A' + 10),
        _ => 16,
    }
}

fn decimal(input: &[u8]) -> ParsedFloat {
    let is_digit = |byte: Option<&u8>| byte.is_some_and(u8::is_ascii_digit);
    let mut text = String::with_capacity(input.len());
    let mut exponent = None::<u32>;
    for (index, &byte) in input.iter().enumerate() {
        match byte {
            b'_' if index > 0
                && is_digit(input.get(index - 1))
                && is_digit(input.get(index + 1)) =>
            {
                continue;
            }
            b'0'..=b'9' => match &mut exponent {
                // As in Go, an exponent takes no more digits after 10000. This is not a limit of its value.
                Some(value) if *value >= 10000 => continue,
                Some(value) => *value = *value * 10 + u32::from(byte - b'0'),
                None => {}
            },
            b'e' | b'E' => exponent = Some(0),
            b'+' | b'-' | b'.' => {}
            _ => return ParsedFloat::syntax(),
        }
        text.push(char::from(byte));
    }
    match text.parse::<f64>() {
        Err(_) => ParsedFloat::syntax(),
        Ok(value) => ParsedFloat {
            value,
            error: value.is_infinite().then_some(FloatError::Range),
        },
    }
}

fn underscore_ok(input: &[u8], start: usize) -> bool {
    let mut previous_digit = true; // The hexadecimal prefix counts as a digit.
    let mut pending = false;
    for &byte in &input[start..] {
        if digit(byte) < 16 {
            previous_digit = true;
            pending = false;
        } else if byte == b'_' {
            if !previous_digit {
                return false;
            }
            previous_digit = false;
            pending = true;
        } else {
            if pending {
                return false;
            }
            previous_digit = false;
        }
    }
    !pending
}

fn hexadecimal(input: &[u8], sign: usize) -> ParsedFloat {
    let negative = input.first() == Some(&b'-');
    let start = sign + 2;
    let mut position = start;
    let mut mantissa = 0u64;
    let mut stored = 0;
    let mut digits = 0i128;
    let mut point = 0i128;
    let mut saw_digits = false;
    let mut saw_dot = false;
    let mut underscores = false;
    let mut truncated = false;
    while let Some(&byte) = input.get(position) {
        if byte == b'_' {
            underscores = true;
        } else if byte == b'.' {
            if saw_dot {
                break;
            }
            saw_dot = true;
            point = digits;
        } else {
            let value = digit(byte);
            if value == 16 {
                break;
            }
            saw_digits = true;
            if value == 0 && digits == 0 {
                point -= 1;
            } else {
                digits += 1;
                if stored < 16 {
                    mantissa = (mantissa << 4) | u64::from(value);
                    stored += 1;
                } else if value != 0 {
                    truncated = true;
                }
            }
        }
        position += 1;
    }
    if !saw_digits {
        return ParsedFloat::syntax();
    }
    if !saw_dot {
        point = digits;
    }
    // Wide positions keep the fixed-state scanner independent of input length.
    point *= 4;
    if !matches!(input.get(position), Some(b'p' | b'P')) {
        return ParsedFloat::syntax();
    }
    position += 1;
    let negative_exponent = input.get(position) == Some(&b'-');
    if matches!(input.get(position), Some(b'+' | b'-')) {
        position += 1;
    }
    if !input.get(position).is_some_and(u8::is_ascii_digit) {
        return ParsedFloat::syntax();
    }
    let mut exponent = 0;
    while let Some(&byte) = input.get(position) {
        if byte == b'_' {
            underscores = true;
        } else if byte.is_ascii_digit() {
            if exponent < 10000 {
                exponent = exponent * 10 + i128::from(byte - b'0');
            }
        } else {
            break;
        }
        position += 1;
    }
    if position != input.len() || (underscores && !underscore_ok(input, start)) {
        return ParsedFloat::syntax();
    }
    point += if negative_exponent {
        -exponent
    } else {
        exponent
    };
    let mut exponent = if mantissa == 0 { 0 } else { point - stored * 4 };
    exponent += 52;
    while mantissa != 0 && mantissa >> 54 == 0 {
        mantissa <<= 1;
        exponent -= 1;
    }
    if truncated {
        mantissa |= 1;
    }
    while mantissa >> 55 != 0 {
        mantissa = (mantissa >> 1) | (mantissa & 1);
        exponent += 1;
    }
    while mantissa > 1 && exponent < -1024 {
        mantissa = (mantissa >> 1) | (mantissa & 1);
        exponent += 1;
    }
    // Keep the sticky bit until the single final ties-to-even rounding.
    let mut round = mantissa & 3;
    mantissa >>= 2;
    round |= mantissa & 1;
    exponent += 2;
    if round == 3 {
        mantissa += 1;
        if mantissa == 1 << 53 {
            mantissa >>= 1;
            exponent += 1;
        }
    }
    if mantissa >> 52 == 0 {
        exponent = -1023;
    }
    let error = if exponent > 1023 {
        mantissa = 1 << 52;
        exponent = 1024;
        Some(FloatError::Range)
    } else {
        None
    };
    let bits = (mantissa & ((1 << 52) - 1))
        | ((((exponent + 1023) as u64) & 0x7ff) << 52)
        | (u64::from(negative) << 63);
    ParsedFloat {
        value: f64::from_bits(bits),
        error,
    }
}

/// Float-only conversion for labels and NUMBER's fallback; syntax failure retains zero.
pub fn parse_float(input: &[u8]) -> ParsedFloat {
    let special = if input.eq_ignore_ascii_case(b"nan") {
        Some(f64::from_bits(0x7ff8_0000_0000_0001))
    } else if [b"inf".as_slice(), b"infinity", b"+inf", b"+infinity"]
        .iter()
        .any(|name| input.eq_ignore_ascii_case(name))
    {
        Some(f64::INFINITY)
    } else if [b"-inf".as_slice(), b"-infinity"]
        .iter()
        .any(|name| input.eq_ignore_ascii_case(name))
    {
        Some(f64::NEG_INFINITY)
    } else {
        None
    };
    if let Some(value) = special {
        return ParsedFloat { value, error: None };
    }
    let sign = usize::from(matches!(input.first(), Some(b'+' | b'-')));
    if input.get(sign) == Some(&b'0') && matches!(input.get(sign + 1), Some(b'x' | b'X')) {
        return hexadecimal(input, sign);
    }
    decimal(input)
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn decimal_source_exponent_prefix_freezing_preserves_cancellation() {
        // Original Go readFloat stops accumulating after the exponent reaches 10000.
        let input = [b"1".as_slice(), &vec![b'0'; 10000], b"e-100000"].concat();
        let parsed = parse_float(&input);
        assert_eq!(
            (parsed.value.to_bits(), parsed.error),
            (0x3ff0_0000_0000_0000, None)
        );
    }

    #[test]
    fn a_long_integer_keeps_its_magnitude() {
        // Go counts only the first 800 digits before the point here and gets 0.1.
        let zeros = vec![b'0'; 781];
        for (sign, end) in [
            ("", "e-800"),
            ("-", "e-800"),
            ("", ".e-800"),
            ("-", ".5e-800"),
        ] {
            let digits = b"10000000000000001111";
            let input = [sign.as_bytes(), digits, &zeros, end.as_bytes()].concat();
            let parsed = parse_float(&input);
            assert_eq!(
                (parsed.value.abs().to_bits(), parsed.error),
                (0x3ff0_0000_0000_0001, None)
            );
            assert_eq!(parsed.value.is_sign_negative(), !sign.is_empty());
        }
        // Go gets a finite value here, for the same reason.
        let input = [b"1797693134862315807".as_slice(), &[b'9'; 800], b"e-510"].concat();
        let parsed = parse_float(&input);
        assert_eq!(
            (parsed.value, parsed.error),
            (f64::INFINITY, Some(FloatError::Range))
        );
    }

    #[test]
    fn a_decimal_text_has_the_syntax_of_go() {
        for (input, value) in [
            ("1_000.2_5e1_0", 1000.25e10),
            ("+.5", 0.5),
            ("5.", 5.0),
            ("1E-400", 0.0),
        ] {
            let parsed = parse_float(input.as_bytes());
            assert_eq!((parsed.value, parsed.error), (value, None), "{input}");
        }
        for input in [
            "", "-", ".", "e1", "1e", "1e+", "1e5.5", "1.2.3", "1+2", "--1", "_1", "1_", "1__0",
            "1_.5", "1._5", "1_e5", "1e_5", "1e+_5", "1f",
        ] {
            let error = parse_float(input.as_bytes()).error;
            assert_eq!(error, Some(FloatError::Syntax), "{input}");
        }
    }

    #[test]
    fn float_only_labels_preserve_zero_and_do_not_use_integer_radices() {
        for (input, bits, error) in [
            (b"010".as_slice(), 0x4024_0000_0000_0000, None),
            (b"-0", 0x8000_0000_0000_0000, None),
            (b"0x10", 0, Some(FloatError::Syntax)),
            (b"0x_1p0", 0x3ff0_0000_0000_0000, None),
            (b"+NaN", 0, Some(FloatError::Syntax)),
            (b"NaN", 0x7ff8_0000_0000_0001, None),
            (b"-Inf", 0xfff0_0000_0000_0000, None),
            (b"0x1p1024", 0x7ff0_0000_0000_0000, Some(FloatError::Range)),
            (b"0x1p1024x", 0, Some(FloatError::Syntax)),
            (b"1e99999x", 0, Some(FloatError::Syntax)),
            (b" 1", 0, Some(FloatError::Syntax)),
            (b"1\x00", 0, Some(FloatError::Syntax)),
            (b"1\xff", 0, Some(FloatError::Syntax)),
        ] {
            let parsed = parse_float(input);
            assert_eq!(
                (parsed.value.to_bits(), parsed.error),
                (bits, error),
                "{input:?}"
            );
        }
    }

    #[test]
    fn hexadecimal_rounding_retains_subnormal_and_late_sticky_bits() {
        for (input, bits) in [
            (b"0x1.00000000000008p0".as_slice(), 0x3ff0_0000_0000_0000),
            (b"0x1.000000000000081p0", 0x3ff0_0000_0000_0001),
            (b"0x1.00000000000018p0", 0x3ff0_0000_0000_0002),
            (b"0x0.00000000000008p-1022", 0),
            (b"-0x0.00000000000008p-1022", 0x8000_0000_0000_0000),
            (b"0x0.000000000000081p-1022", 1),
            (b"0x0.00000000000058p-1022", 6),
            (b"0x1.fffffffffffff7fffp1023", 0x7fef_ffff_ffff_ffff),
        ] {
            let parsed = parse_float(input);
            assert_eq!(
                (parsed.value.to_bits(), parsed.error),
                (bits, None),
                "{input:?}"
            );
        }
        let input = [b"0x1.00000000000008".as_slice(), &vec![b'0'; 10000], b"1p0"].concat();
        let parsed = parse_float(&input);
        assert_eq!(parsed.value.to_bits(), 0x3ff0_0000_0000_0001);
        assert_eq!(parsed.error, None);
    }

    #[test]
    fn a_long_fraction_of_zeros_keeps_the_value() {
        let input = [b"1.".as_slice(), &vec![b'0'; 4096]].concat();
        let parsed = parse_float(&input);
        assert_eq!((parsed.value, parsed.error), (1.0, None));
    }
}
