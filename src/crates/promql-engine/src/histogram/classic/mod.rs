// SPDX-License-Identifier: GPL-3.0-or-later
// Classic histogram kernels derive from Prometheus promql/quantile.go; see NOTICE.
pub(crate) mod mutation;
pub(crate) mod replay;

use std::cmp::Ordering;

use crate::support::numerical::almost_equal;
use go_std::math::source_mul;
use go_std::math::{source_add, source_div, source_sub};

pub(crate) const NAN: f64 = f64::from_bits(0x7ff8_0000_0000_0001);

#[derive(Clone, Copy, Debug)]
pub struct ClassicBucket {
    pub upper_bound: f64,
    pub count: f64,
}

#[derive(Clone, Copy, Debug)]
pub struct BucketQuantileResult {
    pub value: f64,
    pub forced_monotonicity: bool,
    pub fixed_precision: bool,
    pub min_bound: f64,
    pub max_bound: f64,
    pub max_decrease: f64,
}

impl BucketQuantileResult {
    pub(crate) fn new(value: f64) -> Self {
        Self {
            value,
            forced_monotonicity: false,
            fixed_precision: false,
            min_bound: 0.0,
            max_bound: 0.0,
            max_decrease: 0.0,
        }
    }
}

pub(crate) fn bound_order(left: f64, right: f64) -> Ordering {
    if left < right {
        Ordering::Less
    } else if left > right {
        Ordering::Greater
    } else {
        Ordering::Equal
    }
}

pub(crate) fn coalesced_count(previous: f64, arriving: f64) -> f64 {
    source_add(arriving, previous)
}

#[derive(Clone, Copy)]
pub(crate) enum CountCorrection {
    KeepState,
    UsePrevious,
    AdvancePrevious,
}

pub(crate) fn count_correction(
    current: f64,
    bound: f64,
    previous: &mut f64,
    result: &mut BucketQuantileResult,
) -> CountCorrection {
    if current == *previous {
        return CountCorrection::KeepState;
    }
    if almost_equal(*previous, current, 1e-12) {
        result.fixed_precision = true;
        return CountCorrection::UsePrevious;
    }
    if current < *previous {
        result.forced_monotonicity = true;
        if bound < result.min_bound {
            result.min_bound = bound;
        }
        if bound > result.max_bound {
            result.max_bound = bound;
        }
        let decrease = *previous - current;
        if decrease > result.max_decrease {
            result.max_decrease = decrease;
        }
        return CountCorrection::UsePrevious;
    }
    *previous = current;
    CountCorrection::AdvancePrevious
}

pub(crate) fn corrected_count(
    current: f64,
    bound: f64,
    previous: &mut f64,
    result: &mut BucketQuantileResult,
) -> f64 {
    match count_correction(current, bound, previous, result) {
        CountCorrection::UsePrevious => *previous,
        CountCorrection::KeepState | CountCorrection::AdvancePrevious => current,
    }
}

pub(crate) fn quantile_interpolate(
    mut rank: f64,
    bucket: ClassicBucket,
    previous: Option<ClassicBucket>,
) -> f64 {
    let mut count = bucket.count;
    let start = previous.map_or(0.0, |bucket| bucket.upper_bound);
    {
        if let Some(previous) = previous {
            count = source_sub(count, previous.count);
            rank = source_sub(rank, previous.count);
        }
        let width = source_sub(bucket.upper_bound, start);
        source_add(source_mul(width, source_div(rank, count)), start)
    }
}

pub(crate) struct FractionRanks {
    lower: f64,
    upper: f64,
    rank: f64,
    lower_rank: f64,
    upper_rank: f64,
    lower_set: bool,
    upper_set: bool,
    previous_bound: Option<f64>,
}

impl FractionRanks {
    pub(crate) fn new(lower: f64, upper: f64) -> Self {
        Self {
            lower,
            upper,
            rank: 0.0,
            lower_rank: 0.0,
            upper_rank: 0.0,
            lower_set: false,
            upper_set: false,
            previous_bound: None,
        }
    }

    pub(crate) fn push(&mut self, bucket: ClassicBucket) -> bool {
        let lower_bound = match self.previous_bound {
            Some(bound) => bound,
            None if bucket.upper_bound <= 0.0 => f64::NEG_INFINITY,
            None => 0.0,
        };
        self.previous_bound = Some(bucket.upper_bound);
        if !self.lower_set && lower_bound >= self.lower {
            self.lower_rank = self.rank;
            self.lower_set = true;
        }
        if !self.upper_set && lower_bound >= self.upper {
            self.upper_rank = self.rank;
            self.upper_set = true;
        }
        if self.lower_set && self.upper_set {
            return true;
        }
        if !self.lower_set && lower_bound < self.lower && bucket.upper_bound > self.lower {
            self.lower_rank =
                fraction_interpolate(self.lower, lower_bound, bucket, self.rank, false);
            self.lower_set = true;
        }
        if !self.upper_set && lower_bound < self.upper && bucket.upper_bound > self.upper {
            self.upper_rank =
                fraction_interpolate(self.upper, lower_bound, bucket, self.rank, true);
            self.upper_set = true;
        }
        if self.lower_set && self.upper_set {
            return true;
        }
        self.rank = bucket.count;
        false
    }

    pub(crate) fn finish(&self, count: f64) -> f64 {
        let lower = if !self.lower_set || self.lower_rank > count {
            count
        } else {
            self.lower_rank
        };
        let upper = if !self.upper_set || self.upper_rank > count {
            count
        } else {
            self.upper_rank
        };
        source_div(source_sub(upper, lower), count)
    }
}

fn fraction_interpolate(
    value: f64,
    lower: f64,
    bucket: ClassicBucket,
    rank: f64,
    upper: bool,
) -> f64 {
    if lower == f64::NEG_INFINITY {
        return bucket.count;
    }
    {
        let product = source_div(
            source_mul(source_sub(value, lower), source_sub(bucket.count, rank)),
            source_sub(bucket.upper_bound, lower),
        );
        // The two original Go call sites use different ADD destinations.
        if upper {
            source_add(rank, product)
        } else {
            source_add(product, rank)
        }
    }
}
