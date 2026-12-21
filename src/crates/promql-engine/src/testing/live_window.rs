// SPDX-License-Identifier: GPL-3.0-or-later
//! A test driver for range kernels: one window of one series, read through the evaluator's
//! streaming reader and fed to the kernel's own `receive` and `finish_pass`.
//!
//! What it pins: the kernel's values, annotations and errors, the number of passes the kernel
//! asks for, and what the kernel itself owns (its sample leases and workspace, and their release).
//!
//! It is not the evaluator, so it pins no figure of the product's own sequence:
//! - it credits no `samples_read` (the evaluator credits each forward member through its `Row`);
//! - it opens one cursor per call, has no moving window and releases nothing before the end, so the
//!   cursor counts and the pages it holds (`BorrowedView`, `ProviderHeld`, `SharedCacheReference`)
//!   are its own;
//! - the forward read is the kernel's first pass, while the evaluator reads the window forward and
//!   then replays it for every pass, so `samples_fetched` differs;
//! - the reader's `advance_to` and `replay` are test wrappers over the production `next_until` and
//!   `window_row`, and pages come from the test storage's `PageVector` bridge.
//!
//! Its error order is the evaluator's: during the forward read a kernel error is kept, the kernel
//! receives nothing more, and the read finishes, so a later reader or provider error wins; a replay
//! pass stops at the first kernel error.
//!
//! Figures of the product belong in tests through `Engine` (`eval/execution/operators/tests`).
use crate::{
    base::accounting::QueryAccounting,
    eval::{execution::ExecutionError, matrix_reader::window_value, series::open_cursor},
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

/// Read `bounds` once with the streaming reader and replay the retained window for every
/// further pass. A histogram older than the window end is seen in the representation a
/// single-window evaluation retains.
pub(crate) fn evaluate<S: Series, K: WindowKernel>(
    series: &S,
    bounds: TimeBounds,
    kernel: &mut K,
    control: &Control,
    account: &QueryAccounting,
) -> Result<K::Output, StorageError> {
    evaluate_passes(series, bounds, kernel, control, account).map(|(output, _)| output)
}

/// As `evaluate`, with the number of passes the kernel asked for.
pub(crate) fn evaluate_passes<S: Series, K: WindowKernel>(
    series: &S,
    bounds: TimeBounds,
    kernel: &mut K,
    control: &Control,
    account: &QueryAccounting,
) -> Result<(K::Output, u64), StorageError> {
    let end_ms = bounds.end_ms;
    let mut reader = open_cursor(series, bounds, control, account)?;
    let mut failure = None;
    let forward = reader.advance_to(end_ms, control, account, |sample, _| {
        if failure.is_none() {
            failure = kernel.receive(view(sample, end_ms), control, account).err();
        }
        Ok(())
    });
    finish(forward, &mut None)?;
    if let Some(error) = failure {
        return Err(error);
    }
    let mut passes = 1;
    loop {
        if let Some(output) = kernel.finish_pass(control, account)? {
            return Ok((output, passes));
        }
        passes += 1;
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
