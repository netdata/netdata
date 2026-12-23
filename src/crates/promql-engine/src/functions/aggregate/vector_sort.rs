// SPDX-License-Identifier: GPL-3.0-or-later
// Sort semantics derive from pinned PromQL, Go sort and facette/natsort; see NOTICE.
use crate::{
    base::accounting::QueryAccounting,
    frontend::ast::{Expr, NodeId, ParsedExpression},
    model::label_sets,
    model::result::{LabelSet, label_position},
    plan::preparation::Prepared,
    plan::rules::EvaluationError,
};
use std::cmp::Ordering;

#[derive(Clone, Copy)]
enum Function {
    Numeric(bool),
    Labels(bool),
}
impl Function {
    fn parse(name: &str) -> Option<Self> {
        Some(match name {
            "sort" => Self::Numeric(false),
            "sort_desc" => Self::Numeric(true),
            "sort_by_label" => Self::Labels(false),
            "sort_by_label_desc" => Self::Labels(true),
            _ => return None,
        })
    }
}
pub(crate) fn numeric_less(descending: bool, left: f64, right: f64) -> bool {
    right.is_nan()
        || if descending {
            right < left
        } else {
            right > left
        }
}

pub(crate) fn is_sort(expression: &Expr) -> bool {
    matches!(expression, Expr::Call { function: Some(function), .. }
        if Function::parse(function.name).is_some())
}

pub(crate) enum Order {
    Numeric(bool),
    Labels {
        descending: bool,
        arguments: Vec<NodeId>,
    },
}

impl Order {
    pub(crate) fn prepare(
        expression: &ParsedExpression,
        prepared: &Prepared,
        node: NodeId,
        account: &QueryAccounting,
    ) -> Option<Self> {
        let Expr::Call {
            function: Some(function),
            arguments,
        } = &expression.arena[node].expression
        else {
            return None;
        };
        let descending = match Function::parse(function.name) {
            Some(Function::Numeric(descending)) => return Some(Self::Numeric(descending)),
            Some(Function::Labels(descending)) => descending,
            None => return None,
        };
        let mut labels = Vec::new();
        for &argument in &arguments[1..] {
            account.work(1);
            labels.push(
                prepared
                    .preprocessing
                    .child(expression, node, argument, account),
            );
        }
        Some(Self::Labels {
            descending,
            arguments: labels,
        })
    }

    pub(crate) fn validate_strings(
        &self,
        expression: &ParsedExpression,
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        let Self::Labels { arguments, .. } = self else {
            return Ok(());
        };
        for &node in &**arguments {
            account.work(1);
            if !matches!(expression.arena[node].expression, Expr::String(_)) {
                return Err(crate::functions::label_functions::string_literal_error(
                    account,
                ));
            }
        }
        Ok(())
    }
    pub(crate) fn compare_labels(
        &self,
        expression: &ParsedExpression,
        left: &(impl LabelSet + ?Sized),
        right: &(impl LabelSet + ?Sized),
        account: &QueryAccounting,
    ) -> Ordering {
        let Self::Labels {
            descending,
            arguments,
        } = self
        else {
            unreachable!()
        };
        for &node in &**arguments {
            account.work(1);
            let Expr::String(name) = &expression.arena[node].expression else {
                unreachable!("validated sort label")
            };
            let a = label_value(left, name, account);
            let b = label_value(right, name, account);
            if label_sets::equal(a, b, account) {
                continue;
            }
            let before = natural_before(a, b, account);
            return if before != *descending {
                Ordering::Less
            } else {
                Ordering::Greater
            };
        }
        let order = compare_full_labels(left, right, account);
        if *descending { order.reverse() } else { order }
    }
}

fn label_value<'a>(
    labels: &'a (impl LabelSet + ?Sized),
    name: &[u8],
    account: &QueryAccounting,
) -> &'a [u8] {
    // Go's `Labels.Get("")` returns "" without looking (labels_stringlabels.go 192-195),
    // also when an empty name was written by `histogram_quantiles`.
    if name.is_empty() || !labels.keeps_label(name) {
        return b"";
    }
    label_position(labels, name, account).map_or(&b""[..], |index| labels.label_at(index).value)
}

fn compare_full_labels(
    left: &(impl LabelSet + ?Sized),
    right: &(impl LabelSet + ?Sized),
    account: &QueryAccounting,
) -> Ordering {
    let mut left = (0..left.label_count())
        .map(|i| left.label_at(i))
        .filter(|label| left.keeps_label(label.name));
    let mut right = (0..right.label_count())
        .map(|i| right.label_at(i))
        .filter(|label| right.keeps_label(label.name));
    loop {
        let (a, b) = match (left.next(), right.next()) {
            (Some(a), Some(b)) => (a, b),
            (None, None) => return Ordering::Equal,
            (None, Some(_)) => return Ordering::Less,
            (Some(_), None) => return Ordering::Greater,
        };
        account.work(1);
        let order = label_sets::compare(a.name, b.name, account);
        if !order.is_eq() {
            return order;
        }
        let order = label_sets::compare(a.value, b.value, account);
        if !order.is_eq() {
            return order;
        }
    }
}
fn chunk_end(value: &[u8], start: usize, account: &QueryAccounting) -> usize {
    let digits = value[start].is_ascii_digit();
    let mut end = start;
    while end < value.len() && value[end].is_ascii_digit() == digits {
        account.work(1);
        end += 1;
    }
    end
}
fn chunk_integer(value: &[u8], account: &QueryAccounting) -> Option<i64> {
    let mut number = 0_i64;
    for &byte in value {
        account.work(1);
        if !byte.is_ascii_digit() {
            return None;
        }
        let Some(next) = number
            .checked_mul(10)
            .and_then(|n| n.checked_add(i64::from(byte - b'0')))
        else {
            return None;
        };
        number = next;
    }
    Some(number)
}
fn natural_before(a: &[u8], b: &[u8], account: &QueryAccounting) -> bool {
    let (mut left, mut right) = (0, 0);
    while left < a.len() {
        account.work(1);
        if right == b.len() {
            return false;
        }
        let next_left = chunk_end(a, left, account);
        let next_right = chunk_end(b, right, account);
        let a_chunk = &a[left..next_left];
        let b_chunk = &b[right..next_right];
        let order = match (
            chunk_integer(a_chunk, account),
            chunk_integer(b_chunk, account),
        ) {
            (Some(a), Some(b)) => a.cmp(&b),
            _ => label_sets::compare(a_chunk, b_chunk, account),
        };
        if !order.is_eq() {
            return order.is_lt();
        }
        if next_left == a.len() {
            return true;
        }
        if next_right == b.len() {
            return false;
        }
        left = next_left;
        right = next_right;
    }
    false
}

#[cfg(test)]
mod tests {

    use super::*;
    use crate::base::accounting::EngineAccounting;

    #[test]
    fn natural_order_preserves_source_nonstrict_and_overflow_cases() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        for (left, right, before) in [
            (b"".as_slice(), b"v1".as_slice(), false),
            (b"v1", b"", false),
            (b"v1", b"v01", true),
            (b"v01", b"v1", true),
            (b"v2", b"v10", true),
            (b"v9223372036854775807", b"v9223372036854775808", true),
            (b"v9223372036854775808", b"v9223372036854775807", false),
        ] {
            assert_eq!(natural_before(left, right, &account), before);
        }
    }
}
