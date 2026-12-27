// SPDX-License-Identifier: GPL-3.0-or-later
// Logical evaluation scope derives from pinned promql/engine.go preprocessing; see NOTICE.
use crate::{
    base::accounting::QueryAccounting,
    frontend::ast::{Expr, NodeId, ParsedExpression},
};

pub(crate) fn at_modifier_unsafe(name: &str) -> bool {
    matches!(
        name,
        "days_in_month"
            | "day_of_month"
            | "day_of_week"
            | "day_of_year"
            | "hour"
            | "minute"
            | "month"
            | "year"
            | "predict_linear"
            | "time"
            | "timestamp"
    )
}

pub(crate) struct EvaluationFlags {
    pub(crate) invariants: Vec<bool>,
    pub(crate) boundaries: Vec<bool>,
}

pub(crate) struct Preprocessing {
    pub(crate) visited: Vec<bool>,
    pub(crate) flags: EvaluationFlags,
}

impl Preprocessing {
    pub(crate) fn child(
        &self,
        expression: &ParsedExpression,
        parent: NodeId,
        child: NodeId,
        account: &QueryAccounting,
    ) -> NodeId {
        if self.visited[parent.0] {
            preprocessed_child(expression, parent, child, account)
        } else {
            child
        }
    }
}

fn preprocessed_child(
    expression: &ParsedExpression,
    parent: NodeId,
    child: NodeId,
    account: &QueryAccounting,
) -> NodeId {
    if matches!(
        expression.arena[parent].expression,
        Expr::Aggregate { .. } | Expr::Call { .. }
    ) {
        expression.arena.unparenthesized(child, account)
    } else {
        child
    }
}

/// Retain source helper visits and virtual edges without mutating the typed AST.
pub(crate) fn preprocess(
    expression: &ParsedExpression,
    account: &QueryAccounting,
) -> Preprocessing {
    let mut visited = Vec::new();
    for _ in &expression.arena.nodes {
        account.work(1);
        visited.push(false);
    }
    let flags = evaluation_flags(expression, account, Some(&mut visited), |_| {
        // Request preparation resolves INFO's contextual selector references.
        true
    });
    Preprocessing { visited, flags }
}

pub(crate) fn evaluation_flags(
    expression: &ParsedExpression,
    account: &QueryAccounting,
    mut visited: Option<&mut [bool]>,
    mut info_uniform: impl FnMut(NodeId) -> bool,
) -> EvaluationFlags {
    let mut result = EvaluationFlags {
        invariants: Vec::new(),
        boundaries: Vec::new(),
    };
    for _ in &expression.arena.nodes {
        account.work(1);
        result.invariants.push(false);
        result.boundaries.push(false);
    }
    let mut tasks = vec![(expression.root, false)];
    while let Some((node, finish)) = tasks.pop() {
        account.work(1);
        let value = &expression.arena[node].expression;
        if !finish {
            if let Some(visited) = &mut visited {
                visited[node.0] = true;
            }
            tasks.push((node, true));
            if let Expr::Aggregate {
                expression: Some(child),
                ..
            } = value
            {
                // The source strips Param's outer parentheses but does not visit its subtree.
                tasks.push((expression.arena.unparenthesized(*child, account), false));
            } else {
                for child in value.children().rev() {
                    account.work(1);
                    tasks.push((preprocessed_child(expression, node, child, account), false));
                }
            }
            continue;
        }
        let child = |child| preprocessed_child(expression, node, child, account);
        result.invariants[node.0] = match value {
            Expr::Number { .. } | Expr::String(_) | Expr::Duration { .. } => true,
            Expr::Selector(selector) => {
                selector.modifiers.timestamp.is_some() || selector.modifiers.start_or_end.is_some()
            }
            Expr::Subquery { modifiers, .. } => {
                modifiers.timestamp.is_some() || modifiers.start_or_end.is_some()
            }
            Expr::Aggregate {
                expression: Some(inner),
                ..
            } => result.invariants[child(*inner).0],
            Expr::Matrix {
                selector: inner, ..
            }
            | Expr::Paren(inner)
            | Expr::Unary {
                expression: inner, ..
            } => result.invariants[inner.0],
            Expr::Binary { left, right, .. } => {
                result.invariants[left.0] && result.invariants[right.0]
            }
            Expr::Call {
                function: Some(function),
                arguments,
            } => {
                let mut invariant = !at_modifier_unsafe(function.name);
                let mut fixed_timestamp = function.name == "timestamp";
                for (index, arg) in arguments.iter().enumerate() {
                    account.work(1);
                    let arg = child(*arg);
                    if function.name == "info" && index == 1 {
                        continue;
                    }
                    invariant &= result.invariants[arg.0];
                    fixed_timestamp &= result.invariants[arg.0]
                        && matches!(expression.arena[arg].expression, Expr::Selector(_));
                }
                if function.name == "info" {
                    invariant &= info_uniform(child(arguments[0]));
                }
                invariant || fixed_timestamp
            }
            _ => false,
        };
        match value {
            Expr::Binary { left, right, .. } if !result.invariants[node.0] => {
                let left_wrap = should_wrap(expression, &result, *left, account);
                let right_wrap = should_wrap(expression, &result, *right, account);
                result.boundaries[left.0] |= left_wrap;
                result.boundaries[right.0] |= right_wrap;
            }
            Expr::Call {
                function: Some(function),
                arguments,
            } if !result.invariants[node.0] => {
                for (index, arg) in arguments.iter().enumerate() {
                    account.work(1);
                    if function.name == "info" && index == 1 {
                        continue;
                    }
                    let arg = child(*arg);
                    let wrap = should_wrap(expression, &result, arg, account);
                    result.boundaries[arg.0] |= wrap;
                }
            }
            Expr::Subquery {
                expression: inner, ..
            } => {
                result.boundaries[inner.0] |= result.invariants[inner.0];
            }
            _ => (),
        }
    }
    result.boundaries[expression.root.0] |=
        should_wrap(expression, &result, expression.root, account);
    result
}

fn should_wrap(
    expression: &ParsedExpression,
    flags: &EvaluationFlags,
    mut node: NodeId,
    account: &QueryAccounting,
) -> bool {
    if !flags.invariants[node.0] {
        return false;
    }
    loop {
        account.work(1);
        match &expression.arena[node].expression {
            Expr::Paren(inner)
            | Expr::Unary {
                expression: inner, ..
            } => node = *inner,
            Expr::Aggregate {
                expression: Some(inner),
                ..
            } => {
                node = preprocessed_child(expression, node, *inner, account);
            }
            Expr::Matrix { .. } | Expr::Subquery { .. } | Expr::Number { .. } | Expr::String(_) => {
                return false;
            }
            Expr::Call {
                function: Some(function),
                ..
            } if matches!(function.name, "start" | "end" | "range" | "step") => {
                return false;
            }
            _ => return true,
        }
    }
}
