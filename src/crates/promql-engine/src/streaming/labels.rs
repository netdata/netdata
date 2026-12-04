// SPDX-License-Identifier: GPL-3.0-or-later
//! Label operations on a series before its productive values are published.
use super::*;
use crate::{result::OwnedLabels, storage::LabelRef};

#[derive(Clone, Copy)]
pub(super) enum SeriesRoot {
    Values,
    Absent(NodeId),
    AbsentOverTime(NodeId),
    LabelCalls(NodeId),
}

impl SeriesRoot {
    pub(super) fn from_expression(
        query: &CompiledQuery,
        prepared: &Prepared<'_>,
        node: NodeId,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(Self, NodeId), EvaluationError> {
        let expression = &query.expression;
        if let Expr::Call {
            function: Some(function),
            arguments,
        } = &expression.arena[node].expression
            && function.name == "absent"
            && let [argument] = &arguments[..]
        {
            let argument = prepared
                .preprocessing
                .child(expression, node, *argument, control, account)?;
            return Ok((
                Self::Absent(argument),
                expression
                    .arena
                    .unparenthesized(argument, control, account)?,
            ));
        }
        let input = walk_label_calls(query, prepared, node, control, account, |_| Ok(()))?;
        let root = if input == node {
            Self::Values
        } else {
            Self::LabelCalls(node)
        };
        Ok((root, input))
    }

    pub(super) fn absence(self) -> Option<NodeId> {
        match self {
            Self::Absent(argument) | Self::AbsentOverTime(argument) => Some(argument),
            _ => None,
        }
    }

    pub(super) fn prepare_labels<'q>(
        self,
        query: &'q CompiledQuery,
        prepared: &Prepared<'_>,
        child_labels: LabelProjection,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Option<LabelRewrites<'q>>, EvaluationError> {
        let Self::LabelCalls(node) = self else {
            return Ok(None);
        };
        let mut operations = AccountedVec::new(account, MemoryKind::Workspace);
        // Go validates outer literals before it evaluates their child or expands its series.
        walk_label_calls(query, prepared, node, control, account, |call| {
            operations.push(LabelOperation::prepare(
                &query.expression,
                call,
                prepared,
                account,
                control,
            )?);
            Ok(())
        })?;
        let drop_at_root =
            query.options.delayed_name_removal && child_labels != LabelProjection::All;
        Ok(Some(LabelRewrites {
            operations,
            input: if drop_at_root {
                LabelProjection::All
            } else {
                child_labels
            },
            drop_at_root,
        }))
    }
}

fn walk_label_calls(
    query: &CompiledQuery,
    prepared: &Prepared<'_>,
    mut node: NodeId,
    control: &Control,
    account: &QueryAccounting,
    mut visit: impl FnMut(NodeId) -> Result<(), EvaluationError>,
) -> Result<NodeId, EvaluationError> {
    let expression = &query.expression;
    while label_functions::is_label_call(&expression.arena[node].expression) {
        visit(node)?;
        let Expr::Call { arguments, .. } = &expression.arena[node].expression else {
            unreachable!("label call");
        };
        let input =
            prepared
                .preprocessing
                .child(expression, node, arguments[0], control, account)?;
        node = expression.arena.unparenthesized(input, control, account)?;
    }
    Ok(node)
}

pub(super) struct LabelRewrites<'q> {
    operations: AccountedVec<AccountedBox<LabelOperation<'q>>>,
    input: LabelProjection,
    drop_at_root: bool,
}

impl LabelRewrites<'_> {
    fn rewrite(
        &self,
        series: &impl Series,
        control: &Control,
        account: &QueryAccounting,
        mut check: impl FnMut(usize, &OwnedLabels) -> Result<(), EvaluationError>,
    ) -> Result<OwnedLabels, EvaluationError> {
        control.check()?;
        let labels = series.label_views_checked(account, control)?;
        let mut row =
            OwnedLabels::copy_from_checked(&labels, account, MemoryKind::Workspace, control)?;
        drop(labels);
        if self.input != LabelProjection::All {
            crate::evaluator::drop_reserved(
                &mut row,
                self.input == LabelProjection::DropName,
                account,
                control,
            )?;
        }
        let mut drop_name = self.drop_at_root;
        for (depth, operation) in self.operations.iter().rev().enumerate() {
            if operation.apply(&mut row, account, control)? {
                drop_name = false;
            }
            check(depth, &row)?;
        }
        if self.drop_at_root {
            if drop_name {
                crate::evaluator::drop_reserved(&mut row, false, account, control)?;
            }
            // Members that wrote a name still participate in the final identity check.
            check(self.operations.len(), &row)?;
        }
        Ok(row)
    }

    pub(super) fn check<Q: QueryProvider>(
        &self,
        catalog: &Catalog<'_, Q>,
        selector: NodeId,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        let merger = EvaluationError::Unsupported(
            "streaming selector output keys require a productive merger",
        );
        if projected_keys_collide(catalog, selector, self.input, control, account)? {
            return Err(merger.into());
        }
        catalog.with_roster(selector, |roster| {
            let context = AllocationContext::new(account, MemoryKind::Workspace);
            let mut hashes = AccountedVec::new(account, MemoryKind::Workspace);
            if roster.len() > 1 {
                for _ in 0..self.operations.len() + usize::from(self.drop_at_root) {
                    control.check()?;
                    hashes.push(AccountedVec::with_capacity_in(roster.len(), Some(&context)));
                }
            }
            // Discard the temporary row after recording its identities at each call and at cleanup.
            for member in roster {
                match self.rewrite(&member.value, control, account, |depth, row| {
                    if let Some(keys) = hashes.get_mut(depth) {
                        keys.push(crate::label_hash::full(row, control, account)?);
                    }
                    Ok(())
                }) {
                    Err(EvaluationError::Runtime(_)) => {
                        return Err(EvaluationError::Unsupported(
                            "streaming label encoding requires a productive member",
                        )
                        .into());
                    }
                    result => {
                        result?;
                    }
                }
            }
            for keys in hashes {
                if !MergeGuard::new(keys, control, account)?.is_empty() {
                    return Err(merger.into());
                }
            }
            Ok(())
        })
    }
}

#[derive(Clone, Copy)]
pub(super) enum SeriesLabels<'a> {
    Projected(LabelProjection),
    Rewritten(&'a LabelRewrites<'a>),
}

impl SeriesLabels<'_> {
    pub(super) fn views<'s>(
        &'s self,
        series: &'s impl Series,
        rewritten: &'s std::cell::OnceCell<OwnedLabels>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<AccountedVec<LabelRef<'s>>, ExecutionError> {
        match self {
            Self::Projected(projection) => {
                Ok(projected_labels(series, *projection, control, account)?.1)
            }
            Self::Rewritten(calls) => {
                let labels = calls.rewrite(series, control, account, |_, _| Ok(()))?;
                Ok(rewritten
                    .get_or_init(|| labels)
                    .views_checked(account, control)?)
            }
        }
    }
}
