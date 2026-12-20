// SPDX-License-Identifier: GPL-3.0-or-later
// Request read scopes derive from pinned PromQL FindMinMaxTime; see NOTICE.
use crate::{
    base::accounting::{AccountedVec, MemoryKind, QueryAccounting},
    frontend::ast::{Expr, MatchType, NodeId, ParsedExpression},
    plan::evaluator::EvaluationOptions,
    plan::query_preparation::{Prepared, SelectorReference},
    storage::{Control, Interrupted, SelectionHints, TimeBounds},
};

#[derive(Clone, Copy, Default)]
struct Scope {
    offset_ns: i64,
    range_ns: i64,
    fixed_ms: Option<i64>,
    eval_range_ns: i64,
}

fn selector_bounds(
    options: EvaluationOptions,
    scope: Scope,
    reference: SelectorReference,
    anchored: bool,
    smoothed: bool,
    lookback_ns: i64,
) -> TimeBounds {
    let (mut start_ms, mut end_ms) = if let Some(time) = reference.timestamp_ms {
        (time, time)
    } else {
        let start = scope.fixed_ms.unwrap_or(options.start_ms);
        let end = scope.fixed_ms.unwrap_or(options.end_ms);
        (
            start
                .wrapping_sub(scope.offset_ns / 1_000_000)
                .wrapping_sub(scope.range_ns / 1_000_000),
            end.wrapping_sub(scope.offset_ns / 1_000_000),
        )
    };
    let range_ms = if scope.eval_range_ns == 0 {
        options.lookback_ms
    } else if anchored || smoothed {
        scope.eval_range_ns.wrapping_add(lookback_ns) / 1_000_000
    } else {
        scope.eval_range_ns / 1_000_000
    };
    start_ms = start_ms.wrapping_sub(range_ms.wrapping_sub(1));
    if smoothed {
        end_ms = end_ms.wrapping_add(options.lookback_ms);
    }
    let offset_ms = reference.offset_ns / 1_000_000;
    TimeBounds {
        start_ms: start_ms.wrapping_sub(offset_ms),
        end_ms: end_ms.wrapping_sub(offset_ms),
    }
}

fn include(bounds: &mut Option<TimeBounds>, value: TimeBounds) {
    if let Some(bounds) = bounds {
        bounds.start_ms = bounds.start_ms.min(value.start_ms);
        bounds.end_ms = bounds.end_ms.max(value.end_ms);
    } else {
        *bounds = Some(value);
    }
}

pub(crate) struct SelectionSite<'a> {
    pub(crate) node: NodeId,
    pub(crate) bounds: TimeBounds,
    pub(crate) hints: SelectionHints<'a>,
}

#[derive(Debug, PartialEq, Eq)]
pub(crate) struct TierResolution {
    pub(crate) ceiling_ms: i64,
    pub(crate) last_ms: i64,
    pub(crate) counter: bool,
    pub(crate) average: bool,
}

/// The native provider shares a series across selector sites, so settle its constraints before expansion.
pub(crate) fn tier_resolution(
    expression: &ParsedExpression,
    sites: &[SelectionSite<'_>],
    options: EvaluationOptions,
    native_lookback: bool,
    control: &Control,
    account: &QueryAccounting,
) -> Result<Option<TierResolution>, Interrupted> {
    let mut ceiling = options.step_ms;
    if ceiling < 1000 || sites.is_empty() {
        return Ok(None);
    }
    for node in &expression.arena.nodes {
        control.check()?;
        account.work(1);
        match &node.expression {
            Expr::Subquery { .. }
            | Expr::Matrix {
                range_expression: Some(_),
                ..
            } => return Ok(None),
            Expr::Call {
                function: Some(f), ..
            } if f.name == "info" => return Ok(None),
            _ => (),
        }
    }
    let mut counter = false;
    let mut average = false;
    let mut instant = false;
    for site in sites {
        control.check()?;
        account.work(1);
        let Expr::Selector(s) = &expression.arena[site.node].expression else {
            return Ok(None);
        };
        if s.anchored
            || s.smoothed
            || s.modifiers.original_offset != 0
            || s.modifiers.original_offset_expression.is_some()
            || s.modifiers.timestamp.is_some()
            || s.modifiers.start_or_end.is_some()
        {
            return Ok(None);
        }
        let mut named = false;
        for matcher in s.matchers.iter().flatten() {
            control.check()?;
            account.work(1);
            if matcher.kind == MatchType::Equal
                && &*matcher.name == b"__name__"
                && !matcher.value.is_empty()
            {
                named = true;
                break;
            }
        }
        if !named {
            return Ok(None);
        }
        let width = site.hints.range_ms;
        if width == 0 {
            instant = true;
        } else {
            match site.hints.function {
                "rate" | "increase" => counter = true,
                "avg_over_time" => average = true,
                _ => return Ok(None),
            }
            ceiling = ceiling.min(width / 5);
        }
    }
    if instant && (!native_lookback || counter || average) {
        ceiling = ceiling.min(options.lookback_ms);
    }
    if ceiling >= 1000 && !(counter && average) {
        if let Some(span) = options
            .end_ms
            .checked_sub(options.start_ms)
            .filter(|span| *span >= 0)
        {
            let last = options.end_ms - span % options.step_ms;
            return Ok(Some(TierResolution {
                ceiling_ms: ceiling,
                last_ms: last,
                counter,
                average,
            }));
        }
    }
    Ok(None)
}

/// Syntax traversal precedes evaluation; identical selectors remain distinct sites.
pub(crate) fn selection_sites<'a>(
    expression: &'a ParsedExpression,
    options: EvaluationOptions,
    prepared: &Prepared,
    no_step_interval_ms: i64,
    control: &Control,
    account: &QueryAccounting,
) -> Result<AccountedVec<SelectionSite<'a>>, Interrupted> {
    #[derive(Clone, Copy, Default)]
    struct Hints<'a> {
        step_ns: i64,
        function: &'a str,
        by: bool,
        grouping: Option<&'a [AccountedVec<u8>]>,
    }
    let options = EvaluationOptions {
        start_ms: prepared.context.start_ms,
        end_ms: prepared.context.end_ms,
        ..options
    };
    let mut sites = AccountedVec::new(account, MemoryKind::Workspace);
    let mut tasks = AccountedVec::new(account, MemoryKind::Workspace);
    tasks.push((expression.root, Scope::default(), Hints::default()));
    while let Some((node, mut scope, mut hints)) = tasks.pop() {
        control.check()?;
        account.work(1);
        if prepared.flags().boundaries[node.0] {
            hints.by = false;
            hints.grouping = None;
        }
        let value = &expression.arena[node].expression;
        if let Expr::Selector(selector) = value {
            sites.push(SelectionSite {
                node,
                bounds: selector_bounds(
                    options,
                    scope,
                    SelectorReference {
                        timestamp_ms: prepared.timestamp(node, &selector.modifiers),
                        offset_ns: prepared.offset(node, selector.modifiers.original_offset),
                    },
                    selector.anchored,
                    selector.smoothed,
                    prepared.lookback_ns(options.lookback_ms),
                ),
                hints: SelectionHints {
                    step_ms: if hints.step_ns == 0 {
                        prepared.statement_interval()
                    } else {
                        hints.step_ns / 1_000_000
                    },
                    range_ms: scope.eval_range_ns / 1_000_000,
                    function: hints.function,
                    by: hints.by,
                    grouping: hints.grouping,
                },
            });
            continue;
        }
        // Grouping is only the immediate parent's, unlike the nearest function owner.
        hints.by = false;
        hints.grouping = None;
        match value {
            Expr::Aggregate {
                operator,
                grouping,
                without,
                ..
            } => {
                hints.function = operator.text().expect("aggregation text");
                hints.by = !without;
                hints.grouping = grouping.as_deref();
            }
            Expr::Call {
                function: Some(function),
                ..
            } => hints.function = function.name,
            Expr::Binary { .. } => hints.function = "",
            Expr::Matrix { range, .. } => scope.eval_range_ns = prepared.range(node, *range),
            Expr::Subquery {
                range,
                step,
                modifiers,
                ..
            } => {
                let offset = prepared.offset(node, modifiers.original_offset);
                let range = prepared.range(node, *range);
                scope.offset_ns = scope.offset_ns.wrapping_add(offset);
                scope.range_ns = scope.range_ns.wrapping_add(range);
                if let Some(time) = prepared.timestamp(node, modifiers) {
                    scope.offset_ns = offset;
                    scope.range_ns = range;
                    scope.fixed_ms = (time != i64::MAX).then_some(time);
                }
                let step = prepared.step(node, *step);
                hints.step_ns = if step == 0 {
                    no_step_interval_ms.wrapping_mul(1_000_000)
                } else {
                    step
                };
            }
            _ => (),
        }
        for child in value.children().rev() {
            control.check()?;
            account.work(1);
            tasks.push((
                prepared
                    .preprocessing
                    .child(expression, node, child, control, account)?,
                scope,
                hints,
            ));
        }
    }
    Ok(sites)
}

pub(crate) fn find(
    expression: &ParsedExpression,
    options: EvaluationOptions,
    prepared: &Prepared,
    control: &Control,
    account: &QueryAccounting,
) -> Result<TimeBounds, Interrupted> {
    let options = EvaluationOptions {
        start_ms: prepared.context.start_ms,
        end_ms: prepared.context.end_ms,
        ..options
    };
    let mut tasks = AccountedVec::new(account, MemoryKind::Workspace);
    tasks.push((expression.root, Scope::default()));
    let mut bounds = None::<TimeBounds>;
    while let Some((node, mut scope)) = tasks.pop() {
        control.check()?;
        account.work(1);
        match &expression.arena[node].expression {
            Expr::Selector(selector) => {
                include(
                    &mut bounds,
                    selector_bounds(
                        options,
                        scope,
                        SelectorReference {
                            timestamp_ms: prepared.timestamp(node, &selector.modifiers),
                            offset_ns: prepared.offset(node, selector.modifiers.original_offset),
                        },
                        selector.anchored,
                        selector.smoothed,
                        prepared.lookback_ns(options.lookback_ms),
                    ),
                );
            }
            Expr::Matrix {
                selector, range, ..
            } => {
                scope.eval_range_ns = prepared.range(node, *range);
                tasks.push((*selector, scope));
            }
            Expr::Subquery {
                expression,
                range,
                modifiers,
                ..
            } => {
                let offset = prepared.offset(node, modifiers.original_offset);
                let range = prepared.range(node, *range);
                scope.offset_ns = scope.offset_ns.wrapping_add(offset);
                scope.range_ns = scope.range_ns.wrapping_add(range);
                if let Some(time) = prepared.timestamp(node, modifiers) {
                    scope.offset_ns = offset;
                    scope.range_ns = range;
                    scope.fixed_ms = (time != i64::MAX).then_some(time);
                }
                tasks.push((*expression, scope));
            }
            Expr::Call {
                function: Some(function),
                arguments,
            } if function.name == "info" => {
                let reference =
                    prepared.info_reference(expression, arguments[0], control, account)?;
                let mut info_scope = scope;
                info_scope.eval_range_ns = 0;
                include(
                    &mut bounds,
                    selector_bounds(
                        options,
                        info_scope,
                        reference,
                        false,
                        false,
                        prepared.lookback_ns(options.lookback_ms),
                    ),
                );
                for child in arguments.iter().rev() {
                    control.check()?;
                    account.work(1);
                    tasks.push((*child, scope));
                }
            }
            value => {
                for child in value.children().rev() {
                    control.check()?;
                    account.work(1);
                    tasks.push((child, scope));
                }
            }
        }
    }
    Ok(bounds
        .filter(|bounds| bounds.end_ms != i64::MIN)
        .unwrap_or(TimeBounds {
            start_ms: 0,
            end_ms: 0,
        }))
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{
        base::accounting::EngineAccounting,
        frontend::{ast::ParserOptions, parser, selector::Selector},
    };

    #[test]
    fn native_resolution_uses_all_selector_roles_and_the_last_evaluated_time() {
        let options = EvaluationOptions {
            time_ms: 1_200_000,
            start_ms: 1_200_000,
            end_ms: 1_850_000,
            step_ms: 300_000,
            lookback_ms: 240_000,
            start_timestamps: false,
            delayed_name_removal: false,
        };
        for (query, expected) in [
            ("sum(m)", Some((240_000, false, false))),
            ("sum(m) / n", Some((240_000, false, false))),
            ("sum(rate(m[5m])) / 2", Some((60_000, true, false))),
            ("increase(m[1h])", Some((300_000, true, false))),
            ("m - avg_over_time(m[1h])", Some((240_000, false, true))),
            ("rate(a[10m]) / rate(b[5m])", Some((60_000, true, false))),
            ("rate(a[5m]) / b", Some((60_000, true, false))),
            ("rate(a[5m]) / avg_over_time(b[5m])", None),
            ("rate(m[4s])", None),
            ("count_over_time(m[1h])", None),
            ("{__name__=~\"m.+\"}", None),
            ("m offset 1m", None),
            ("m @ end()", None),
            ("m @ 123", None),
            ("avg_over_time(m[1h:1m])", None),
            ("info(m)", None),
            ("rate(m[5m] anchored)", None),
            ("rate(m[5m] smoothed)", None),
            ("rate(m[step()])", None),
            ("42", None),
        ] {
            let parsed = parser::parse(
                query.as_bytes(),
                ParserOptions {
                    experimental_functions: true,
                    extended_range_selectors: true,
                    ..ParserOptions::default()
                },
                |p| Selector::compile_in(p, None),
            );
            assert!(parsed.errors.is_empty(), "{query}: {:?}", parsed.errors);
            let expression = ParsedExpression {
                source: query.as_bytes().to_vec().into(),
                arena: parsed.arena,
                root: parsed.root.unwrap(),
            };
            let account = EngineAccounting::default().query();
            let control = Control::default();
            let prep = crate::plan::evaluator_order::preprocess(
                &expression,
                MemoryKind::Workspace,
                &control,
                &account,
            )
            .unwrap();
            let prepared = Prepared::new(
                &expression,
                &prep,
                crate::model::result::OutputHeader {
                    value_type: crate::frontend::ast::ValueType::Matrix,
                    start_ms: options.start_ms,
                    end_ms: options.end_ms,
                    step_ms: options.step_ms,
                },
                60_000,
                &control,
                &account,
            )
            .unwrap();
            let sites =
                selection_sites(&expression, options, &prepared, 60_000, &control, &account)
                    .unwrap();
            for tier_lookback in [false, true] {
                let observed = tier_resolution(
                    &expression,
                    &sites,
                    options,
                    tier_lookback,
                    &control,
                    &account,
                )
                .unwrap();
                let expected_plan = expected.map(|(ceiling_ms, counter, average)| TierResolution {
                    ceiling_ms: if tier_lookback && !counter && !average {
                        options.step_ms
                    } else {
                        ceiling_ms
                    },
                    last_ms: 1_800_000,
                    counter,
                    average,
                });
                assert_eq!(
                    observed, expected_plan,
                    "{query}, tier lookback {tier_lookback}"
                );
            }
        }
    }

    #[test]
    fn info_read_bounds_include_implicit_selection_in_original_scopes() {
        for (query, start_ms, end_ms, expected) in [
            ("info(last_over_time(m[1ms]))", 4000, 4000, (2001, 4000)),
            ("info(m @1 or n @3)", 1000, 4500, (-999, 4500)),
            (
                "last_over_time(info(m @1 or n @3)[2s:1s] offset 1s)",
                1000,
                4500,
                (-3999, 3500),
            ),
        ] {
            let parsed = parser::parse(
                query.as_bytes(),
                ParserOptions {
                    experimental_functions: true,
                    ..ParserOptions::default()
                },
                |pattern| Selector::compile_in(pattern, None),
            );
            assert!(parsed.errors.is_empty(), "{query}: {:?}", parsed.errors);
            let expression = ParsedExpression {
                source: query.as_bytes().to_vec().into(),
                arena: parsed.arena,
                root: parsed.root.unwrap(),
            };
            let account = EngineAccounting::default().query();
            let control = Control::default();
            let preprocessing = crate::plan::evaluator_order::preprocess(
                &expression,
                MemoryKind::Workspace,
                &Control::default(),
                &account,
            )
            .unwrap();
            let prepared = Prepared::new(
                &expression,
                &preprocessing,
                crate::model::result::OutputHeader {
                    value_type: crate::frontend::ast::ValueType::Vector,
                    start_ms,
                    end_ms,
                    step_ms: 1000,
                },
                60_000,
                &control,
                &account,
            )
            .unwrap();
            let bounds = find(
                &expression,
                EvaluationOptions {
                    time_ms: start_ms,
                    start_ms,
                    end_ms,
                    step_ms: 1000,
                    lookback_ms: 2000,
                    start_timestamps: false,
                    delayed_name_removal: false,
                },
                &prepared,
                &control,
                &account,
            )
            .unwrap();
            assert_eq!((bounds.start_ms, bounds.end_ms), expected, "{query}");
            drop(prepared);
            drop(preprocessing);
            account.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn static_scopes_union_all_selectors_and_use_request_endpoints() {
        let options = EvaluationOptions {
            time_ms: 1000,
            start_ms: 1000,
            end_ms: 5007,
            step_ms: 4000,
            lookback_ms: 500,
            start_timestamps: false,
            delayed_name_removal: false,
        };
        for (query, start_ms, end_ms) in [
            ("0", 0, 0),
            ("m", 501, 5007),
            ("m offset 1ms", 500, 5006),
            ("m[2s]", -999, 5007),
            ("m @ end() offset 1ms", 4507, 5006),
            ("sum_over_time((m @ start())[2s:1s] offset 1s)", 501, 1000),
            ("sum_over_time(m[2s:1s] @ end() offset 1s)", 1508, 4007),
            (
                "sum_over_time(sum_over_time(m[2s:1s] offset 1s)[3s:1s] offset 2s)",
                -7499,
                2007,
            ),
            (
                "sum_over_time(sum_over_time(m[2s:1s] @ start() offset 1s)[3s:1s] offset 2s)",
                -2499,
                0,
            ),
            ("m + scalar(anchor offset 1ms)", 500, 5007),
        ] {
            let parsed = parser::parse(query.as_bytes(), ParserOptions::default(), |pattern| {
                Selector::compile_in(pattern, None)
            });
            assert!(parsed.errors.is_empty(), "{query}: {:?}", parsed.errors);
            let expression = ParsedExpression {
                source: query.as_bytes().to_vec().into(),
                arena: parsed.arena,
                root: parsed.root.unwrap(),
            };
            let account = EngineAccounting::default().query();
            let preprocessing = crate::plan::evaluator_order::preprocess(
                &expression,
                MemoryKind::Workspace,
                &Control::default(),
                &account,
            )
            .unwrap();
            let prepared = Prepared::new(
                &expression,
                &preprocessing,
                crate::model::result::OutputHeader {
                    value_type: crate::frontend::ast::ValueType::Matrix,
                    start_ms: options.start_ms,
                    end_ms: options.end_ms,
                    step_ms: options.step_ms,
                },
                60_000,
                &Control::default(),
                &account,
            )
            .unwrap();
            let actual = find(
                &expression,
                options,
                &prepared,
                &Control::default(),
                &account,
            )
            .unwrap();
            assert_eq!(
                (actual.start_ms, actual.end_ms),
                (start_ms, end_ms),
                "{query}"
            );
            drop(prepared);
            drop(preprocessing);
            account.snapshot().assert_memory_released();
        }
    }
}
