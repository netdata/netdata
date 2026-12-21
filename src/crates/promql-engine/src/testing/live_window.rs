// SPDX-License-Identifier: GPL-3.0-or-later
//! Kernel tests read one window of one series through the evaluator's streaming reader.
use crate::{
    base::accounting::QueryAccounting,
    base::statistics::weight,
    eval::{execution::ExecutionError, matrix_reader::window_value, streaming::open_cursor},
    model::value::{SampleRef, SampleValueRef},
    plan::evaluator::EvaluationError,
    storage::{Control, Series, StorageError, TimeBounds},
};

/// A range kernel as the streaming evaluator drives it: members in source order, then a
/// completion check that may ask for another pass over the same retained window.
pub(crate) trait WindowKernel {
    type Output;
    fn receive(
        &mut self,
        sample: SampleRef<'_>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), StorageError>;
    /// None requests another pass over the same window.
    fn finish_pass(
        &mut self,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Option<Self::Output>, StorageError>;
}

/// Read `bounds` once with the streaming reader, crediting each non-stale member, and replay
/// the retained window for every further pass. A histogram older than the window end is seen
/// in the representation a single-window evaluation retains.
pub(crate) fn evaluate<S: Series, K: WindowKernel>(
    series: &S,
    bounds: TimeBounds,
    kernel: &mut K,
    control: &Control,
    account: &QueryAccounting,
) -> Result<K::Output, StorageError> {
    let end_ms = bounds.end_ms;
    let mut reader = open_cursor(series, bounds, control, account)?;
    let mut failure = None;
    let forward = reader.advance_to(end_ms, control, account, |sample, _| {
        let sample = view(sample, end_ms);
        if !sample.value.is_stale() {
            account.samples_read(weight(sample.value));
        }
        kernel
            .receive(sample, control, account)
            .map_err(|error| keep(&mut failure, error))
    });
    finish(forward, &mut failure)?;
    loop {
        if let Some(output) = kernel.finish_pass(control, account)? {
            return Ok(output);
        }
        let replay = reader.replay(bounds, control, account, |sample, _| {
            kernel
                .receive(view(sample, end_ms), control, account)
                .map_err(|error| keep(&mut failure, error))
        });
        finish(replay, &mut failure)?;
    }
}

fn view(sample: SampleRef<'_>, end_ms: i64) -> SampleRef<'_> {
    if !matches!(sample.value, SampleValueRef::FloatHistogram(_)) {
        return sample;
    }
    SampleRef {
        value: window_value(sample.value, sample.time_ms, end_ms),
        ..sample
    }
}

// The reader reports kernel errors through its own error type; keep the kernel's exact value.
fn keep(failure: &mut Option<StorageError>, error: StorageError) -> ExecutionError {
    *failure = Some(error);
    ExecutionError::Internal
}

fn finish(
    result: Result<(), ExecutionError>,
    failure: &mut Option<StorageError>,
) -> Result<(), StorageError> {
    match result {
        Ok(()) => Ok(()),
        Err(ExecutionError::Internal) => Err(failure.take().expect("kernel failure")),
        Err(ExecutionError::Evaluation(EvaluationError::Storage(error))) => Err(error),
        Err(ExecutionError::Evaluation(EvaluationError::Interrupted(error))) => {
            Err(StorageError::Interrupted(error))
        }
        Err(error) => panic!("unexpected streaming reader error: {error:?}"),
    }
}
