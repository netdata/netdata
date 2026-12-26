// SPDX-License-Identifier: GPL-3.0-or-later
// Float-only pointwise functions follow pinned promql/functions.go; see NOTICE.
use go_std::math;
use go_std::time::{CalendarFunction, float_seconds};

#[derive(Clone, Copy, Debug)]
pub(crate) enum FloatFunction {
    Abs,
    Ceil,
    Floor,
    Exp,
    Sqrt,
    Ln,
    Log2,
    Log10,
    Sin,
    Cos,
    Tan,
    Asin,
    Acos,
    Atan,
    Sinh,
    Cosh,
    Tanh,
    Asinh,
    Acosh,
    Atanh,
    Rad,
    Deg,
    Sgn,
    Round,
    Clamp,
    ClampMin,
    ClampMax,
    Calendar(CalendarFunction),
}

fn calendar_function(name: &str) -> Option<CalendarFunction> {
    Some(match name {
        "days_in_month" => CalendarFunction::DaysInMonth,
        "day_of_month" => CalendarFunction::DayOfMonth,
        "day_of_week" => CalendarFunction::DayOfWeek,
        "day_of_year" => CalendarFunction::DayOfYear,
        "hour" => CalendarFunction::Hour,
        "minute" => CalendarFunction::Minute,
        "month" => CalendarFunction::Month,
        "year" => CalendarFunction::Year,
        _ => return None,
    })
}

impl FloatFunction {
    // PromQL uses a rounding quantum of one when the optional argument is absent.
    pub(crate) const DEFAULT_PARAMETERS: [f64; 2] = [1.0, 0.0];

    pub(crate) fn parse(name: &str) -> Option<Self> {
        Some(match name {
            "abs" => Self::Abs,
            "ceil" => Self::Ceil,
            "floor" => Self::Floor,
            "exp" => Self::Exp,
            "sqrt" => Self::Sqrt,
            "ln" => Self::Ln,
            "log2" => Self::Log2,
            "log10" => Self::Log10,
            "sin" => Self::Sin,
            "cos" => Self::Cos,
            "tan" => Self::Tan,
            "asin" => Self::Asin,
            "acos" => Self::Acos,
            "atan" => Self::Atan,
            "sinh" => Self::Sinh,
            "cosh" => Self::Cosh,
            "tanh" => Self::Tanh,
            "asinh" => Self::Asinh,
            "acosh" => Self::Acosh,
            "atanh" => Self::Atanh,
            "rad" => Self::Rad,
            "deg" => Self::Deg,
            "sgn" => Self::Sgn,
            "round" => Self::Round,
            "clamp" => Self::Clamp,
            "clamp_min" => Self::ClampMin,
            "clamp_max" => Self::ClampMax,
            _ => Self::Calendar(calendar_function(name)?),
        })
    }

    pub(crate) fn at_time(self, time_ms: i64) -> Option<f64> {
        if let Self::Calendar(function) = self {
            Some(function.apply(time_ms / 1000))
        } else {
            None
        }
    }

    pub(crate) fn apply(self, value: f64, parameters: [f64; 2]) -> Option<f64> {
        use std::f64::consts::PI;
        Some(match self {
            Self::Abs => value.abs(),
            Self::Ceil => math::ceil(value),
            Self::Floor => math::floor(value),
            Self::Exp => math::exp(value),
            Self::Sqrt => math::sqrt(value),
            Self::Ln => math::log(value),
            Self::Log2 => math::log2(value),
            Self::Log10 => math::log10(value),
            Self::Sin => math::sin(value),
            Self::Cos => math::cos(value),
            Self::Tan => math::tan(value),
            Self::Asin => math::asin(value),
            Self::Acos => math::acos(value),
            Self::Atan => math::atan(value),
            Self::Sinh => math::sinh(value),
            Self::Cosh => math::cosh(value),
            Self::Tanh => math::tanh(value),
            Self::Asinh => math::asinh(value),
            Self::Acosh => math::acosh(value),
            Self::Atanh => math::atanh(value),
            Self::Rad => math::source_div(math::source_mul(value, PI), 180.0),
            Self::Deg => math::source_div(math::source_mul(value, 180.0), PI),
            Self::Sgn => {
                if value < 0.0 {
                    -1.0
                } else if value > 0.0 {
                    1.0
                } else {
                    value
                }
            }
            Self::Round => {
                let inverse = math::source_div(1.0, parameters[0]);
                math::source_div(
                    math::floor(math::source_add(math::source_mul(value, inverse), 0.5)),
                    inverse,
                )
            }
            Self::Clamp | Self::ClampMin | Self::ClampMax => {
                let (min, max) = match self {
                    Self::Clamp => (parameters[0], parameters[1]),
                    Self::ClampMin => (parameters[0], f64::INFINITY),
                    Self::ClampMax => (f64::NEG_INFINITY, parameters[0]),
                    _ => unreachable!(),
                };
                if max < min {
                    return None;
                }
                math::max(min, math::min(max, value))
            }
            Self::Calendar(function) => function.apply(float_seconds(value)),
        })
    }
}

#[cfg(feature = "fixtures")]
pub fn fixture(name: &str, value: f64, parameters: [f64; 2]) -> Option<f64> {
    FloatFunction::parse(name)?.apply(value, parameters)
}

#[cfg(feature = "fixtures")]
pub fn time_fixture(name: &str, time_ms: i64) -> Option<f64> {
    FloatFunction::parse(name)?.at_time(time_ms)
}
