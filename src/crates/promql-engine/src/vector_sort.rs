// SPDX-License-Identifier: GPL-3.0-or-later
// Sort semantics derive from pinned PromQL, Go sort and facette/natsort; see NOTICE.
use crate::{
    accounting::{AccountedVec, AllocationContext, MemoryKind, QueryAccounting},
    binary_labels,
    evaluator::{EvaluatedSample, EvaluationError, EvaluationOptions},
    evaluator_roster::Descriptor,
    frontend::ast::{Expr, NodeId, ParsedExpression},
    go_sort_program::{Operation, Program, physical_index},
    position_index::PositionIndex,
    query_preparation::Prepared,
    result::{LabelSet, OwnedValue, label_position},
    shared::Strong,
    storage::{Control, Interrupted},
};
use std::{
    cell::RefCell,
    cmp::Ordering,
    sync::atomic::{AtomicUsize, Ordering as AtomicOrdering},
};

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
        arguments: AccountedVec<NodeId>,
    },
}

impl Order {
    pub(crate) fn prepare(
        expression: &ParsedExpression,
        prepared: &Prepared,
        node: NodeId,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Option<Self>, Interrupted> {
        let Expr::Call {
            function: Some(function),
            arguments,
        } = &expression.arena[node].expression
        else {
            return Ok(None);
        };
        let descending = match Function::parse(function.name) {
            Some(Function::Numeric(descending)) => return Ok(Some(Self::Numeric(descending))),
            Some(Function::Labels(descending)) => descending,
            None => return Ok(None),
        };
        let mut labels = AccountedVec::new(account, MemoryKind::Workspace);
        for &argument in &arguments[1..] {
            control.check()?;
            account.work(1);
            labels.push(
                prepared
                    .preprocessing
                    .child(expression, node, argument, control, account)?,
            );
        }
        Ok(Some(Self::Labels {
            descending,
            arguments: labels,
        }))
    }

    pub(crate) fn validate_strings(
        &self,
        expression: &ParsedExpression,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), EvaluationError> {
        let Self::Labels { arguments, .. } = self else {
            return Ok(());
        };
        for &node in &**arguments {
            control.check()?;
            account.work(1);
            if !matches!(expression.arena[node].expression, Expr::String(_)) {
                return Err(crate::label_functions::string_literal_error(
                    control, account,
                )?);
            }
        }
        Ok(())
    }
    pub(crate) fn compare_labels(
        &self,
        expression: &ParsedExpression,
        left: &(impl LabelSet + ?Sized),
        right: &(impl LabelSet + ?Sized),
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Ordering, Interrupted> {
        let Self::Labels {
            descending,
            arguments,
        } = self
        else {
            unreachable!()
        };
        for &node in &**arguments {
            control.check()?;
            account.work(1);
            let Expr::String(name) = &expression.arena[node].expression else {
                unreachable!("validated sort label")
            };
            let a = label_value(left, name, account, control)?;
            let b = label_value(right, name, account, control)?;
            if binary_labels::equal(a, b, control, account)? {
                continue;
            }
            let before = natural_before(a, b, control, account)?;
            return Ok(if before != *descending {
                Ordering::Less
            } else {
                Ordering::Greater
            });
        }
        let order = compare_full_labels(left, right, control, account)?;
        Ok(if *descending { order.reverse() } else { order })
    }
}

fn label_value<'a>(
    labels: &'a (impl LabelSet + ?Sized),
    name: &[u8],
    account: &QueryAccounting,
    control: &Control,
) -> Result<&'a [u8], Interrupted> {
    if !labels.keeps_label(name) {
        return Ok(b"");
    }
    Ok(label_position(labels, name, account, control)?
        .map_or(&b""[..], |index| labels.label_at(index).value))
}

fn compare_full_labels(
    left: &(impl LabelSet + ?Sized),
    right: &(impl LabelSet + ?Sized),
    control: &Control,
    account: &QueryAccounting,
) -> Result<Ordering, Interrupted> {
    let mut left = (0..left.label_count())
        .map(|i| left.label_at(i))
        .filter(|label| left.keeps_label(label.name));
    let mut right = (0..right.label_count())
        .map(|i| right.label_at(i))
        .filter(|label| right.keeps_label(label.name));
    loop {
        let (a, b) = match (left.next(), right.next()) {
            (Some(a), Some(b)) => (a, b),
            (None, None) => return Ok(Ordering::Equal),
            (None, Some(_)) => return Ok(Ordering::Less),
            (Some(_), None) => return Ok(Ordering::Greater),
        };
        control.check()?;
        account.work(1);
        let order = binary_labels::compare(a.name, b.name, control, account)?;
        if !order.is_eq() {
            return Ok(order);
        }
        let order = binary_labels::compare(a.value, b.value, control, account)?;
        if !order.is_eq() {
            return Ok(order);
        }
    }
}
fn chunk_end(
    value: &[u8],
    start: usize,
    control: &Control,
    account: &QueryAccounting,
) -> Result<usize, Interrupted> {
    let digits = value[start].is_ascii_digit();
    let mut end = start;
    while end < value.len() && value[end].is_ascii_digit() == digits {
        control.check()?;
        account.work(1);
        end += 1;
    }
    Ok(end)
}
fn chunk_integer(
    value: &[u8],
    control: &Control,
    account: &QueryAccounting,
) -> Result<Option<i64>, Interrupted> {
    let mut number = 0_i64;
    for &byte in value {
        control.check()?;
        account.work(1);
        if !byte.is_ascii_digit() {
            return Ok(None);
        }
        let Some(next) = number
            .checked_mul(10)
            .and_then(|n| n.checked_add(i64::from(byte - b'0')))
        else {
            return Ok(None);
        };
        number = next;
    }
    Ok(Some(number))
}
fn natural_before(
    a: &[u8],
    b: &[u8],
    control: &Control,
    account: &QueryAccounting,
) -> Result<bool, Interrupted> {
    let (mut left, mut right) = (0, 0);
    while left < a.len() {
        control.check()?;
        account.work(1);
        if right == b.len() {
            return Ok(false);
        }
        let next_left = chunk_end(a, left, control, account)?;
        let next_right = chunk_end(b, right, control, account)?;
        let a_chunk = &a[left..next_left];
        let b_chunk = &b[right..next_right];
        let order = match (
            chunk_integer(a_chunk, control, account)?,
            chunk_integer(b_chunk, control, account)?,
        ) {
            (Some(a), Some(b)) => a.cmp(&b),
            _ => binary_labels::compare(a_chunk, b_chunk, control, account)?,
        };
        if !order.is_eq() {
            return Ok(order.is_lt());
        }
        if next_left == a.len() {
            return Ok(true);
        }
        if next_right == b.len() {
            return Ok(false);
        }
        left = next_left;
        right = next_right;
    }
    Ok(false)
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::accounting::EngineAccounting;

    #[test]
    fn natural_order_preserves_source_nonstrict_and_overflow_cases() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let control = Control::default();
        for (left, right, before) in [
            (b"".as_slice(), b"v1".as_slice(), false),
            (b"v1", b"", false),
            (b"v1", b"v01", true),
            (b"v01", b"v1", true),
            (b"v2", b"v10", true),
            (b"v9223372036854775807", b"v9223372036854775808", true),
            (b"v9223372036854775808", b"v9223372036854775807", false),
        ] {
            assert_eq!(
                natural_before(left, right, &control, &account).unwrap(),
                before
            );
        }
        account.snapshot().assert_memory_released();
    }

    #[test]
    fn natural_chunk_walk_interrupts_without_allocating() {
        let engine = EngineAccounting::default();
        let account = engine.query();
        let control = Control::default();
        let name = vec![b'a'; 100_000];
        let before = account.snapshot().memory;
        let result = crate::test_storage::interrupt_during(&account, &control, || {
            natural_before(&name, b"b", &control, &account)
        });
        assert!(matches!(result, Err(Interrupted::Cancelled)));
        assert_eq!(account.snapshot().memory, before);
        account.snapshot().assert_memory_released();
    }
}
