// SPDX-License-Identifier: GPL-3.0-or-later
// Derived from pinned Prometheus promql/parser/ast.go; see NOTICE.
use super::{Span, functions::Function, token as token_types};
use crate::base::accounting::QueryAccounting;
use go_regex::Selector;
use std::{fmt, sync::Arc};
use token_types::TokenKind;

/// The type of the value of an expression.
#[derive(Clone, Copy, Debug, Eq, PartialEq)]
pub enum ValueType {
    /// A number without labels.
    Scalar,
    /// An instant vector: series with one sample each.
    Vector,
    /// A range vector: series with the samples of a time range.
    Matrix,
    String,
    /// Part of an expression that does not compile.
    #[doc(hidden)]
    Invalid,
}

impl ValueType {
    /// As in the documentation of the functions.
    pub(crate) const fn name(self) -> &'static str {
        match self {
            Self::Scalar => "scalar",
            Self::Vector => "vector",
            Self::Matrix => "matrix",
            Self::String => "string",
            Self::Invalid => "none",
        }
    }

    /// As in the messages of Prometheus.
    pub(crate) const fn diagnostic_name(self) -> &'static str {
        match self {
            Self::Scalar => "scalar",
            Self::Vector => "instant vector",
            Self::Matrix => "range vector",
            Self::String => "string",
            Self::Invalid => "none",
        }
    }
}

/// Such as `instant vector`, as in the messages of the engine.
impl fmt::Display for ValueType {
    fn fmt(&self, out: &mut fmt::Formatter<'_>) -> fmt::Result {
        out.write_str(self.diagnostic_name())
    }
}

/// Arena references keep traversal and destruction independent of nesting depth.
#[derive(Clone, Copy, Debug, Eq, Hash, PartialEq)]
pub struct NodeId(pub usize);

#[derive(Clone, Copy, Debug, Eq, PartialEq)]
#[repr(u8)]
pub enum MatchType {
    /// `=`
    Equal,
    /// `!=`
    NotEqual,
    /// `=~`
    Regex,
    /// `!~`
    NotRegex,
}

/// What a selector wants of one label. The name of a metric is the label `__name__`.
#[derive(Clone, Debug)]
pub struct Matcher {
    pub(crate) kind: MatchType,
    pub(crate) name: Vec<u8>,
    pub(crate) value: Vec<u8>,
    pub(crate) compiled: Option<Arc<Selector>>,
}

impl Matcher {
    pub fn kind(&self) -> MatchType {
        self.kind
    }

    /// The name of the label.
    pub fn name(&self) -> &[u8] {
        &self.name
    }

    /// The text or the regular expression.
    pub fn value(&self) -> &[u8] {
        &self.value
    }

    /// Whether the label may have this value. A series without the label has the empty value.
    pub fn matches(&self, value: &[u8]) -> bool {
        self.matches_with(value, None)
    }

    pub(crate) fn matches_with(&self, value: &[u8], accounting: Option<&QueryAccounting>) -> bool {
        let work = super::work::Work::new(accounting);
        match self.kind {
            MatchType::Equal => work.equal(&self.value, value),
            MatchType::NotEqual => !work.equal(&self.value, value),
            MatchType::Regex | MatchType::NotRegex => {
                work.step(value.len());
                let compiled = self.compiled.as_ref().expect("validated regexp matcher");
                compiled.matches(value) == (self.kind == MatchType::Regex)
            }
        }
    }

    pub(crate) fn copy_for(&self, account: Option<&QueryAccounting>) -> Self {
        let work = super::work::Work::new(account);
        Self {
            kind: self.kind,
            name: work.copy(&self.name),
            value: work.copy(&self.value),
            compiled: self.compiled.clone(),
        }
    }
}

#[derive(Clone, Copy, Debug, Default, Eq, PartialEq)]
#[repr(u8)]
pub enum Cardinality {
    #[default]
    OneToOne,
    ManyToOne,
    OneToMany,
    ManyToMany,
}

#[derive(Clone, Debug, Default)]
pub struct VectorMatching {
    pub cardinality: Cardinality,
    pub labels: Option<Vec<Vec<u8>>>,
    pub on: bool,
    pub include: Option<Vec<Vec<u8>>>,
    pub fill_left: Option<f64>,
    pub fill_right: Option<f64>,
}

#[derive(Clone, Debug, Default)]
pub struct SelectorModifiers {
    pub original_offset: i64,
    pub original_offset_expression: Option<NodeId>,
    pub timestamp: Option<i64>,
    pub start_or_end: Option<TokenKind>,
}

#[derive(Clone, Debug, Default)]
pub struct VectorSelector {
    pub name: Vec<u8>,
    pub modifiers: SelectorModifiers,
    pub matchers: Vec<Option<Matcher>>,
    pub skip_histogram_buckets: bool,
    pub bypass_empty_matcher_check: bool,
    pub anchored: bool,
    pub smoothed: bool,
}

impl VectorSelector {
    pub(crate) fn smooths_values(&self, source_clock: bool) -> bool {
        // Direct timestamp functions look up the original sample on its storage clock.
        self.smoothed && !source_clock
    }
}

#[derive(Clone, Debug)]
pub enum Expr {
    Number {
        value: f64,
        #[cfg_attr(
            not(any(test, feature = "fixtures")),
            expect(
                dead_code,
                reason = "Go's Duration flag; only the frontend helper's AST dump reads it"
            )
        )]
        duration: bool,
    },
    String(Vec<u8>),
    Selector(VectorSelector),
    Aggregate {
        operator: TokenKind,
        expression: Option<NodeId>,
        parameter: Option<NodeId>,
        grouping: Option<Vec<Vec<u8>>>,
        without: bool,
    },
    Binary {
        operator: TokenKind,
        left: NodeId,
        right: NodeId,
        matching: Option<VectorMatching>,
        return_bool: bool,
    },
    Call {
        function: Option<&'static Function>,
        arguments: Vec<NodeId>,
    },
    Matrix {
        selector: NodeId,
        range: i64,
        range_expression: Option<NodeId>,
    },
    Subquery {
        expression: NodeId,
        range: i64,
        range_expression: Option<NodeId>,
        modifiers: SelectorModifiers,
        step: i64,
        step_expression: Option<NodeId>,
    },
    Paren(NodeId),
    Unary {
        operator: TokenKind,
        expression: NodeId,
    },
    Duration {
        operator: TokenKind,
        left: Option<NodeId>,
        right: Option<NodeId>,
        wrapped: bool,
        #[cfg_attr(
            not(any(test, feature = "fixtures")),
            expect(
                dead_code,
                reason = "Go's StartPos; only the frontend helper's AST dump reads it"
            )
        )]
        start: usize,
        end: usize,
    },
}

impl Expr {
    /// Expression children after source duration preprocessing; modifier durations are separate.
    pub(crate) fn children(&self) -> impl DoubleEndedIterator<Item = NodeId> + '_ {
        let (fixed, slice): ([Option<NodeId>; 2], &[NodeId]) = match self {
            Self::Paren(child)
            | Self::Unary {
                expression: child, ..
            }
            | Self::Subquery {
                expression: child, ..
            }
            | Self::Matrix {
                selector: child, ..
            } => ([Some(*child), None], &[]),
            Self::Aggregate {
                expression,
                parameter,
                ..
            } => ([*expression, *parameter], &[]),
            Self::Binary { left, right, .. } => ([Some(*left), Some(*right)], &[]),
            Self::Call { arguments, .. } => ([None, None], arguments),
            _ => ([None, None], &[]),
        };
        fixed.into_iter().flatten().chain(slice.iter().copied())
    }
}

#[derive(Clone, Debug)]
pub struct Node {
    pub expression: Expr,
    pub span: Span,
    pub value_type: ValueType,
}

#[derive(Debug, Default)]
pub struct Arena {
    pub nodes: Vec<Node>,
}

impl Arena {
    /// Evaluation uses the inner argument without mutating captured source nodes.
    pub(crate) fn unparenthesized(&self, mut id: NodeId, account: &QueryAccounting) -> NodeId {
        while let Expr::Paren(child) = &self[id].expression {
            account.work(1);
            id = *child;
        }
        id
    }

    pub fn push(&mut self, expression: Expr, span: Span) -> NodeId {
        let value_type = match &expression {
            Expr::Number { .. } | Expr::Duration { .. } => ValueType::Scalar,
            Expr::String(_) => ValueType::String,
            Expr::Selector(_) | Expr::Aggregate { .. } => ValueType::Vector,
            Expr::Matrix { .. } | Expr::Subquery { .. } => ValueType::Matrix,
            Expr::Call { function, .. } => function.map_or(ValueType::Invalid, |f| f.return_type),
            Expr::Paren(child)
            | Expr::Unary {
                expression: child, ..
            } => self[*child].value_type,
            Expr::Binary { left, right, .. } => {
                if self[*left].value_type == ValueType::Scalar
                    && self[*right].value_type == ValueType::Scalar
                {
                    ValueType::Scalar
                } else {
                    ValueType::Vector
                }
            }
        };
        let id = NodeId(self.nodes.len());
        self.nodes.push(Node {
            expression,
            span,
            value_type,
        });
        id
    }
}

impl std::ops::Index<NodeId> for Arena {
    type Output = Node;

    fn index(&self, id: NodeId) -> &Self::Output {
        &self.nodes[id.0]
    }
}

impl std::ops::IndexMut<NodeId> for Arena {
    fn index_mut(&mut self, id: NodeId) -> &mut Self::Output {
        &mut self.nodes[id.0]
    }
}

/// The parts of PromQL that Prometheus has behind a flag. The default is that of Prometheus.
#[derive(Clone, Copy, Debug)]
pub struct ParserOptions {
    /// Functions and aggregations that Prometheus calls experimental.
    pub experimental_functions: bool,
    /// `fill`, `fill_left` and `fill_right` of a binary operation.
    pub binop_fill_modifiers: bool,
    /// `anchored` and `smoothed`.
    pub extended_range_selectors: bool,
    /// Arithmetic in a duration, as in `x[2 * 5m]`.
    pub duration_expressions: bool,
}

impl Default for ParserOptions {
    fn default() -> Self {
        Self {
            experimental_functions: false,
            binop_fill_modifiers: false,
            extended_range_selectors: false,
            duration_expressions: true,
        }
    }
}

#[derive(Clone, Debug, Eq, PartialEq)]
pub struct ParseError {
    pub span: Span,
    pub message: Vec<u8>,
}

#[derive(Debug)]
pub struct ParsedExpression {
    pub source: Vec<u8>,
    pub arena: Arena,
    pub root: NodeId,
}
