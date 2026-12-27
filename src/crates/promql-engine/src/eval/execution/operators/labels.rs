// SPDX-License-Identifier: GPL-3.0-or-later
//! Per-series identities through pointwise maps and label operations.
use super::*;
use crate::{model::result::OwnedLabels, storage::LabelRef};

pub(super) fn publication_views<'a>(
    mut views: Vec<LabelRef<'a>>,
    drop_reserved: bool,
    account: &QueryAccounting,
) -> Result<Vec<LabelRef<'a>>, ExecutionError> {
    if drop_reserved {
        crate::plan::rules::check_reserved_name(views.first().map(|l| l.name), account)?;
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
        account: &QueryAccounting,
    ) -> (SeriesRoot, NodeId) {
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
                .child(expression, node, *argument, account);
            return (
                Self::Absent(argument),
                expression.arena.unparenthesized(argument, account),
            );
        }
        (Self::Values, node)
    }

    pub(super) fn absence(self) -> Option<NodeId> {
        match self {
            Self::Absent(argument) | Self::AbsentOverTime(argument) => Some(argument),
            Self::Values => None,
        }
    }
}

pub(super) fn prepare_calls<'a>(
    maps: &[Map],
    query: &'a CompiledQuery,
    prepared: &Prepared<'_>,
    account: &QueryAccounting,
) -> Result<Vec<Box<LabelOperation<'a>>>, EvaluationError> {
    let mut calls = Vec::new();
    // Go validates outer literals before evaluating their input or expanding its series.
    for map in maps {
        if let Map::Labels(node) = map {
            calls.push(LabelOperation::prepare(
                &query.expression,
                *node,
                prepared,
                account,
            )?);
        }
    }
    Ok(calls)
}

pub(super) fn rewrite_prepared<'a>(
    maps: &[Map],
    calls: &[Box<LabelOperation<'a>>],
    child: LabelProjection,
    delayed: bool,
    root_cleanup: bool,
    series: &impl Series,
    mut visit_label: impl FnMut(usize),
    account: &QueryAccounting,
    mut identity: impl FnMut(&OwnedLabels) -> Result<(), EvaluationError>,
) -> Result<(OwnedLabels, bool), EvaluationError> {
    let labels = crate::storage::label_views(series, account);
    let mut row = OwnedLabels::copy_from_checked(&labels, account);
    drop(labels);
    let mut drop_name = child != LabelProjection::All;
    if drop_name && !delayed {
        crate::plan::rules::drop_reserved(&mut row, child == LabelProjection::DropName, account)?;
    }
    let mut calls = calls.iter().rev();
    let mut wrote_outer_name = false;
    for (depth, map) in maps.iter().enumerate().rev() {
        if let Map::Labels(_) = map {
            visit_label(depth);
            let call = calls.next().expect("prepared label call");
            if call.apply(&mut row, account)? {
                drop_name = false;
                wrote_outer_name = depth == 0;
            }
            identity(&row)?;
            continue;
        }
        let projection = map.projects(LabelProjection::All);
        if projection != LabelProjection::All {
            drop_name = true;
            if !delayed {
                crate::plan::rules::drop_reserved(
                    &mut row,
                    projection == LabelProjection::DropName,
                    account,
                )?;
                identity(&row)?;
            }
        }
    }
    if root_cleanup {
        if drop_name {
            crate::plan::rules::drop_reserved(&mut row, false, account)?;
        }
        // Members whose last name write cleared DropName still share this output roster.
        identity(&row)?;
    }
    Ok((row, wrote_outer_name))
}
