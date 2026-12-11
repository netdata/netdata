// SPDX-License-Identifier: GPL-3.0-or-later
//! Per-series identities through pointwise maps and label operations.
use super::*;
use crate::{result::OwnedLabels, storage::LabelRef};

pub(super) fn publication_views<'a>(
    mut views: AccountedVec<LabelRef<'a>>,
    drop_reserved: bool,
    control: &Control,
    account: &QueryAccounting,
) -> Result<AccountedVec<LabelRef<'a>>, ExecutionError> {
    if drop_reserved {
        crate::evaluator::check_reserved_name(views.first().map(|l| l.name), account, control)?;
        views.retain(|label| LabelProjection::DropReserved.keeps(label.name));
    }
    Ok(views)
}

#[derive(Clone, Copy)]
pub(super) enum SeriesRoot {
    Values,
    Absent(NodeId),
    AbsentOverTime(NodeId),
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
        Ok((Self::Values, node))
    }

    pub(super) fn absence(self) -> Option<NodeId> {
        match self {
            Self::Absent(argument) | Self::AbsentOverTime(argument) => Some(argument),
            Self::Values => None,
        }
    }
}

pub(super) struct OrderedLabels<'a> {
    maps: &'a [Map],
    calls: AccountedVec<AccountedBox<LabelOperation<'a>>>,
    child: LabelProjection,
    delayed: bool,
    root_cleanup: bool,
}

impl<'a> OrderedLabels<'a> {
    pub(super) fn prepare(
        maps: &'a [Map],
        query: &'a CompiledQuery,
        prepared: &Prepared<'_>,
        child: LabelProjection,
        root: SeriesRoot,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Option<Self>, EvaluationError> {
        if !maps.iter().any(|map| matches!(map, Map::Labels(_))) {
            return Ok(None);
        }
        let calls = Self::prepare_calls(maps, query, prepared, account, control)?;
        let delayed = query.options.delayed_name_removal;
        let root_cleanup = delayed
            && root.absence().is_none()
            && (child != LabelProjection::All
                || maps
                    .iter()
                    .any(|map| map.projects(LabelProjection::All) != LabelProjection::All));
        Ok(Some(Self {
            maps,
            calls,
            child,
            delayed,
            root_cleanup,
        }))
    }

    pub(super) fn prepare_calls(
        maps: &[Map],
        query: &'a CompiledQuery,
        prepared: &Prepared<'_>,
        account: &QueryAccounting,
        control: &Control,
    ) -> Result<AccountedVec<AccountedBox<LabelOperation<'a>>>, EvaluationError> {
        let mut calls = AccountedVec::new(account, MemoryKind::Workspace);
        // Go validates outer literals before evaluating their input or expanding its series.
        for map in maps {
            if let Map::Labels(node) = map {
                calls.push(LabelOperation::prepare(
                    &query.expression,
                    *node,
                    prepared,
                    account,
                    control,
                )?);
            }
        }
        Ok(calls)
    }

    fn rewrite(
        &self,
        series: &impl Series,
        before_distribution: Option<NodeId>,
        control: &Control,
        account: &QueryAccounting,
        identity: impl FnMut(&OwnedLabels) -> Result<(), EvaluationError>,
    ) -> Result<OwnedLabels, EvaluationError> {
        Self::rewrite_prepared(
            self.maps,
            &self.calls,
            self.child,
            self.delayed,
            self.root_cleanup,
            series,
            before_distribution,
            control,
            account,
            identity,
        )
        .map(|(row, _)| row)
    }

    pub(super) fn rewrite_prepared(
        maps: &[Map],
        calls: &[AccountedBox<LabelOperation<'a>>],
        child: LabelProjection,
        delayed: bool,
        root_cleanup: bool,
        series: &impl Series,
        before_distribution: Option<NodeId>,
        control: &Control,
        account: &QueryAccounting,
        mut identity: impl FnMut(&OwnedLabels) -> Result<(), EvaluationError>,
    ) -> Result<(OwnedLabels, bool), EvaluationError> {
        let labels = series.label_views_checked(account, control)?;
        let mut row =
            OwnedLabels::copy_from_checked(&labels, account, MemoryKind::Workspace, control)?;
        drop(labels);
        let mut drop_name = child != LabelProjection::All;
        if drop_name && !delayed {
            crate::evaluator::drop_reserved(
                &mut row,
                child == LabelProjection::DropName,
                account,
                control,
            )?;
        }
        let mut calls = calls.iter().rev();
        let mut wrote_outer_name = false;
        for (depth, map) in maps.iter().enumerate().rev() {
            control.check()?;
            if let Map::Labels(_) = map {
                let call = calls.next().expect("prepared label call");
                if call.apply(&mut row, account, control)? {
                    drop_name = false;
                    wrote_outer_name = depth == 0;
                }
                identity(&row)?;
                continue;
            }
            if let Map::Histogram { vector, .. } = map {
                if Some(*vector) == before_distribution {
                    return Ok((row, false));
                }
                if row.position(b"le", account, control)?.is_ok() {
                    return Err(maps::classic_buckets());
                }
            }
            let projection = map.projects(LabelProjection::All);
            if projection != LabelProjection::All {
                drop_name = true;
                if !delayed {
                    crate::evaluator::drop_reserved(
                        &mut row,
                        projection == LabelProjection::DropName,
                        account,
                        control,
                    )?;
                    identity(&row)?;
                }
            }
        }
        debug_assert!(before_distribution.is_none());
        if root_cleanup {
            if drop_name {
                crate::evaluator::drop_reserved(&mut row, false, account, control)?;
            }
            // Members whose last name write cleared DropName still share this output roster.
            identity(&row)?;
        }
        Ok((row, wrote_outer_name))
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
        let input = if self.delayed {
            LabelProjection::All
        } else {
            self.child
        };
        if projected_keys_collide(catalog, selector, input, control, account)? {
            return Err(merger.into());
        }
        catalog.with_roster(selector, |roster| {
            let context = AllocationContext::new(account, MemoryKind::Workspace);
            let mut hashes = AccountedVec::new(account, MemoryKind::Workspace);
            for member in roster {
                let mut depth = 0;
                match self.rewrite(&member.value, None, control, account, |row| {
                    if roster.len() > 1 {
                        if depth == hashes.len() {
                            hashes
                                .push(AccountedVec::with_capacity_in(roster.len(), Some(&context)));
                        }
                        hashes[depth].push(crate::label_hash::full(row, control, account)?);
                        depth += 1;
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
