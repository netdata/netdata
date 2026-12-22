// SPDX-License-Identifier: GPL-3.0-or-later
// Pinned Prometheus generated_parser.y and parse.go construction semantics; see NOTICE.
use crate::{
    Strong,
    base::accounting::{AccountedVec, AllocationContext, MemoryKind, QueryAccounting},
    storage::{Control, Interrupted},
};
use std::fmt;

use super::{
    Span,
    ast::{
        Arena, Cardinality, CompiledMatcher, Expr, MatchType, Matcher, NodeId, ParseError,
        ParserOptions, SelectorModifiers, VectorMatching, VectorSelector,
    },
    bytes::Bytes,
    functions::function,
    lexer::{Item, Lexer},
    literal, number, quote,
    token::{TokenKind, TokenKind::*},
    work::Work,
};

type Grouping = Option<AccountedVec<AccountedVec<u8>>>;
type Matchers = AccountedVec<Option<Matcher>>;

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
enum Mode {
    Normal,
    Duration,
    Offset,
    OffsetUnary,
}

impl Mode {
    fn is_offset(self) -> bool {
        matches!(self, Self::Offset | Self::OffsetUnary)
    }
}

enum Callee<'a> {
    Function(Item<'a>),
    Aggregate {
        item: Item<'a>,
        grouping: Grouping,
        without: bool,
        /// A grouping may follow the arguments.
        open: bool,
    },
    Duration(Item<'a>, Mode),
}

enum Frame<'a> {
    Parse(u8, Mode),
    Prefix(Mode),
    Rest(u8, Mode),
    Unary(Item<'a>, Mode, bool),
    Paren(Item<'a>, Mode),
    Binary {
        left: NodeId,
        operator: Item<'a>,
        matching: VectorMatching,
        return_bool: bool,
        mode: Mode,
    },
    Arguments {
        callee: Callee<'a>,
        arguments: AccountedVec<NodeId>,
        mode: Mode,
    },
    DurationFirst(Callee<'a>),
    DurationSecond(Callee<'a>, NodeId),
    Range {
        left: NodeId,
        opening: Item<'a>,
    },
    RangeStep {
        left: NodeId,
        range: NodeId,
    },
    Offset(NodeId),
}

pub struct ParseOutput {
    pub arena: Arena,
    pub root: Option<NodeId>,
    pub errors: AccountedVec<ParseError>,
}

pub(crate) fn parse_in<C, E>(
    input: &[u8],
    options: ParserOptions,
    compile: C,
    accounting: Option<&QueryAccounting>,
    control: Option<&Control>,
) -> Result<ParseOutput, Interrupted>
where
    C: FnMut(&[u8]) -> Result<Result<Strong<dyn CompiledMatcher>, E>, Interrupted>,
    E: Into<crate::base::accounting::AccountedVec<u8>>,
{
    let context = accounting.map(|account| AllocationContext::new(account, MemoryKind::Compiled));
    let work = Work {
        context: context.as_ref(),
        account: accounting,
        control,
    };
    let mut output = parse_syntax_in(input, options, compile, work)?;
    if let Some(root) = output.root {
        super::validate::validate_in(input, &mut output.arena, root, &mut output.errors, work)?;
    }
    Ok(output)
}

/// Regex compilation happens at grammar reductions, before ordered type validation.
fn parse_syntax_in<C, E>(
    input: &[u8],
    options: ParserOptions,
    compile: C,
    work: Work<'_>,
) -> Result<ParseOutput, Interrupted>
where
    C: FnMut(&[u8]) -> Result<Result<Strong<dyn CompiledMatcher>, E>, Interrupted>,
    E: Into<AccountedVec<u8>>,
{
    parse_mode_in(input, options, compile, work, false)
}

/// Discovery accepts selector syntax before the API's separate empty-matcher guard.
pub(crate) fn parse_metric_selector_in<C, E>(
    input: &[u8],
    options: ParserOptions,
    compile: C,
    account: Option<&QueryAccounting>,
    control: Option<&Control>,
) -> Result<ParseOutput, Interrupted>
where
    C: FnMut(&[u8]) -> Result<Result<Strong<dyn CompiledMatcher>, E>, Interrupted>,
    E: Into<AccountedVec<u8>>,
{
    let context = account.map(|account| AllocationContext::new(account, MemoryKind::Compiled));
    let work = Work {
        context: context.as_ref(),
        account,
        control,
    };
    parse_mode_in(input, options, compile, work, true)
}

fn parse_mode_in<C, E>(
    input: &[u8],
    options: ParserOptions,
    compile: C,
    work: Work<'_>,
    selector_only: bool,
) -> Result<ParseOutput, Interrupted>
where
    C: FnMut(&[u8]) -> Result<Result<Strong<dyn CompiledMatcher>, E>, Interrupted>,
    E: Into<AccountedVec<u8>>,
{
    let parser = Parser {
        input,
        work,
        lexer: Lexer::new_in(input, false, work),
        lookahead: None,
        terminal: false,
        stopped: false,
        recovering: false,
        last_closing: 0,
        arena: Arena::new_in(work.context),
        errors: work.buffer(),
        options,
        compile,
    };
    if selector_only {
        parser.run_selector()
    } else {
        parser.run()
    }
}

struct Parser<'a, 'w, C> {
    work: Work<'w>,
    input: &'a [u8],
    lexer: Lexer<'a, 'w>,
    lookahead: Option<Item<'a>>,
    terminal: bool,
    /// The input ended before a token fitted after a syntax error. Go's parser returns at once, and
    /// no construct that is still open reports an error of its own.
    stopped: bool,
    /// No token was accepted since the last syntax error. Go's generated parser drops the tokens that
    /// do not fit then, without another error.
    recovering: bool,
    last_closing: usize,
    arena: Arena,
    errors: AccountedVec<ParseError>,
    options: ParserOptions,
    compile: C,
}

impl<'a, 'w, C, E> Parser<'a, 'w, C>
where
    C: FnMut(&[u8]) -> Result<Result<Strong<dyn CompiledMatcher>, E>, Interrupted>,
    E: Into<crate::base::accounting::AccountedVec<u8>>,
{
    fn run_selector(mut self) -> Result<ParseOutput, Interrupted> {
        let item = self.peek()?;
        let root = if item.kind == LEFT_BRACE {
            self.selector(item)?
        } else if item.kind.is_metric_identifier() {
            self.take()?;
            self.selector(item)?
        } else {
            self.unexpected("", "")?;
            self.recover_to(&[EOF, ERROR])?;
            None
        };
        if root.is_some() && !matches!(self.peek()?.kind, EOF | ERROR) {
            self.unexpected("", "")?;
            self.recover_to(&[EOF, ERROR])?;
        }
        Ok(ParseOutput {
            arena: self.arena,
            root,
            errors: self.errors,
        })
    }

    fn error_owned(&mut self, span: Span, message: AccountedVec<u8>) -> Result<(), Interrupted> {
        self.work.step(0)?;
        if !self.stopped {
            self.errors.push(ParseError { span, message });
        }
        Ok(())
    }
    fn error_fmt(&mut self, span: Span, message: fmt::Arguments<'_>) -> Result<(), Interrupted> {
        let message = self.work.format(message)?;
        self.error_owned(span, message)
    }
    fn error(&mut self, span: Span, message: impl AsRef<[u8]>) -> Result<(), Interrupted> {
        let message = self.work.copy(message.as_ref())?;
        self.error_owned(span, message)
    }

    fn peek(&mut self) -> Result<Item<'a>, Interrupted> {
        if self.lookahead.is_none() {
            let item = if self.terminal {
                Item {
                    kind: EOF,
                    span: Span {
                        start: self.input.len(),
                        end: self.input.len(),
                    },
                    value: Bytes::Borrowed(b""),
                }
            } else {
                loop {
                    self.work.step(1)?;
                    let Some(item) = self.lexer.next_in()? else {
                        break Item {
                            kind: EOF,
                            span: Span {
                                start: self.input.len(),
                                end: self.input.len(),
                            },
                            value: Bytes::Borrowed(b""),
                        };
                    };
                    if item.kind != COMMENT {
                        break item;
                    }
                }
            };
            if item.kind == ERROR {
                self.error(
                    Span {
                        start: item.span.start,
                        end: self.input.len(),
                    },
                    &item.value,
                )?;
                self.terminal = true;
            } else if matches!(
                item.kind,
                RIGHT_BRACE | RIGHT_PAREN | RIGHT_BRACKET | DURATION | NUMBER
            ) {
                self.last_closing = item.span.end;
            }
            self.lookahead = Some(item);
        }
        self.lookahead.as_ref().unwrap().copy_in(self.work)
    }

    fn take(&mut self) -> Result<Item<'a>, Interrupted> {
        self.peek()?;
        let item = self.lookahead.take().unwrap();
        if !matches!(item.kind, EOF | ERROR) {
            self.recovering = false;
        }
        Ok(item)
    }

    fn accept(&mut self, kind: TokenKind) -> Result<Option<Item<'a>>, Interrupted> {
        Ok(if self.peek()?.kind == kind {
            Some(self.take()?)
        } else {
            None
        })
    }

    fn unexpected(&mut self, context: &str, expected: &str) -> Result<(), Interrupted> {
        let item = self.peek()?;
        if item.kind == ERROR {
            return Ok(());
        }
        let mut message = self
            .work
            .format(format_args!("unexpected {}", description(&item)))?;
        if !context.is_empty() {
            let suffix = self.work.format(format_args!(" in {context}"))?;
            self.work.extend(&mut message, &suffix)?;
        }
        if !expected.is_empty() {
            let suffix = self.work.format(format_args!(", expected {expected}"))?;
            self.work.extend(&mut message, &suffix)?;
        }
        self.error_owned(item.span, message)?;
        Ok(())
    }

    fn expect(
        &mut self,
        kind: TokenKind,
        context: &str,
        expected: &str,
    ) -> Result<Option<Item<'a>>, Interrupted> {
        Ok(if let Some(item) = self.accept(kind)? {
            Some(item)
        } else {
            self.unexpected(context, expected)?;
            None
        })
    }

    fn zero(&mut self) -> NodeId {
        self.arena.push(
            Expr::Number {
                value: 0.0,
                duration: false,
            },
            Span::default(),
        )
    }

    fn literal(&mut self, item: Item<'a>) -> Result<NodeId, Interrupted> {
        let (value, duration) = if item.kind == DURATION {
            let value = match number::duration_in(&item.value, self.work)? {
                Ok(value) => number::seconds(value),
                Err(error) => {
                    self.error_owned(item.span, error)?;
                    0.0
                }
            };
            (value, true)
        } else {
            let number = number::number_in(&item.value, self.work)?;
            if let Some(error) = number.error {
                self.error_owned(item.span, error)?;
            }
            (number.value, false)
        };
        Ok(self.arena.push(Expr::Number { value, duration }, item.span))
    }

    fn unquote(&mut self, item: &Item<'a>) -> Result<AccountedVec<u8>, Interrupted> {
        Ok(match literal::unquote_in(&item.value, self.work)? {
            Ok(value) => value.into_owned(self.work)?,
            Err(error) => {
                self.error_fmt(
                    item.span,
                    format_args!(
                        "error unquoting string {}: {error}",
                        quote::quoted(&item.value)
                    ),
                )?;
                self.work.buffer()
            }
        })
    }

    fn check_duration(&mut self, id: NodeId) -> Result<NodeId, Interrupted> {
        if let Expr::Number { value, .. } = self.arena[id].expression
            && number::duration_out_of_range(value)
        {
            self.error(self.arena[id].span, "duration out of range")?;
            return Ok(self.zero());
        }
        Ok(id)
    }

    fn positive(&mut self, id: NodeId) -> Result<NodeId, Interrupted> {
        if let Expr::Number { value, .. } = self.arena[id].expression
            && value <= 0.0
        {
            self.error(self.arena[id].span, "duration must be greater than 0")?;
            return Ok(self.zero());
        }
        Ok(id)
    }

    fn experimental_duration(&mut self, id: NodeId) -> Result<(), Interrupted> {
        if !self.options.duration_expressions {
            self.error(
                self.arena[id].span,
                "experimental duration expression is not enabled",
            )?;
        }
        Ok(())
    }

    fn duration_node(
        &mut self,
        operator: TokenKind,
        left: Option<NodeId>,
        right: Option<NodeId>,
        wrapped: bool,
        start: usize,
        end: usize,
    ) -> NodeId {
        let span = match (left, right) {
            (Some(left), Some(right)) => Span {
                start: self.arena[left].span.start,
                end: self.arena[right].span.end,
            },
            (Some(child), None) | (None, Some(child)) => Span {
                start,
                end: self.arena[child].span.end,
            },
            _ => Span { start, end },
        };
        self.arena.push(
            Expr::Duration {
                operator,
                left,
                right,
                wrapped,
                start,
                end,
            },
            span,
        )
    }

    fn wrap_duration(&mut self, id: NodeId, start: usize, end: usize) -> NodeId {
        if let Expr::Duration { wrapped, .. } = &mut self.arena[id].expression {
            *wrapped = true;
            id
        } else {
            self.duration_node(ADD, None, Some(id), true, start, end)
        }
    }

    fn unary(
        &mut self,
        operator: Item<'a>,
        mut id: NodeId,
        mode: Mode,
        wrapped: bool,
    ) -> Result<NodeId, Interrupted> {
        if wrapped {
            let span = self.arena[id].span;
            id = self.wrap_duration(id, span.start, span.end);
        }
        if let Expr::Number { value, .. } = &mut self.arena[id].expression {
            if operator.kind == SUB {
                *value = crate::support::numerical::source_neg(*value);
            }
            if mode != Mode::Normal && number::duration_out_of_range(*value) {
                self.error(operator.span, "duration out of range")?;
                return Ok(self.zero());
            }
            self.arena[id].span.start = operator.span.start;
            return Ok(id);
        }
        if mode == Mode::Normal {
            let span = Span {
                start: operator.span.start,
                end: self.arena[id].span.end,
            };
            return Ok(self.arena.push(
                Expr::Unary {
                    operator: operator.kind,
                    expression: id,
                },
                span,
            ));
        }
        if mode == Mode::Offset && !wrapped {
            let end = match self.arena[id].expression {
                Expr::Duration {
                    operator: MIN_OF | MAX_OF,
                    end,
                    ..
                } => end,
                _ => 0,
            };
            let result = self.duration_node(
                operator.kind,
                None,
                Some(id),
                false,
                operator.span.start,
                end,
            );
            self.experimental_duration(result)?;
            return Ok(result);
        }
        Ok(if operator.kind == SUB {
            self.duration_node(SUB, None, Some(id), false, operator.span.start, 0)
        } else {
            id
        })
    }

    fn grouping(&mut self) -> Result<Grouping, Interrupted> {
        if self.expect(LEFT_PAREN, "grouping opts", "\"(\"")?.is_none() {
            self.recovering = true;
            return Ok(None);
        }
        let mut labels = self.work.buffer();
        if self.accept(RIGHT_PAREN)?.is_some() {
            return Ok(Some(labels));
        }
        loop {
            self.work.step(1)?;
            let item = self.peek()?;
            let mut synthetic = false;
            let value = if item.kind == STRING {
                self.take()?;
                self.unquote(&item)?
            } else if item.kind.is_grouping_label() {
                self.take()?;
                self.work.copy(&item.value)?
            } else {
                self.unexpected("grouping opts", "label")?;
                if !self.recover_to(&[COMMA, RIGHT_PAREN])? {
                    return Ok(Some(labels));
                }
                synthetic = true;
                self.work.buffer()
            };
            if !synthetic && (value.is_empty() || !self.work.valid_utf8(&value)?) {
                self.error_fmt(
                    item.span,
                    format_args!("invalid label name for grouping: {}", quote::quoted(&value)),
                )?;
            }
            labels.push(value);
            if self.accept(COMMA)?.is_some() {
                if self.accept(RIGHT_PAREN)?.is_some() {
                    return Ok(Some(labels));
                }
            } else if self.accept(RIGHT_PAREN)?.is_some() {
                return Ok(Some(labels));
            } else {
                self.unexpected("grouping opts", "\",\" or \")\"")?;
                if !self.recover_to(&[COMMA, RIGHT_PAREN])? {
                    return Ok(Some(labels));
                }
                if self.accept(RIGHT_PAREN)?.is_some() {
                    return Ok(Some(labels));
                }
                self.take()?;
                if self.accept(RIGHT_PAREN)?.is_some() {
                    return Ok(Some(labels));
                }
            }
        }
    }

    fn aggregate_grouping(&mut self) -> Result<(Grouping, bool), Interrupted> {
        let item = self.peek()?;
        Ok(if matches!(item.kind, BY | WITHOUT) {
            self.take()?;
            (self.grouping()?, item.kind == WITHOUT)
        } else {
            (None, false)
        })
    }

    fn recover_to(&mut self, kinds: &[TokenKind]) -> Result<bool, Interrupted> {
        self.recovering = true;
        loop {
            if kinds.contains(&self.peek()?.kind) {
                return Ok(true);
            }
            if !self.discard()? {
                return Ok(false);
            }
        }
    }

    /// Drops the next token; false at the end of the input.
    fn discard(&mut self) -> Result<bool, Interrupted> {
        self.work.step(1)?;
        self.stopped = matches!(self.peek()?.kind, EOF | ERROR);
        if !self.stopped {
            self.lookahead.take();
        }
        Ok(!self.stopped)
    }

    /// None after an error: a syntax error, or a regex that does not compile.
    fn matcher(&mut self) -> Result<Option<Matcher>, Interrupted> {
        let label = self.peek()?;
        if !matches!(label.kind, IDENTIFIER | STRING) {
            self.unexpected("label matching", "identifier or \"}\"")?;
            self.recovering = true;
            return Ok(None);
        }
        self.take()?;
        let name = if label.kind == STRING {
            self.unquote(&label)?
        } else {
            self.work.copy(&label.value)?
        };
        let operator = self.peek()?;
        if label.kind == STRING && !matches!(operator.kind, EQL | NEQ | EQL_REGEX | NEQ_REGEX) {
            return Ok(Some(Matcher {
                kind: MatchType::Equal,
                name: self.work.copy(b"__name__")?,
                value: name,
                compiled: None,
            }));
        }
        let kind = match operator.kind {
            EQL => MatchType::Equal,
            NEQ => MatchType::NotEqual,
            EQL_REGEX => MatchType::Regex,
            NEQ_REGEX => MatchType::NotRegex,
            _ => {
                self.unexpected("label matching", "label matching operator")?;
                self.recovering = true;
                return Ok(None);
            }
        };
        self.take()?;
        let Some(item) = self.expect(STRING, "label matching", "string")? else {
            self.recovering = true;
            return Ok(None);
        };
        let value = self.unquote(&item)?;
        let compiled = if matches!(kind, MatchType::Regex | MatchType::NotRegex) {
            match (self.compile)(&value)? {
                Ok(compiled) => Some(compiled),
                Err(error) => {
                    let start = label.span.start + usize::from(label.kind == STRING);
                    self.errors.push(ParseError {
                        span: Span {
                            start,
                            end: item.span.end,
                        },
                        message: error.into(),
                    });
                    return Ok(None);
                }
            }
        } else {
            None
        };
        Ok(Some(Matcher {
            kind,
            name,
            value,
            compiled,
        }))
    }

    fn matchers(&mut self) -> Result<Option<(Matchers, usize)>, Interrupted> {
        self.take()?;
        let mut matchers = self.work.buffer();
        if let Some(close) = self.accept(RIGHT_BRACE)? {
            return Ok(Some((matchers, close.span.end)));
        }
        loop {
            self.work.step(1)?;
            let matcher = self.matcher()?;
            matchers.push(matcher);
            if !self.recovering && !matches!(self.peek()?.kind, COMMA | RIGHT_BRACE) {
                self.unexpected("label matching", "\",\" or \"}\"")?;
                self.recovering = true;
            }
            if self.recovering && !self.recover_to(&[COMMA, RIGHT_BRACE])? {
                return Ok(None);
            }
            self.accept(COMMA)?;
            if let Some(close) = self.accept(RIGHT_BRACE)? {
                return Ok(Some((matchers, close.span.end)));
            }
        }
    }

    fn selector(&mut self, item: Item<'a>) -> Result<Option<NodeId>, Interrupted> {
        let name = if item.kind == LEFT_BRACE {
            self.work.buffer()
        } else {
            self.work.copy(&item.value)?
        };
        let mut span = item.span;
        let mut matchers = if item.kind == LEFT_BRACE || self.peek()?.kind == LEFT_BRACE {
            let Some((matchers, end)) = self.matchers()? else {
                return Ok(None);
            };
            span.end = end;
            matchers
        } else {
            self.work.buffer()
        };
        if !name.is_empty() {
            matchers.push(Some(Matcher {
                kind: MatchType::Equal,
                name: self.work.copy(b"__name__")?,
                value: self.work.copy(&name)?,
                compiled: None,
            }));
        }
        Ok(Some(self.arena.push(
            Expr::Selector(VectorSelector {
                name,
                matchers,
                ..VectorSelector::default()
            }),
            span,
        )))
    }

    /// The end that Go gives an aggregation after it has read the next token. The text before that
    /// token decides, also inside a comment (`findPrevRightParen`).
    fn end_before_next(&mut self) -> Result<usize, Interrupted> {
        let next = self.peek()?.span.start;
        if self.input.get(next) == Some(&b')') {
            let spaces = self.input[..next]
                .iter()
                .rev()
                .take_while(|byte| matches!(byte, b' ' | b'\t' | b'\n' | b'\r'))
                .count();
            self.work.step(spaces)?;
            if self.input[..next - spaces].last() == Some(&b')') {
                return Ok(next - spaces);
            }
        }
        Ok(self.last_closing)
    }

    /// None: the next token does not fit, and the caller reports it.
    fn fill_value(&mut self) -> Result<Option<f64>, Interrupted> {
        if self.accept(LEFT_PAREN)?.is_none() {
            return Ok(None);
        }
        let sign = if matches!(self.peek()?.kind, ADD | SUB) {
            Some(self.take()?.kind)
        } else {
            None
        };
        let item = self.peek()?;
        if !matches!(item.kind, NUMBER | DURATION) {
            return Ok(None);
        }
        self.take()?;
        let id = self.literal(item)?;
        if self.accept(RIGHT_PAREN)?.is_none() {
            return Ok(None);
        }
        let Expr::Number { mut value, .. } = self.arena[id].expression else {
            unreachable!()
        };
        if sign == Some(SUB) {
            value = crate::support::numerical::source_neg(value);
        }
        Ok(Some(value))
    }

    fn binary_matching(&mut self) -> Result<Option<(VectorMatching, bool)>, Interrupted> {
        let return_bool = self.accept(BOOL)?.is_some();
        let mut matching = VectorMatching::default();
        let item = self.peek()?;
        if matches!(item.kind, ON | IGNORING) {
            self.take()?;
            matching.on = item.kind == ON;
            matching.labels = self.grouping()?;
            let item = self.peek()?;
            if matches!(item.kind, GROUP_LEFT | GROUP_RIGHT) {
                self.take()?;
                matching.cardinality = if item.kind == GROUP_LEFT {
                    Cardinality::ManyToOne
                } else {
                    Cardinality::OneToMany
                };
                let next = self.peek()?.kind;
                if next == LEFT_PAREN || !starts_expression(next) {
                    matching.include = self.grouping()?;
                }
            }
        }
        let first = self.peek()?.kind;
        if matches!(first, FILL | FILL_LEFT | FILL_RIGHT) {
            self.take()?;
            let Some(value) = self.fill_value()? else {
                return Ok(None);
            };
            if first != FILL_RIGHT {
                matching.fill_left = Some(value);
            }
            if first != FILL_LEFT {
                matching.fill_right = Some(value);
            }
            let second = self.peek()?.kind;
            if (first == FILL_LEFT && second == FILL_RIGHT)
                || (first == FILL_RIGHT && second == FILL_LEFT)
            {
                self.take()?;
                let Some(value) = self.fill_value()? else {
                    return Ok(None);
                };
                if second == FILL_LEFT {
                    matching.fill_left = Some(value);
                } else {
                    matching.fill_right = Some(value);
                }
            }
        }
        Ok(Some((matching, return_bool)))
    }

    fn finish_call(
        &mut self,
        callee: Callee<'a>,
        arguments: AccountedVec<NodeId>,
        close: usize,
    ) -> Result<NodeId, Interrupted> {
        Ok(match callee {
            Callee::Function(item) => {
                let function = function(&item.value);
                if function.is_none() {
                    self.error_fmt(
                        item.span,
                        format_args!("unknown function with name {}", quote::quoted(&item.value)),
                    )?;
                } else if function.is_some_and(|function| function.experimental)
                    && !self.options.experimental_functions
                {
                    self.error_fmt(
                        item.span,
                        format_args!("function {} is not enabled", quote::quoted(&item.value)),
                    )?;
                }
                self.arena.push(
                    Expr::Call {
                        function,
                        arguments,
                    },
                    Span {
                        start: item.span.start,
                        end: close,
                    },
                )
            }
            Callee::Aggregate {
                item,
                mut grouping,
                mut without,
                open,
            } => {
                let mut end = close;
                if open {
                    end = if matches!(self.peek()?.kind, BY | WITHOUT) {
                        (grouping, without) = self.aggregate_grouping()?;
                        self.last_closing
                    } else {
                        self.end_before_next()?
                    };
                }
                let span = Span {
                    start: item.span.start,
                    end,
                };
                let mut parameter = None;
                let mut expression = None;
                if arguments.is_empty() {
                    self.error(span, "no arguments for aggregate expression provided")?;
                } else if item.kind.is_experimental_aggregator()
                    && !self.options.experimental_functions
                {
                    self.error_fmt(span, format_args!("{}() is experimental and must be enabled with --enable-feature=promql-experimental-functions", item.kind.text().unwrap()))?;
                } else {
                    let count = if item.kind.takes_parameter() {
                        parameter = Some(arguments[0]);
                        2
                    } else {
                        1
                    };
                    if arguments.len() != count {
                        self.error_fmt(span, format_args!("wrong number of arguments for aggregate expression provided, expected {count}, got {}", arguments.len()))?;
                    } else {
                        expression = Some(arguments[count - 1]);
                    }
                }
                self.arena.push(
                    Expr::Aggregate {
                        operator: item.kind,
                        expression,
                        parameter,
                        grouping,
                        without,
                    },
                    span,
                )
            }
            Callee::Duration(item, mode) => {
                let (left, right) = if matches!(item.kind, MAX_OF | MIN_OF) {
                    if arguments.len() != 2 {
                        self.unexpected("", "")?;
                        return Ok(self.zero());
                    }
                    (Some(arguments[0]), Some(arguments[1]))
                } else {
                    if !arguments.is_empty() {
                        self.unexpected("", "")?;
                        return Ok(self.zero());
                    }
                    (None, None)
                };
                let end = if mode == Mode::OffsetUnary && matches!(item.kind, MAX_OF | MIN_OF) {
                    self.arena[right.unwrap()].span.end
                } else {
                    close
                };
                let id = self.duration_node(item.kind, left, right, false, item.span.start, end);
                if mode != Mode::OffsetUnary {
                    self.experimental_duration(id)?;
                }
                id
            }
        })
    }

    fn modifiers_mut(&mut self, id: NodeId) -> &mut SelectorModifiers {
        match &mut self.arena[id].expression {
            Expr::Selector(selector) => &mut selector.modifiers,
            Expr::Subquery { modifiers, .. } => modifiers,
            _ => unreachable!("selector modifier owner"),
        }
    }

    fn modifier_owner(
        &mut self,
        id: NodeId,
        modifier: &str,
    ) -> Result<Option<NodeId>, Interrupted> {
        Ok(match &self.arena[id].expression {
            Expr::Selector(_) | Expr::Subquery { .. } => Some(id),
            Expr::Matrix { selector, .. } => {
                let selector = *selector;
                if matches!(self.arena[selector].expression, Expr::Selector(_)) {
                    Some(selector)
                } else {
                    self.error(
                        self.arena[id].span,
                        "ranges only allowed for vector selectors",
                    )?;
                    None
                }
            }
            _ => {
                self.error_fmt(self.arena[id].span, format_args!("{modifier} modifier must be preceded by an instant vector selector or range vector selector or a subquery"))?;
                None
            }
        })
    }

    fn add_offset(&mut self, id: NodeId, offset: NodeId) -> Result<(), Interrupted> {
        let Some(owner) = self.modifier_owner(id, "offset")? else {
            return Ok(());
        };
        let (value, expression) = match self.arena[offset].expression {
            Expr::Number { value, .. } => (number::nanoseconds(value), None),
            Expr::Duration { .. } => (0, Some(offset)),
            _ => unreachable!("duration offset"),
        };
        let existing = self.modifiers_mut(owner);
        if existing.original_offset != 0 || existing.original_offset_expression.is_some() {
            self.error(self.arena[id].span, "offset may not be set multiple times")?;
        } else {
            existing.original_offset = value;
            existing.original_offset_expression = expression;
        }
        self.arena[id].span.end = self.last_closing;
        Ok(())
    }

    fn at(&mut self, id: NodeId) -> Result<(), Interrupted> {
        let first = self.peek()?;
        let (timestamp, preprocessor) = if matches!(first.kind, START | END) {
            self.take()?;
            if self.expect(LEFT_PAREN, "@", "timestamp")?.is_none()
                || self.expect(RIGHT_PAREN, "@", "timestamp")?.is_none()
            {
                self.recovering = true;
                return Ok(());
            }
            (None, Some(first.kind))
        } else {
            let sign = if matches!(first.kind, ADD | SUB) {
                Some(self.take()?.kind)
            } else {
                None
            };
            let item = self.peek()?;
            if !matches!(item.kind, NUMBER | DURATION) {
                self.unexpected("@", "timestamp")?;
                self.recovering = true;
                return Ok(());
            }
            self.take()?;
            let number = self.literal(item)?;
            let Expr::Number { mut value, .. } = self.arena[number].expression else {
                unreachable!()
            };
            if sign == Some(SUB) {
                value = crate::support::numerical::source_neg(value);
            }
            if !value.is_finite() || value >= i64::MAX as f64 || value <= i64::MIN as f64 {
                let text = Timestamp(value);
                self.error_fmt(
                    self.arena[id].span,
                    format_args!("timestamp out of bounds for @ modifier: {text}"),
                )?;
            }
            (Some(number::go_i64((value * 1000.0).round())), None)
        };
        let Some(owner) = self.modifier_owner(id, "@")? else {
            return Ok(());
        };
        let existing = self.modifiers_mut(owner);
        if existing.timestamp.is_some() || matches!(existing.start_or_end, Some(START | END)) {
            self.error(
                self.arena[id].span,
                "@ <timestamp> may not be set multiple times",
            )?;
            return Ok(());
        }
        existing.timestamp = timestamp;
        existing.start_or_end = preprocessor;
        self.arena[id].span.end = self.last_closing;
        Ok(())
    }

    fn extended(&mut self, id: NodeId, operator: TokenKind) -> Result<(), Interrupted> {
        let name = operator.text().unwrap();
        if !self.options.extended_range_selectors {
            self.error_fmt(
                self.arena[id].span,
                format_args!("{name} modifier is experimental and not enabled"),
            )?;
            return Ok(());
        }
        let owner = match &self.arena[id].expression {
            Expr::Selector(_) => id,
            Expr::Matrix { selector, .. } => *selector,
            Expr::Subquery { .. } => {
                self.error_fmt(
                    self.arena[id].span,
                    format_args!("{name} modifier is not supported for subqueries"),
                )?;
                return Ok(());
            }
            _ => {
                self.error_fmt(
                    self.arena[id].span,
                    format_args!("{name} modifier not implemented"),
                )?;
                return Ok(());
            }
        };
        if let Expr::Selector(selector) = &mut self.arena[owner].expression {
            if operator == ANCHORED {
                selector.anchored = true;
            } else {
                selector.smoothed = true;
            }
            if selector.anchored && selector.smoothed {
                self.error(
                    self.arena[id].span,
                    "anchored and smoothed modifiers cannot be used together",
                )?;
            }
        }
        Ok(())
    }

    fn finish_range(
        &mut self,
        left: NodeId,
        opening: Item<'a>,
        range: NodeId,
        close: Item<'a>,
    ) -> Result<NodeId, Interrupted> {
        let message = match &self.arena[left].expression {
            Expr::Selector(selector)
                if selector.modifiers.original_offset != 0
                    || selector.modifiers.original_offset_expression.is_some() =>
            {
                Some("no offset modifiers allowed before range")
            }
            Expr::Selector(selector)
                if selector.modifiers.timestamp.is_some()
                    || selector.modifiers.start_or_end.is_some() =>
            {
                Some("no @ modifiers allowed before range")
            }
            Expr::Selector(_) => None,
            _ => Some("ranges only allowed for vector selectors"),
        };
        if let Some(message) = message {
            self.error(
                Span {
                    start: opening.span.start,
                    end: close.span.end,
                },
                message,
            )?;
        }
        let (range_value, expression) = self.duration_value(range);
        Ok(self.arena.push(
            Expr::Matrix {
                selector: left,
                range: range_value,
                range_expression: expression,
            },
            Span {
                start: self.arena[left].span.start,
                end: close.span.end,
            },
        ))
    }

    fn duration_value(&self, id: NodeId) -> (i64, Option<NodeId>) {
        match self.arena[id].expression {
            Expr::Number { value, .. } => (number::nanoseconds(value), None),
            Expr::Duration { .. } => (0, Some(id)),
            _ => unreachable!("duration expression"),
        }
    }

    fn subquery(
        &mut self,
        left: NodeId,
        range: NodeId,
        step: Option<NodeId>,
        end: usize,
    ) -> NodeId {
        let (range, range_expression) = self.duration_value(range);
        let (step, step_expression) = step.map_or((0, None), |id| self.duration_value(id));
        self.arena.push(
            Expr::Subquery {
                expression: left,
                range,
                range_expression,
                step,
                step_expression,
                modifiers: SelectorModifiers::default(),
            },
            Span {
                start: self.arena[left].span.start,
                end,
            },
        )
    }

    /// Reports the next token, which does not fit, as Go's generated parser does: the innermost open
    /// construct whose grammar has an `error` alternative names itself in the message and gives up
    /// what it has read. False when there is none; the rest of the input is then only scanned.
    fn recover(
        &mut self,
        frames: &mut AccountedVec<Frame<'a>>,
        values: &mut AccountedVec<NodeId>,
    ) -> Result<bool, Interrupted> {
        let mut recovery = None;
        for (index, frame) in frames.iter().enumerate().rev() {
            self.work.step(1)?;
            if matches!(
                frame,
                Frame::Range { .. }
                    | Frame::RangeStep { .. }
                    | Frame::Offset(_)
                    | Frame::Arguments {
                        callee: Callee::Aggregate { .. },
                        ..
                    }
            ) {
                recovery = Some(index);
                break;
            }
        }
        match recovery.map(|index| &frames[index]) {
            Some(Frame::Range { .. }) => self.unexpected(
                "subquery or range selector",
                "number, duration, step(), or range()",
            )?,
            Some(Frame::RangeStep { .. }) => self.unexpected(
                "subquery selector",
                "number, duration, step(), range(), or \"]\"",
            )?,
            Some(Frame::Offset(_)) => {
                self.unexpected("offset", "number, duration, step(), or range()")?
            }
            Some(Frame::Arguments {
                callee: Callee::Aggregate { .. },
                ..
            }) => self.unexpected("aggregation", "")?,
            _ => self.unexpected("", "")?,
        }
        let Some(index) = recovery else {
            self.recover_to(&[EOF, ERROR])?;
            return Ok(false);
        };
        self.recovering = true;
        frames.truncate(index + 1);
        match frames.pop().unwrap() {
            Frame::Range { left, .. } | Frame::RangeStep { left, .. } | Frame::Offset(left) => {
                values.push(left);
            }
            Frame::Arguments {
                callee: Callee::Aggregate { item, .. },
                ..
            } => {
                let callee = Callee::Aggregate {
                    item,
                    grouping: None,
                    without: false,
                    open: false,
                };
                values.push(self.finish_call(callee, self.work.buffer(), self.last_closing)?);
            }
            _ => unreachable!(),
        }
        Ok(true)
    }

    fn run(mut self) -> Result<ParseOutput, Interrupted> {
        let mut frames = self.work.buffer();
        frames.push(Frame::Parse(0, Mode::Normal));
        let mut values = self.work.buffer();
        if self.peek()?.kind == EOF {
            self.error(Span::default(), "no expression found in input")?;
            frames.clear();
        }
        let mut failed = false;
        while let Some(frame) = frames.pop() {
            self.work.step(1)?;
            match frame {
                Frame::Parse(precedence, mode) => {
                    frames.push(Frame::Rest(precedence, mode));
                    frames.push(Frame::Prefix(mode));
                }
                Frame::Prefix(mode) => {
                    let item = self.peek()?;
                    match item.kind {
                        NUMBER | DURATION => {
                            self.take()?;
                            let id = self.literal(item)?;
                            values.push(if mode == Mode::Duration || mode == Mode::Offset {
                                self.check_duration(id)?
                            } else {
                                id
                            });
                        }
                        STRING if mode == Mode::Normal => {
                            self.take()?;
                            let value = self.unquote(&item)?;
                            values.push(self.arena.push(Expr::String(value), item.span));
                        }
                        ADD | SUB => {
                            self.take()?;
                            let wrapped = mode == Mode::Offset && self.peek()?.kind == LEFT_PAREN;
                            let chained =
                                mode.is_offset() && matches!(self.peek()?.kind, ADD | SUB);
                            if chained {
                                frames.push(Frame::Rest(0, Mode::Duration));
                            }
                            frames.push(Frame::Unary(
                                item,
                                if chained { Mode::Duration } else { mode },
                                wrapped,
                            ));
                            frames.push(Frame::Parse(
                                6,
                                if chained {
                                    Mode::Duration
                                } else if mode == Mode::Offset {
                                    Mode::OffsetUnary
                                } else {
                                    mode
                                },
                            ));
                        }
                        LEFT_PAREN => {
                            self.take()?;
                            frames.push(Frame::Paren(item, mode));
                            frames.push(Frame::Parse(
                                0,
                                if mode.is_offset() {
                                    Mode::Duration
                                } else {
                                    mode
                                },
                            ));
                        }
                        LEFT_BRACE if mode == Mode::Normal => {
                            if let Some(id) = self.selector(item)? {
                                values.push(id);
                            } else {
                                failed = true;
                                break;
                            }
                        }
                        _ if mode == Mode::Normal && item.kind.is_metric_identifier() => {
                            self.take()?;
                            let next = self.peek()?.kind;
                            let callee = if item.kind.is_aggregator()
                                && matches!(next, BY | WITHOUT | LEFT_PAREN)
                            {
                                let open = !matches!(next, BY | WITHOUT);
                                let (grouping, without) = self.aggregate_grouping()?;
                                if self.recovering && !self.recover_to(&[LEFT_PAREN])? {
                                    failed = true;
                                    break;
                                }
                                Some(Callee::Aggregate {
                                    item: item.copy_in(self.work)?,
                                    grouping,
                                    without,
                                    open,
                                })
                            } else if item.kind.is_function_identifier() && next == LEFT_PAREN {
                                Some(Callee::Function(item.copy_in(self.work)?))
                            } else {
                                None
                            };
                            if let Some(callee) = callee {
                                if self.accept(LEFT_PAREN)?.is_none() {
                                    frames.push(Frame::Arguments {
                                        callee,
                                        arguments: self.work.buffer(),
                                        mode,
                                    });
                                    if !self.recover(&mut frames, &mut values)? {
                                        failed = true;
                                        break;
                                    }
                                } else if let Some(close) = self.accept(RIGHT_PAREN)? {
                                    values.push(self.finish_call(
                                        callee,
                                        self.work.buffer(),
                                        close.span.end,
                                    )?);
                                } else {
                                    frames.push(Frame::Arguments {
                                        callee,
                                        arguments: self.work.buffer(),
                                        mode,
                                    });
                                    frames.push(Frame::Parse(0, mode));
                                }
                            } else if let Some(id) = self.selector(item)? {
                                values.push(id);
                            } else {
                                failed = true;
                                break;
                            }
                        }
                        STEP | RANGE | MAX_OF | MIN_OF if mode != Mode::Normal => {
                            self.take()?;
                            if self.accept(LEFT_PAREN)?.is_none() {
                                if !self.recover(&mut frames, &mut values)? {
                                    failed = true;
                                    break;
                                }
                                continue;
                            }
                            let callee = Callee::Duration(item, mode);
                            if let Callee::Duration(ref item, _) = callee
                                && matches!(item.kind, STEP | RANGE)
                            {
                                if let Some(close) = self.accept(RIGHT_PAREN)? {
                                    values.push(self.finish_call(
                                        callee,
                                        self.work.buffer(),
                                        close.span.end,
                                    )?);
                                } else if !self.recover(&mut frames, &mut values)? {
                                    failed = true;
                                    break;
                                }
                            } else {
                                frames.push(Frame::DurationFirst(callee));
                                frames.push(Frame::Parse(0, Mode::Duration));
                            }
                        }
                        _ if self.recovering => {
                            if !self.discard()? {
                                failed = true;
                                break;
                            }
                            frames.push(Frame::Prefix(mode));
                        }
                        _ => {
                            if !self.recover(&mut frames, &mut values)? {
                                failed = true;
                                break;
                            }
                        }
                    }
                }
                Frame::Rest(precedence, mode) => {
                    let left = values.pop().unwrap();
                    if mode.is_offset() {
                        values.push(left);
                        continue;
                    }
                    let item = self.peek()?;
                    if mode == Mode::Normal && item.kind == LEFT_BRACKET {
                        self.take()?;
                        frames.push(Frame::Rest(precedence, mode));
                        frames.push(Frame::Range {
                            left,
                            opening: item,
                        });
                        frames.push(Frame::Parse(0, Mode::Duration));
                    } else if mode == Mode::Normal && item.kind == OFFSET {
                        self.take()?;
                        frames.push(Frame::Rest(precedence, mode));
                        frames.push(Frame::Offset(left));
                        frames.push(Frame::Parse(0, Mode::Offset));
                    } else if mode == Mode::Normal && item.kind == AT {
                        self.take()?;
                        self.at(left)?;
                        values.push(left);
                        frames.push(Frame::Rest(precedence, mode));
                    } else if mode == Mode::Normal && matches!(item.kind, ANCHORED | SMOOTHED) {
                        self.take()?;
                        self.extended(left, item.kind)?;
                        values.push(left);
                        frames.push(Frame::Rest(precedence, mode));
                    } else if let Some(binding) = item.kind.precedence()
                        && binding >= precedence
                        && !mode.is_offset()
                        && (mode == Mode::Normal
                            || matches!(item.kind, ADD | SUB | MUL | DIV | MOD | POW))
                    {
                        self.take()?;
                        let (matching, return_bool) = if mode == Mode::Normal {
                            let Some(modifiers) = self.binary_matching()? else {
                                if self.recover(&mut frames, &mut values)? {
                                    continue;
                                }
                                failed = true;
                                break;
                            };
                            modifiers
                        } else {
                            (VectorMatching::default(), false)
                        };
                        frames.push(Frame::Rest(precedence, mode));
                        frames.push(Frame::Binary {
                            left,
                            operator: item.copy_in(self.work)?,
                            matching,
                            return_bool,
                            mode,
                        });
                        frames.push(Frame::Parse(binding + u8::from(item.kind != POW), mode));
                    } else {
                        values.push(left);
                    }
                }
                Frame::Unary(operator, mode, wrapped) => {
                    let child = values.pop().unwrap();
                    values.push(self.unary(operator, child, mode, wrapped)?);
                }
                Frame::Paren(open, mode) => {
                    let child = values.pop().unwrap();
                    let Some(close) = self.accept(RIGHT_PAREN)? else {
                        if !self.recovering {
                            if self.recover(&mut frames, &mut values)? {
                                continue;
                            }
                        } else if self.discard()? {
                            values.push(child);
                            frames.push(Frame::Paren(open, mode));
                            frames.push(Frame::Rest(0, mode));
                            continue;
                        }
                        failed = true;
                        break;
                    };
                    if mode == Mode::Normal {
                        values.push(self.arena.push(
                            Expr::Paren(child),
                            Span {
                                start: open.span.start,
                                end: close.span.end,
                            },
                        ));
                    } else if mode == Mode::OffsetUnary {
                        values.push(child);
                    } else {
                        self.experimental_duration(child)?;
                        values.push(self.wrap_duration(child, open.span.start, close.span.end));
                        if mode == Mode::Offset {
                            // Leading parentheses use the general duration alternative, including lookahead.
                            frames.push(Frame::Rest(0, Mode::Duration));
                        }
                    }
                }
                Frame::Binary {
                    left,
                    operator,
                    matching,
                    return_bool,
                    mode,
                } => {
                    let right = values.pop().unwrap();
                    let id = if mode != Mode::Normal {
                        self.experimental_duration(left)?;
                        if matches!(operator.kind, DIV | MOD)
                            && matches!(
                                self.arena[right].expression,
                                Expr::Number { value: 0.0, .. }
                            )
                        {
                            self.error(
                                operator.span,
                                if operator.kind == DIV {
                                    "division by zero"
                                } else {
                                    "modulo by zero"
                                },
                            )?;
                            self.zero()
                        } else {
                            self.duration_node(operator.kind, Some(left), Some(right), false, 0, 0)
                        }
                    } else {
                        let span = Span {
                            start: self.arena[left].span.start,
                            end: self.arena[right].span.end,
                        };
                        if !self.options.binop_fill_modifiers
                            && (matching.fill_left.is_some() || matching.fill_right.is_some())
                        {
                            self.error(
                                span,
                                "binop fill modifiers are experimental and not enabled",
                            )?;
                        }
                        self.arena.push(
                            Expr::Binary {
                                operator: operator.kind,
                                left,
                                right,
                                matching: Some(matching),
                                return_bool,
                            },
                            span,
                        )
                    };
                    values.push(id);
                }
                Frame::Arguments {
                    callee,
                    mut arguments,
                    mode,
                } => {
                    arguments.push(values.pop().unwrap());
                    if self.recovering && !self.recover_to(&[COMMA, RIGHT_PAREN])? {
                        failed = true;
                        break;
                    }
                    if let Some(comma) = self.accept(COMMA)? {
                        if let Some(close) = self.accept(RIGHT_PAREN)? {
                            self.error(
                                comma.span,
                                "trailing commas not allowed in function call args",
                            )?;
                            values.push(self.finish_call(callee, arguments, close.span.end)?);
                        } else {
                            let mut last_comma = comma.span;
                            loop {
                                self.work.step(1)?;
                                if starts_expression(self.peek()?.kind) {
                                    break;
                                }
                                self.error(
                                    last_comma,
                                    "trailing commas not allowed in function call args",
                                )?;
                                if let Some(comma) = self.accept(COMMA)? {
                                    last_comma = comma.span;
                                } else {
                                    break;
                                }
                            }
                            if let Some(close) = self.accept(RIGHT_PAREN)? {
                                values.push(self.finish_call(callee, arguments, close.span.end)?);
                                continue;
                            }
                            frames.push(Frame::Arguments {
                                callee,
                                arguments,
                                mode,
                            });
                            frames.push(Frame::Parse(0, mode));
                        }
                    } else if let Some(close) = self.accept(RIGHT_PAREN)? {
                        values.push(self.finish_call(callee, arguments, close.span.end)?);
                    } else {
                        frames.push(Frame::Arguments {
                            callee,
                            arguments,
                            mode,
                        });
                        if !self.recover(&mut frames, &mut values)? {
                            failed = true;
                            break;
                        }
                    }
                }
                Frame::DurationFirst(callee) => {
                    let first = values.pop().unwrap();
                    if self.accept(COMMA)?.is_some() {
                        frames.push(Frame::DurationSecond(callee, first));
                        frames.push(Frame::Parse(0, Mode::Duration));
                    } else if !self.recover(&mut frames, &mut values)? {
                        failed = true;
                        break;
                    }
                }
                Frame::DurationSecond(callee, first) => {
                    let second = values.pop().unwrap();
                    if let Some(close) = self.accept(RIGHT_PAREN)? {
                        values.push(self.finish_call(
                            callee,
                            AccountedVec::from_slice_in(&[first, second], self.work.context),
                            close.span.end,
                        )?);
                    } else if !self.recover(&mut frames, &mut values)? {
                        failed = true;
                        break;
                    }
                }
                Frame::Range { left, opening } => {
                    let range = self.positive(values.pop().unwrap())?;
                    if self.accept(COLON)?.is_some() {
                        if let Some(close) = self.accept(RIGHT_BRACKET)? {
                            values.push(self.subquery(left, range, None, close.span.end));
                        } else {
                            frames.push(Frame::RangeStep { left, range });
                            frames.push(Frame::Parse(0, Mode::Duration));
                        }
                    } else if let Some(close) = self.accept(RIGHT_BRACKET)? {
                        values.push(self.finish_range(left, opening, range, close)?);
                    } else {
                        self.unexpected("subquery or range", "\":\" or \"]\"")?;
                        self.recovering = true;
                        values.push(left);
                    }
                }
                Frame::RangeStep { left, range } => {
                    let step = self.positive(values.pop().unwrap())?;
                    if let Some(close) = self.expect(RIGHT_BRACKET, "subquery selector", "\"]\"")? {
                        values.push(self.subquery(left, range, Some(step), close.span.end));
                    } else {
                        self.recovering = true;
                        values.push(left);
                    }
                }
                Frame::Offset(left) => {
                    let offset = values.pop().unwrap();
                    self.add_offset(left, offset)?;
                    values.push(left);
                }
            }
        }
        let root = if failed { None } else { values.pop() };
        if root.is_some() && !matches!(self.peek()?.kind, EOF | ERROR) {
            if !self.recovering {
                self.unexpected("", "")?;
            }
            self.recover_to(&[EOF, ERROR])?;
        }
        Ok(ParseOutput {
            arena: self.arena,
            root,
            errors: self.errors,
        })
    }
}

fn starts_expression(kind: TokenKind) -> bool {
    matches!(
        kind,
        NUMBER | DURATION | STRING | LEFT_PAREN | LEFT_BRACE | ADD | SUB
    ) || kind.is_metric_identifier()
}

struct Description<'a, 'b>(&'a Item<'b>);
fn description<'a, 'b>(item: &'a Item<'b>) -> Description<'a, 'b> {
    Description(item)
}
impl fmt::Display for Description<'_, '_> {
    fn fmt(&self, out: &mut fmt::Formatter<'_>) -> fmt::Result {
        let item = self.0;
        if item.kind == EOF {
            return out.write_str("end of input");
        }
        if item.kind.text().is_some() {
            return if item.kind.is_keyword() {
                write!(
                    out,
                    "<{}>",
                    std::str::from_utf8(&item.value).expect("ASCII keyword")
                )
            } else if item.kind.is_operator() {
                write!(
                    out,
                    "<op:{}>",
                    std::str::from_utf8(&item.value).expect("ASCII operator")
                )
            } else if item.kind.is_aggregator() {
                write!(
                    out,
                    "<aggr:{}>",
                    std::str::from_utf8(&item.value).expect("ASCII aggregator")
                )
            } else {
                write!(out, "{}", quote::quoted(&item.value))
            };
        }
        let kind = match item.kind {
            IDENTIFIER => "identifier",
            METRIC_IDENTIFIER => "metric identifier",
            STRING => "string",
            NUMBER => "number",
            DURATION => "duration",
            ERROR => "error",
            COMMENT => "comment",
            _ => "item",
        };
        let mut end = item.value.len();
        let truncated = end > 10 && !matches!(item.kind, IDENTIFIER | METRIC_IDENTIFIER);
        if truncated {
            end = 0;
            for _ in 0..10 {
                if end == item.value.len() {
                    break;
                }
                end += quote::decode_rune(&item.value[end..]).1;
            }
        }
        write!(
            out,
            "{kind} {}{}",
            quote::quoted(&item.value[..end]),
            if truncated { "..." } else { "" }
        )
    }
}

struct Timestamp(f64);
impl fmt::Display for Timestamp {
    fn fmt(&self, out: &mut fmt::Formatter<'_>) -> fmt::Result {
        let value = self.0;
        if value.is_nan() {
            out.write_str("NaN")
        } else if value == f64::INFINITY {
            out.write_str("+Inf")
        } else if value == f64::NEG_INFINITY {
            out.write_str("-Inf")
        } else {
            write!(out, "{value:.6}")
        }
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::testing::helper_api::parse;
    use crate::{
        base::accounting::EngineAccounting,
        frontend::{ast::ValueType, selector::Selector},
        testing::test_storage::interrupt_during,
    };

    fn expression(query: &str) -> ParseOutput {
        let output = parse(query.as_bytes(), ParserOptions::default(), |pattern| {
            Selector::compile_in(pattern, None)
        });
        assert!(output.errors.is_empty(), "{query}: {:?}", output.errors);
        output
    }

    #[test]
    fn matrix_ranges_accept_duration_components_above_u32() {
        let output = expression("h[4294967296ms]");
        let root = output.root.unwrap();
        assert!(matches!(
            output.arena[root].expression,
            Expr::Matrix {
                range: 4_294_967_296_000_000,
                ..
            }
        ));
    }

    #[test]
    fn regex_compile_interruption_stays_out_of_parse_diagnostics() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let control = Control::default();
        let output = parse_in(
            b"{x=~\"a\"}",
            ParserOptions::default(),
            |_| -> Result<Result<Strong<dyn CompiledMatcher>, Vec<u8>>, Interrupted> {
                Err(Interrupted::Cancelled)
            },
            Some(&account),
            Some(&control),
        );
        assert!(matches!(output, Err(Interrupted::Cancelled)));
        account.snapshot().assert_memory_released();
    }

    #[test]
    fn deep_parse_counts_retained_slots_and_releases_transient_frames() {
        let depth = 4096;
        let input = ["(".repeat(depth), "m".into(), ")".repeat(depth)].concat();
        let engine = EngineAccounting::default();
        let account = engine.query();
        let control = Control::default();
        let output = parse_in(
            input.as_bytes(),
            ParserOptions::default(),
            |_| -> Result<Result<Strong<dyn CompiledMatcher>, Vec<u8>>, Interrupted> {
                panic!("unexpected matcher")
            },
            Some(&account),
            Some(&control),
        )
        .unwrap();
        assert!(output.errors.is_empty());
        assert_eq!(output.arena.nodes.len(), depth + 1);
        assert_eq!(
            output.arena[output.root.unwrap()].value_type,
            ValueType::Vector
        );
        let Expr::Selector(selector) = &output.arena.nodes[0].expression else {
            panic!("expected selector")
        };
        let retained = output.arena.nodes.capacity() * size_of::<super::super::ast::Node>()
            + selector.name.capacity()
            + selector.matchers.capacity() * size_of::<Option<Matcher>>()
            + selector
                .matchers
                .iter()
                .flatten()
                .map(|matcher| matcher.name.capacity() + matcher.value.capacity())
                .sum::<usize>();
        let observed = account.snapshot();
        assert_eq!(
            observed.memory[MemoryKind::Compiled as usize].current,
            retained as u64
        );
        assert!(observed.memory[MemoryKind::Compiled as usize].peak > retained as u64);
        assert!(observed.memory[MemoryKind::Compiled as usize].released > 0);
        eprintln!(
            "frontend slots: node={} frame={} item={} matcher={} error={} nested_bytes={}; retained={} peak={}",
            size_of::<super::super::ast::Node>(),
            size_of::<Frame<'_>>(),
            size_of::<Item<'_>>(),
            size_of::<Matcher>(),
            size_of::<ParseError>(),
            size_of::<AccountedVec<u8>>(),
            retained,
            observed.memory[MemoryKind::Compiled as usize].peak,
        );
        drop(output);
        account.snapshot().assert_memory_released();
        drop(account);
        engine.snapshot().assert_memory_released();
    }

    #[test]
    fn a_syntax_error_recovers_as_the_generated_parser_of_go_does() {
        // The complete list of errors of the pinned Prometheus, with the position of each.
        type Expected = &'static [(usize, usize, &'static str)];
        let cases: &[(&str, Expected)] = &[
            (
                "sum(m offset (1s * 2) + m)",
                &[(
                    24,
                    25,
                    r#"unexpected identifier "m" in offset, expected number, duration, step(), or range()"#,
                )],
            ),
            (
                "m offset (1s * 2) / (3 atan2 5)",
                &[
                    (
                        23,
                        28,
                        "unexpected <op:atan2> in offset, expected number, duration, step(), or range()",
                    ),
                    (30, 31, r#"unexpected ")""#),
                ],
            ),
            (
                "m[(2]",
                &[
                    (
                        4,
                        5,
                        r#"unexpected "]" in subquery or range selector, expected number, duration, step(), or range()"#,
                    ),
                    (5, 5, "unclosed left parenthesis"),
                ],
            ),
            (
                "m[5m:(1 2)]",
                &[(
                    8,
                    9,
                    r#"unexpected number "2" in subquery selector, expected number, duration, step(), range(), or "]""#,
                )],
            ),
            (
                "sum(1 (2))",
                &[
                    (6, 7, r#"unexpected "(" in aggregation"#),
                    (0, 5, "no arguments for aggregate expression provided"),
                ],
            ),
            (
                "sum(m 1) by (a)",
                &[
                    (6, 7, r#"unexpected number "1" in aggregation"#),
                    (0, 7, "no arguments for aggregate expression provided"),
                ],
            ),
            (
                "topk(1, m n)",
                &[
                    (10, 11, r#"unexpected identifier "n" in aggregation"#),
                    (0, 6, "no arguments for aggregate expression provided"),
                ],
            ),
            ("abs(m n)", &[(6, 7, r#"unexpected identifier "n""#)]),
            ("(m n)", &[(3, 4, r#"unexpected identifier "n""#)]),
            (
                "(m offset (1 2) n * n",
                &[
                    (
                        13,
                        14,
                        r#"unexpected number "2" in offset, expected number, duration, step(), or range()"#,
                    ),
                    (16, 17, r#"unexpected identifier "n""#),
                    (21, 21, "unclosed left parenthesis"),
                ],
            ),
            (
                "(m offset (1 2) * n) n",
                &[
                    (
                        13,
                        14,
                        r#"unexpected number "2" in offset, expected number, duration, step(), or range()"#,
                    ),
                    (19, 20, r#"unexpected ")""#),
                ],
            ),
            (
                "m @ (1) + n",
                &[(4, 5, r#"unexpected "(" in @, expected timestamp"#)],
            ),
            (
                "m @ (1) 1",
                &[(4, 5, r#"unexpected "(" in @, expected timestamp"#)],
            ),
            (
                "sum by a (m)",
                &[(
                    7,
                    8,
                    r#"unexpected identifier "a" in grouping opts, expected "(""#,
                )],
            ),
            (
                "sum by (a b) (m, m)",
                &[
                    (
                        10,
                        11,
                        r#"unexpected identifier "b" in grouping opts, expected "," or ")""#,
                    ),
                    (
                        0,
                        19,
                        "wrong number of arguments for aggregate expression provided, expected 1, got 2",
                    ),
                ],
            ),
            (
                "sum by (a 1) 2",
                &[
                    (
                        10,
                        11,
                        r#"unexpected number "1" in grouping opts, expected "," or ")""#,
                    ),
                    (13, 14, r#"unexpected number "2" in aggregation"#),
                    (0, 14, "no arguments for aggregate expression provided"),
                ],
            ),
            (
                "m + on a n",
                &[
                    (
                        7,
                        8,
                        r#"unexpected identifier "a" in grouping opts, expected "(""#,
                    ),
                    (9, 10, r#"unexpected identifier "n""#),
                ],
            ),
            (
                "m + on (a) group_left ) n",
                &[(23, 25, "unexpected right parenthesis ')'")],
            ),
            (
                "m + on (a) fill(x) n",
                &[(16, 17, r#"unexpected identifier "x""#)],
            ),
            (
                "m + on (a) fill 1) n",
                &[
                    (16, 17, r#"unexpected number "1""#),
                    (18, 20, "unexpected right parenthesis ')'"),
                ],
            ),
            (
                "(m, ",
                &[
                    (2, 3, r#"unexpected ",""#),
                    (4, 4, "unclosed left parenthesis"),
                ],
            ),
            (
                r#"m n "\q""#,
                &[
                    (2, 3, r#"unexpected identifier "n""#),
                    (4, 8, "unknown escape sequence U+0071 'q'"),
                ],
            ),
            (
                "sum(m (",
                &[
                    (7, 7, "unclosed left parenthesis"),
                    (0, 0, "no arguments for aggregate expression provided"),
                ],
            ),
            (
                "sum(m, m) )",
                &[
                    (11, 11, "unexpected right parenthesis ')'"),
                    (
                        0,
                        9,
                        "wrong number of arguments for aggregate expression provided, expected 1, got 2",
                    ),
                ],
            ),
            (
                "( sum(m, m) 5 )",
                &[
                    (
                        2,
                        13,
                        "wrong number of arguments for aggregate expression provided, expected 1, got 2",
                    ),
                    (12, 13, r#"unexpected number "5""#),
                ],
            ),
            (
                "m[5m 3s] + n[1s:2 3]",
                &[(
                    5,
                    7,
                    r#"unexpected duration "3s" in subquery or range, expected ":" or "]""#,
                )],
            ),
            (
                "m[5m,1m]",
                &[(
                    4,
                    5,
                    r#"unexpected "," in subquery or range, expected ":" or "]""#,
                )],
            ),
            (
                "topk(1, sum(m m), n)",
                &[
                    (14, 15, r#"unexpected identifier "m" in aggregation"#),
                    (8, 6, "no arguments for aggregate expression provided"),
                    (16, 17, r#"unexpected ",""#),
                ],
            ),
            (
                "sum(sum(m m) m)",
                &[
                    (10, 11, r#"unexpected identifier "m" in aggregation"#),
                    (4, 0, "no arguments for aggregate expression provided"),
                    (13, 14, r#"unexpected identifier "m""#),
                ],
            ),
            (
                "m offset m offset 5m",
                &[(
                    9,
                    10,
                    r#"unexpected identifier "m" in offset, expected number, duration, step(), or range()"#,
                )],
            ),
            (
                "topk(m) by (1",
                &[
                    (
                        12,
                        13,
                        r#"unexpected number "1" in grouping opts, expected label"#,
                    ),
                    (13, 13, "unclosed left parenthesis"),
                ],
            ),
            (
                "m @ start m",
                &[(
                    10,
                    11,
                    r#"unexpected identifier "m" in @, expected timestamp"#,
                )],
            ),
            (
                "sum(m by",
                &[
                    (6, 8, "unexpected <by> in aggregation"),
                    (0, 0, "no arguments for aggregate expression provided"),
                    (8, 8, "unclosed left parenthesis"),
                ],
            ),
            (
                "m[1m:2 1",
                &[
                    (
                        7,
                        8,
                        r#"unexpected number "1" in subquery selector, expected "]""#,
                    ),
                    (8, 8, "unclosed left bracket"),
                ],
            ),
            (
                "m + on group_left",
                &[
                    (
                        7,
                        17,
                        r#"unexpected <group_left> in grouping opts, expected "(""#,
                    ),
                    (
                        17,
                        17,
                        r#"unexpected end of input in grouping opts, expected "(""#,
                    ),
                ],
            ),
            (
                "(m @ start 1 + )",
                &[
                    (11, 12, r#"unexpected number "1" in @, expected timestamp"#),
                    (15, 16, r#"unexpected ")""#),
                ],
            ),
            (
                "m + on ,",
                &[(7, 8, r#"unexpected "," in grouping opts, expected "(""#)],
            ),
            (
                "sum by (without) (m)",
                &[(
                    8,
                    15,
                    "unexpected <without> in grouping opts, expected label",
                )],
            ),
            (
                "m + on (without) n",
                &[(
                    8,
                    15,
                    "unexpected <without> in grouping opts, expected label",
                )],
            ),
            (
                r#"m{a="b" "c",}"#,
                &[(
                    8,
                    11,
                    r#"unexpected string "\"c\"" in label matching, expected "," or "}""#,
                )],
            ),
            (
                r#"{a=~"(" b}"#,
                &[
                    (1, 7, "error parsing regexp: missing closing ): `(`"),
                    (
                        8,
                        9,
                        r#"unexpected identifier "b" in label matching, expected "," or "}""#,
                    ),
                ],
            ),
            (
                "quantile(m)))",
                &[
                    (12, 13, "unexpected right parenthesis ')'"),
                    (
                        0,
                        12,
                        "wrong number of arguments for aggregate expression provided, expected 2, got 1",
                    ),
                ],
            ),
            (
                "(quantile(m) #)\n)",
                &[(
                    1,
                    15,
                    "wrong number of arguments for aggregate expression provided, expected 2, got 1",
                )],
            ),
            (
                "(quantile(m) # c\n)",
                &[(
                    1,
                    18,
                    "wrong number of arguments for aggregate expression provided, expected 2, got 1",
                )],
            ),
        ];
        for (query, expected) in cases {
            let output = parse(query.as_bytes(), ParserOptions::default(), |pattern| {
                Selector::compile_in(pattern, None)
            });
            let errors: Vec<_> = output
                .errors
                .iter()
                .map(|error| {
                    let message = std::str::from_utf8(&error.message).unwrap();
                    (error.span.start, error.span.end, message)
                })
                .collect();
            assert_eq!(errors, *expected, "{query}");
        }
    }

    #[test]
    fn cancellation_during_scanning_and_recovery_releases_partial_parse() {
        for input in [
            [b"sum by(".as_slice(), &b"a,".repeat(100_000), b"a)(m)"].concat(),
            [b"sum by(".as_slice(), &b"@ ".repeat(100_000), b")(m)"].concat(),
            [b"(m offset (1 2)".as_slice(), &b" n".repeat(100_000), b")"].concat(),
        ] {
            let engine = EngineAccounting::default();
            let account = engine.query();
            let control = Control::default();
            let output = interrupt_during(&account, &control, || {
                parse_in(
                    &input,
                    ParserOptions::default(),
                    |_| -> Result<Result<Strong<dyn CompiledMatcher>, Vec<u8>>, Interrupted> {
                        panic!("unexpected matcher")
                    },
                    Some(&account),
                    Some(&control),
                )
            });
            assert!(matches!(output, Err(Interrupted::Cancelled)));
            assert!(account.snapshot().memory[MemoryKind::Compiled as usize].peak > 0);
            account.snapshot().assert_memory_released();
            drop(account);
            engine.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn large_invalid_expression_retains_ordered_errors_after_ast_release() {
        let count = 1024;
        let input = [b"1".as_slice(), &b" + \"x\"".repeat(count)].concat();
        let engine = EngineAccounting::default();
        let account = engine.query();
        let control = Control::default();
        let output = parse_in(
            &input,
            ParserOptions::default(),
            |_| -> Result<Result<Strong<dyn CompiledMatcher>, Vec<u8>>, Interrupted> {
                panic!("unexpected matcher")
            },
            Some(&account),
            Some(&control),
        )
        .unwrap();
        assert_eq!(output.errors.len(), count);
        for (index, error) in output.errors.iter().enumerate() {
            assert_eq!(
                error.span,
                Span {
                    start: 4 + index * 6,
                    end: 7 + index * 6
                }
            );
            assert_eq!(
                error.message.as_ref(),
                b"binary expression must contain only scalar and instant vector types"
            );
        }
        let ParseOutput { arena, errors, .. } = output;
        drop(arena);
        let retained = errors.capacity() * size_of::<ParseError>()
            + errors
                .iter()
                .map(|error| error.message.capacity())
                .sum::<usize>();
        assert_eq!(
            account.snapshot().memory[MemoryKind::Compiled as usize].current,
            retained as u64
        );
        drop(errors);
        account.snapshot().assert_memory_released();
        drop(account);
        engine.snapshot().assert_memory_released();
    }

    #[test]
    fn regex_callback_unwind_releases_constructed_nodes_and_parser_scratch() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let control = Control::default();
        let input = [
            b"(".repeat(1024),
            b"m + m{l=~\"a\"}".to_vec(),
            b")".repeat(1024),
        ]
        .concat();
        let result = std::panic::catch_unwind(std::panic::AssertUnwindSafe(|| {
            parse_in(
                &input,
                ParserOptions::default(),
                |_| -> Result<Result<Strong<dyn CompiledMatcher>, Vec<u8>>, Interrupted> {
                    assert!(account.snapshot().memory[MemoryKind::Compiled as usize].current > 0);
                    panic!("regex callback fault")
                },
                Some(&account),
                Some(&control),
            )
        }));
        assert!(result.is_err());
        assert!(account.snapshot().memory[MemoryKind::Compiled as usize].peak > 0);
        account.snapshot().assert_memory_released();
        drop(account);
        engine.snapshot().assert_memory_released();
    }

    #[test]
    fn parenthesized_offsets_follow_the_duration_fallback_grammar() {
        for (query, selector_root) in [
            ("m offset (1s) + 1", true),
            ("m offset (1s) ^ 2", true),
            ("m offset --1s + 1", true),
            ("m offset +(1s) + 1", false),
            ("m offset -(1s) + 1", false),
            ("m offset 1s + 1", false),
            ("m offset step() + 1", false),
            ("m offset min_of(1s,2s) + 1", false),
        ] {
            let output = expression(query);
            assert_eq!(
                matches!(
                    output.arena[output.root.unwrap()].expression,
                    Expr::Selector(_)
                ),
                selector_root,
                "{query}"
            );
        }
    }

    #[test]
    fn parenthesized_offsets_retain_source_lookahead_positions() {
        for (query, include_enclosing_close) in [
            ("abs(m offset (1s*1))", true),
            ("abs(m offset --1s)", true),
            ("abs(m offset +(1s*1))", false),
            ("abs(m offset 1s)", false),
            ("abs(m offset step())", false),
        ] {
            let output = expression(query);
            let selector = output
                .arena
                .nodes
                .iter()
                .find(|node| matches!(node.expression, Expr::Selector(_)))
                .unwrap();
            assert_eq!(
                selector.span,
                Span {
                    start: 4,
                    end: query.len() - usize::from(!include_enclosing_close)
                },
                "{query}"
            );
        }
    }
}
