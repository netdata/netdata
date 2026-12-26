// SPDX-License-Identifier: GPL-3.0-or-later
//! The one error of the public API.
use crate::{
    eval::execution::{CompileError, ExecutionError},
    frontend::ast::ParseError,
    plan::rules::EvaluationError,
    storage::{Interrupted, StorageError},
};
use std::fmt;

/// Why there is no answer.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
#[non_exhaustive]
pub enum ErrorKind {
    /// The text is no valid expression or selector. [`Error::position`] tells where.
    Expression,
    /// An option has a value that it cannot have.
    Options,
    /// The time of the evaluation is wrong, or the expression has no value over a range.
    Request,
    /// The expression has no answer on this data, such as two series that would get the same labels.
    Evaluation,
    /// The data source failed while the engine searched the series of a selector, or anywhere in
    /// [`visit_series`](crate::visit_series).
    Select,
    /// The data source failed at another time: when it opened the query, searched the series for `info`, or read samples.
    Read,
    /// The data source gave what the traits in [`storage`](crate::storage) do not allow.
    Contract,
    /// Somebody stopped the query.
    Cancelled,
    /// The query passed its deadline.
    TimedOut,
    /// There is not enough memory for the answer.
    Memory,
    /// The engine or the data source panicked.
    Internal,
}

/// A place in an expression. The first byte is at line 1 and column 1.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub struct Position {
    pub line: usize,
    /// In bytes.
    pub column: usize,
}

/// Why there is no answer: the kind for a program, the message for a person. The messages are those of Prometheus.
#[derive(Clone, Eq, PartialEq)]
pub struct Error {
    kind: ErrorKind,
    message: Vec<u8>,
    position: Option<Position>,
}

/// With the message as text: `unwrap` and an error of `main` print this.
impl fmt::Debug for Error {
    fn fmt(&self, out: &mut fmt::Formatter<'_>) -> fmt::Result {
        out.debug_struct("Error")
            .field("kind", &self.kind)
            .field("message", &String::from_utf8_lossy(&self.message))
            .field("position", &self.position)
            .finish()
    }
}

impl Error {
    pub(crate) fn new(kind: ErrorKind, message: impl Into<Vec<u8>>) -> Self {
        Self {
            kind,
            message: message.into(),
            position: None,
        }
    }

    pub fn kind(&self) -> ErrorKind {
        self.kind
    }

    /// Can have bytes of labels or of the expression that are not UTF-8.
    pub fn message(&self) -> &[u8] {
        &self.message
    }

    /// Where an expression or a selector is wrong. The message starts with the same numbers.
    pub fn position(&self) -> Option<Position> {
        self.position
    }

    pub(crate) fn compile(error: CompileError, source: &[u8]) -> Self {
        match error {
            CompileError::InvalidOption(message) => Self::new(ErrorKind::Options, message),
            #[cfg(any(test, feature = "fixtures"))]
            CompileError::Interrupted(why) => why.into(),
            CompileError::Parse(errors) => Self::parse(&errors, source),
            CompileError::Internal => ExecutionError::Internal.into(),
        }
    }

    /// The first error of a parse, after its line and column as Prometheus prints them.
    pub(crate) fn parse(errors: &[ParseError], source: &[u8]) -> Self {
        let error = &errors[0];
        let mut position = None;
        let place = match source.get(..error.span.start) {
            _ if source.is_empty() => "unknown position".into(),
            None => "invalid position".into(),
            Some(before) => {
                let lines = before.split(|&byte| byte == b'\n');
                let column = lines.clone().next_back().map_or(0, <[u8]>::len) + 1;
                let line = lines.count();
                position = Some(Position { line, column });
                format!("{line}:{column}")
            }
        };
        let mut message = format!("{place}: parse error: ").into_bytes();
        message.extend_from_slice(&error.message);
        Self {
            position,
            ..Self::new(ErrorKind::Expression, message)
        }
    }
}

impl From<Interrupted> for Error {
    fn from(why: Interrupted) -> Self {
        let kind = match why {
            Interrupted::Cancelled => ErrorKind::Cancelled,
            Interrupted::Deadline => ErrorKind::TimedOut,
        };
        Self::new(kind, why.to_string())
    }
}

impl From<StorageError> for Error {
    fn from(error: StorageError) -> Self {
        match error {
            StorageError::Interrupted(why) => why.into(),
            StorageError::Invalid(message) => Self::new(ErrorKind::Contract, message),
            StorageError::Provider(message) => Self::new(ErrorKind::Read, message),
            StorageError::Runtime { message, .. } => Self::new(ErrorKind::Evaluation, message),
        }
    }
}

impl From<ExecutionError> for Error {
    fn from(error: ExecutionError) -> Self {
        let error = match error {
            ExecutionError::Internal => {
                return Self::new(ErrorKind::Internal, "internal PromQL error");
            }
            ExecutionError::Sink(message) => return Self::new(ErrorKind::Memory, message),
            ExecutionError::Evaluation(error) => error,
        };
        let message = match error {
            EvaluationError::Interrupted(why) => return why.into(),
            EvaluationError::Storage(error) => return error.into(),
            EvaluationError::Expansion(message) => return Self::new(ErrorKind::Select, message),
            EvaluationError::Invalid(message) | EvaluationError::Unsupported(message) => {
                message.into()
            }
            EvaluationError::Preparation(message)
            | EvaluationError::Runtime(message)
            | EvaluationError::WrappedRuntime(message)
            | EvaluationError::Regex(message) => message,
        };
        Self::new(ErrorKind::Evaluation, message)
    }
}

impl fmt::Display for Error {
    fn fmt(&self, out: &mut fmt::Formatter<'_>) -> fmt::Result {
        out.write_str(&String::from_utf8_lossy(&self.message))
    }
}

impl std::error::Error for Error {}
