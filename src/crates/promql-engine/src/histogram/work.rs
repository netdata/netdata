// SPDX-License-Identifier: GPL-3.0-or-later
use crate::{base::accounting::QueryAccounting, histogram::HistogramError, storage::StorageError};

/// Counts the work of the histogram code: in the open row, in the query, or nowhere (tests and helper programs).
#[derive(Clone, Copy, Default)]
pub(crate) struct HistogramWork<'a> {
    account: Option<&'a QueryAccounting>,
    row: Option<&'a crate::eval::series::Row<'a>>,
}

impl<'a> HistogramWork<'a> {
    pub(crate) fn new(account: &'a QueryAccounting) -> Self {
        Self {
            account: Some(account),
            row: None,
        }
    }

    pub(crate) fn streaming(row: &'a crate::eval::series::Row<'a>) -> Self {
        Self {
            account: Some(row.account),
            row: Some(row),
        }
    }

    pub(crate) fn account(self) -> &'a QueryAccounting {
        self.account.expect("histogram work account")
    }

    pub(crate) fn is_streaming(self) -> bool {
        self.row.is_some()
    }

    pub(crate) fn step(self, units: usize) {
        if let Some(row) = self.row {
            row.work(units as u64);
        } else if let Some(account) = self.account {
            account.work(units as u64);
        }
    }

    pub(crate) fn extend<T: Copy>(self, target: &mut Vec<T>, source: &[T]) {
        self.step(source.len());
        target.extend_from_slice(source);
    }

    pub(crate) fn source(
        self,
        arguments: std::fmt::Arguments<'_>,
        wrapped: bool,
    ) -> HistogramEvaluationError {
        let message = if wrapped && self.account.is_some() {
            self.diagnostic(format_args!("unexpected error: {arguments}"))
        } else {
            self.diagnostic(arguments)
        };
        HistogramEvaluationError::Source(StorageError::Runtime { wrapped, message })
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

    fn diagnostic(self, arguments: std::fmt::Arguments<'_>) -> Vec<u8> {
        match self.account {
            Some(account) => crate::model::label_sets::formatted(arguments, account),
            None => std::fmt::format(arguments).into_bytes(),
        }
    }
}

#[derive(Debug, PartialEq)]
pub(crate) enum HistogramEvaluationError {
    Arithmetic(HistogramError),
    Source(StorageError),
}

impl From<HistogramError> for HistogramEvaluationError {
    fn from(error: HistogramError) -> Self {
        Self::Arithmetic(error)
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
            HistogramEvaluationError::Arithmetic(error) => {
                panic!("unhandled returned histogram error: {error}")
            }
        }
    }
}

impl From<HistogramEvaluationError> for crate::plan::rules::EvaluationError {
    fn from(error: HistogramEvaluationError) -> Self {
        StorageError::from(error).into()
    }
}

#[cfg(test)]
mod tests {}
