// SPDX-License-Identifier: GPL-3.0-or-later
use crate::{
    accounting::{AccountedVec, QueryAccounting},
    histogram::HistogramError,
    storage::{Control, Interrupted, StorageError},
};

#[derive(Clone, Copy, Default)]
pub(crate) struct HistogramWork<'a> {
    control: Option<&'a Control>,
    account: Option<&'a QueryAccounting>,
    #[cfg(any(test, feature = "qualification"))]
    row: Option<&'a crate::streaming::Row<'a>>,
}
impl<'a> HistogramWork<'a> {
    pub(crate) fn new(control: &'a Control, account: &'a QueryAccounting) -> Self {
        Self {
            control: Some(control),
            account: Some(account),
            #[cfg(any(test, feature = "qualification"))]
            row: None,
        }
    }
    pub(crate) fn accounting(account: &'a QueryAccounting) -> Self {
        Self {
            control: None,
            account: Some(account),
            #[cfg(any(test, feature = "qualification"))]
            row: None,
        }
    }

    #[cfg(any(test, feature = "qualification"))]
    pub(crate) fn streaming(row: &'a crate::streaming::Row<'a>) -> Self {
        Self {
            control: Some(row.control),
            account: Some(row.account),
            row: Some(row),
        }
    }
    pub(crate) fn account(self) -> &'a QueryAccounting {
        self.account.expect("histogram work account")
    }
    pub(crate) fn control(self) -> &'a Control {
        self.control.expect("histogram work control")
    }
    pub(crate) fn check(self) -> Result<(), Interrupted> {
        #[cfg(any(test, feature = "qualification"))]
        if self.row.is_some() {
            return Ok(());
        }
        self.control().check()
    }
    pub(crate) fn check_cancelled(self) -> Result<(), Interrupted> {
        #[cfg(any(test, feature = "qualification"))]
        if self.row.is_some() {
            return Ok(());
        }
        self.control().check_cancelled()
    }
    pub(crate) fn charge(self, units: u64) {
        #[cfg(any(test, feature = "qualification"))]
        if let Some(row) = self.row {
            row.work(units);
            return;
        }
        self.account().work(units);
    }
    pub(crate) fn samples_read(self, units: u64) {
        #[cfg(any(test, feature = "qualification"))]
        if let Some(row) = self.row {
            row.samples_read(units);
            return;
        }
        self.account().samples_read(units);
    }

    /// Cancellation-only variant for constant-time work inside loops that own deadline checks.
    pub(crate) fn step_cancellable(self, units: usize) -> Result<(), Interrupted> {
        #[cfg(any(test, feature = "qualification"))]
        if let Some(row) = self.row {
            row.work(units as u64);
            return Ok(());
        }
        if let Some(control) = self.control {
            control.check_cancelled()?;
        }
        if let Some(account) = self.account {
            account.work(units as u64);
        }
        Ok(())
    }
    #[cfg_attr(test, track_caller)]
    pub(crate) fn step(self, units: usize) -> Result<(), Interrupted> {
        #[cfg(any(test, feature = "qualification"))]
        if let Some(row) = self.row {
            row.work(units as u64);
            return Ok(());
        }
        if let Some(control) = self.control {
            control.check()?;
        }
        if let Some(account) = self.account {
            account.work(units as u64);
        }
        Ok(())
    }
    pub(crate) fn source(
        self,
        arguments: std::fmt::Arguments<'_>,
        wrapped: bool,
    ) -> HistogramEvaluationError {
        let message = if wrapped && self.control.is_some() {
            self.diagnostic(format_args!("unexpected error: {arguments}"))
        } else {
            self.diagnostic(arguments)
        };
        match message {
            Ok(message) => {
                HistogramEvaluationError::Source(StorageError::Runtime { wrapped, message })
            }
            Err(error) => error.into(),
        }
    }
    pub(crate) fn index_error(self, index: i64, length: usize) -> HistogramEvaluationError {
        if index < 0 {
            self.source(
                format_args!("runtime error: index out of range [{index}]"),
                true,
            )
        } else {
            self.source(
                format_args!("runtime error: index out of range [{index}] with length {length}"),
                true,
            )
        }
    }
    fn diagnostic(
        self,
        arguments: std::fmt::Arguments<'_>,
    ) -> Result<AccountedVec<u8>, Interrupted> {
        match (self.control, self.account) {
            (Some(control), Some(account)) => {
                crate::binary_labels::formatted(arguments, control, account)
            }
            (None, None) => {
                use std::fmt::Write;
                let mut message = AccountedVec::new_in(None);
                message
                    .write_fmt(arguments)
                    .expect("inert diagnostic writer");
                Ok(message)
            }
            _ => unreachable!("complete histogram work capability"),
        }
    }
}

#[derive(Debug, PartialEq)]
pub(crate) enum HistogramEvaluationError {
    Arithmetic(HistogramError),
    Interrupted(Interrupted),
    Source(StorageError),
}
impl From<HistogramError> for HistogramEvaluationError {
    fn from(error: HistogramError) -> Self {
        Self::Arithmetic(error)
    }
}
impl From<Interrupted> for HistogramEvaluationError {
    fn from(error: Interrupted) -> Self {
        Self::Interrupted(error)
    }
}
impl HistogramEvaluationError {
    pub(crate) fn source_arithmetic(self, work: HistogramWork<'_>) -> Self {
        match self {
            Self::Arithmetic(error) => work.source(format_args!("{error}"), false),
            error => error,
        }
    }
    pub(crate) fn arithmetic(self) -> HistogramError {
        match self {
            Self::Arithmetic(error) => error,
            Self::Interrupted(_) => unreachable!("inert histogram operation"),
            Self::Source(StorageError::Runtime { message, .. }) => {
                panic!("{}", String::from_utf8_lossy(&message))
            }
            Self::Source(_) => unreachable!("native source runtime diagnostic"),
        }
    }
}
impl From<HistogramEvaluationError> for StorageError {
    fn from(error: HistogramEvaluationError) -> Self {
        match error {
            HistogramEvaluationError::Source(error) => error,
            HistogramEvaluationError::Interrupted(error) => error.into(),
            HistogramEvaluationError::Arithmetic(error) => {
                panic!("unhandled returned histogram error: {error}")
            }
        }
    }
}
impl From<HistogramEvaluationError> for crate::evaluator::EvaluationError {
    fn from(error: HistogramEvaluationError) -> Self {
        match error {
            HistogramEvaluationError::Interrupted(error) => error.into(),
            error => StorageError::from(error).into(),
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{
        accounting::{AllocationContext, EngineAccounting, MemoryKind},
        histogram::{FloatHistogram, Span},
        histogram_counter::detect_reset_with,
        result::OwnedValue,
        test_storage::interrupt_during,
        value::SampleValueRef,
    };

    #[test]
    fn long_native_operations_observe_cancellation_inside_bucket_loops() {
        let histogram = FloatHistogram {
            count: 400_000.0,
            sum: 400_000.0,
            positive_spans: Some(
                vec![Span {
                    offset: 0,
                    length: 400_000,
                }]
                .into(),
            ),
            positive_buckets: Some(vec![1.0; 400_000].into()),
            ..FloatHistogram::default()
        };
        let engine = EngineAccounting::default();
        let account = engine.query();
        let control = Control::default();
        let context = AllocationContext::new(&account, MemoryKind::Workspace);
        let copied = interrupt_during(&account, &control, || {
            histogram.as_ref().copy_to_schema_with(
                -4,
                Some(&context),
                HistogramWork::new(&control, &account),
            )
        });
        assert!(matches!(
            copied,
            Err(HistogramEvaluationError::Interrupted(
                Interrupted::Cancelled
            ))
        ));
        assert!(account.snapshot().memory[MemoryKind::Workspace as usize].peak > 0);
        account.snapshot().assert_memory_released();

        let account = engine.query();
        let control = Control::default();
        let reset = interrupt_during(&account, &control, || {
            detect_reset_with(
                histogram.as_ref(),
                histogram.as_ref(),
                HistogramWork::new(&control, &account),
            )
        });
        assert_eq!(
            reset,
            Err(HistogramEvaluationError::Interrupted(
                Interrupted::Cancelled
            ))
        );
        account.snapshot().assert_memory_released();

        let account = engine.query();
        let control = Control::default();
        let equality = interrupt_during(&account, &control, || {
            histogram
                .as_ref()
                .equals_with(histogram.as_ref(), HistogramWork::new(&control, &account))
        });
        assert_eq!(equality, Err(Interrupted::Cancelled));
        account.snapshot().assert_memory_released();

        let account = engine.query();
        let control = Control::default();
        let OwnedValue::Histogram(mut trimmed) = OwnedValue::copy_from(
            SampleValueRef::FloatHistogram(histogram.as_ref()),
            &account,
            MemoryKind::Workspace,
        ) else {
            unreachable!()
        };
        let trim = interrupt_during(&account, &control, || {
            trimmed.trim_checked(f64::INFINITY, false, &control, &account)
        });
        assert_eq!(trim, Err(StorageError::Interrupted(Interrupted::Cancelled)));
        drop(trimmed);
        account.snapshot().assert_memory_released();

        let account = engine.query();
        let control = Control::default();
        let OwnedValue::Histogram(mut value) = OwnedValue::copy_from(
            SampleValueRef::FloatHistogram(histogram.as_ref()),
            &account,
            MemoryKind::Workspace,
        ) else {
            unreachable!()
        };
        let arithmetic = interrupt_during(&account, &control, || {
            value.arithmetic_checked(histogram.as_ref(), false, &control, &account)
        });
        assert!(matches!(
            arithmetic,
            Err(HistogramEvaluationError::Interrupted(
                Interrupted::Cancelled
            ))
        ));
        drop(value);
        account.snapshot().assert_memory_released();
    }
}
