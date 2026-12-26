// SPDX-License-Identifier: GPL-3.0-or-later
//! Absence label inference mirrors pinned Prometheus promql/functions.go:2848-2880.
use crate::{
    base::accounting::QueryAccounting,
    frontend::ast::{Expr, MatchType, NodeId, ParsedExpression},
    model::result::OwnedLabels,
};

pub(crate) fn labels(
    expression: &ParsedExpression,
    argument: NodeId,
    account: &QueryAccounting,
) -> OwnedLabels {
    let mut labels = OwnedLabels::new();
    let selector = match &expression.arena[argument].expression {
        Expr::Selector(selector) => selector,
        Expr::Matrix { selector, .. } => {
            let Expr::Selector(selector) = &expression.arena[*selector].expression else {
                unreachable!("matrix selector")
            };
            selector
        }
        _ => return labels,
    };
    let mut equalities = Vec::<&[u8]>::new();
    for matcher in selector.matchers.iter().flatten() {
        account.work(1);
        if matcher.name == b"__name__" {
            continue;
        }
        let mut seen = false;
        for name in &*equalities {
            account.work(1);
            if *name == &*matcher.name {
                seen = true;
                break;
            }
        }
        if matcher.kind == MatchType::Equal && !seen {
            labels.set(&matcher.name, &matcher.value, account);
            // Empty equality also prevents a later equality from restoring this label.
            equalities.push(&matcher.name);
        } else {
            labels.set(&matcher.name, b"", account);
        }
    }
    labels
}
