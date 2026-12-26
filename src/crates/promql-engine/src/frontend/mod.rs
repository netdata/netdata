// SPDX-License-Identifier: GPL-3.0-or-later
//! Lexer, parser, syntax tree, validation, and the text of numbers, times and durations.

pub mod ast;
pub mod bytes;
pub mod functions;
pub mod lexer;
pub mod literal;
pub mod number;
pub mod parser;
pub mod token;
pub mod validate;
pub mod work;

/// A part of an expression, in bytes. `end` is after it.
#[derive(Clone, Copy, Debug, Default, Eq, PartialEq)]
pub struct Span {
    pub start: usize,
    pub end: usize,
}
