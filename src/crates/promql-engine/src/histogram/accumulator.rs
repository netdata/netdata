// SPDX-License-Identifier: GPL-3.0-or-later
// Shared native arithmetic derives from pinned PromQL vector and range SUM/AVG; see NOTICE.
use crate::{
    base::accounting::QueryAccounting,
    histogram::work::{HistogramEvaluationError, HistogramWork},
    histogram::{COUNTER_RESET, FloatHistogramRef, NOT_RESET},
    model::result::{OwnedHistogram, OwnedValue},
    model::value::SampleValueRef,
};

#[derive(Clone, Copy, Eq, PartialEq)]
pub(crate) enum Finalization {
    Range,
    Vector,
}

pub(crate) struct NativeResult {
    pub(crate) value: OwnedHistogram,
    pub(crate) reset_collision: bool,
    pub(crate) reconciled: bool,
}

#[derive(Debug)]
pub(crate) struct NativeAccumulator {
    sum: OwnedHistogram,
    compensation: Option<OwnedHistogram>,
    average: bool,
    incremental: bool,
    reset_seen: bool,
    not_reset_seen: bool,
    reconciled: bool,
}

impl NativeAccumulator {
    pub(crate) fn new(average: bool, sum: OwnedHistogram) -> Self {
        let hint = sum.as_ref().reset_hint;
        Self {
            sum,
            compensation: None,
            average,
            incremental: false,
            reset_seen: hint == COUNTER_RESET,
            not_reset_seen: hint == NOT_RESET,
            reconciled: false,
        }
    }

    pub(crate) fn add_with(
        &mut self,
        value: FloatHistogramRef<'_>,
        count: f64,
        work: HistogramWork<'_>,
    ) -> Result<bool, HistogramEvaluationError> {
        work.step(1);
        self.reset_seen |= value.reset_hint == COUNTER_RESET;
        self.not_reset_seen |= value.reset_hint == NOT_RESET;
        let reconciled = if !self.average {
            self.sum
                .kahan_add_with(value, &mut self.compensation, work)?
                .nhcb_bounds_reconciled
        } else {
            let mut reconciled = false;
            if !self.incremental {
                let mut trial_sum = self.sum.copy_with(work);
                let mut trial_compensation = self
                    .compensation
                    .as_ref()
                    .map(|value| value.copy_with(work));
                reconciled |= trial_sum
                    .kahan_add_with(value, &mut trial_compensation, work)?
                    .nhcb_bounds_reconciled;
                if !trial_sum.has_overflow_with(work) {
                    self.sum = trial_sum;
                    self.compensation = trial_compensation;
                    self.reconciled |= reconciled;
                    return Ok(reconciled);
                }
                drop(trial_sum);
                drop(trial_compensation);
                self.incremental = true;
                let mut mean = self.sum.copy_with(work);
                mean.div_with_work(count - 1.0, work);
                self.sum = mean;
                if let Some(compensation) = &mut self.compensation {
                    compensation.div_with_work(count - 1.0, work);
                }
            }
            let q = (count - 1.0) / count;
            if let Some(compensation) = &mut self.compensation {
                compensation.mul_with_work(q, work);
            }
            let OwnedValue::Histogram(mut to_add) =
                OwnedValue::copy_from_with(SampleValueRef::FloatHistogram(value), work)
            else {
                unreachable!()
            };
            to_add.div_with_work(count, work);
            self.sum.mul_with_work(q, work);
            reconciled |= self
                .sum
                .kahan_add_with(to_add.as_ref(), &mut self.compensation, work)?
                .nhcb_bounds_reconciled;
            reconciled
        };
        self.reconciled |= reconciled;
        Ok(reconciled)
    }

    pub(crate) fn finish(
        mut self,
        count: f64,
        policy: Finalization,
        account: &QueryAccounting,
    ) -> Result<NativeResult, HistogramEvaluationError> {
        account.work(1);
        if self.average && !self.incremental {
            self.sum.div_with_work(count, HistogramWork::new(account));
            if let Some(compensation) = &mut self.compensation {
                compensation.div_with_work(count, HistogramWork::new(account));
            }
        }
        if let Some(compensation) = &self.compensation {
            let result =
                self.sum
                    .arithmetic_with(compensation.as_ref(), false, HistogramWork::new(account));
            // Vector aggregation ignores final correction flags; range SUM retains them.
            match result {
                Err(HistogramEvaluationError::Source(error)) => {
                    return Err(HistogramEvaluationError::Source(error));
                }
                Err(error) if policy == Finalization::Range => return Err(error),
                Ok(flags) if policy == Finalization::Range && !self.average => {
                    self.reconciled |= flags.nhcb_bounds_reconciled;
                }
                _ => (),
            }
        }
        Ok(NativeResult {
            value: self.sum,
            reset_collision: self.reset_seen && self.not_reset_seen,
            reconciled: self.reconciled,
        })
    }
}
