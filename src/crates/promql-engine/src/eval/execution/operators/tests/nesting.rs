// SPDX-License-Identifier: GPL-3.0-or-later
//! Deeply nested plans, which must not use the call stack.
use super::*;

// Enough levels for recursive destruction to overflow a test thread's default 2 MiB stack.
const DROP_DEPTH: usize = 100_000;

fn prepare_and_drop(query: &[u8]) {
    let control = Control::default();
    let engine = Engine::default();
    let compiled = engine
        .compile(query, EngineOptions::default(), &control)
        .unwrap();
    let account = compiled.execution_accounting();
    let header = compiled
        .header(QueryRequest::Instant { time_ms: 1000 })
        .unwrap();
    let prepared = Prepared::new(
        &compiled.expression,
        &compiled.preprocessing,
        header,
        compiled.options.no_step_subquery_interval_ms,
        &control,
        &account,
    )
    .unwrap();
    let plan = PreparedQuery::prepare(&compiled, &prepared, &control, &account).unwrap();
    drop(plan);
    drop(prepared);
    drop(compiled);
    drop(account);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn deeply_nested_binary_plan_drops_without_recursion() {
    let mut expression = "missing + (".repeat(DROP_DEPTH);
    expression.push_str("missing");
    expression.extend(std::iter::repeat_n(')', DROP_DEPTH));
    prepare_and_drop(expression.as_bytes());
}

#[test]
fn deeply_nested_subquery_plan_drops_without_recursion() {
    let mut expression = "last_over_time((".repeat(DROP_DEPTH);
    expression.push_str("missing");
    expression.push_str(&")[1s:1s])".repeat(DROP_DEPTH));
    prepare_and_drop(expression.as_bytes());
}

#[test]
fn nested_sourced_arguments_evaluate_without_recursion() {
    // Enough levels for recursion to overflow a test thread's default 2 MiB stack.
    const DEPTH: usize = 10_000;
    let control = Control::default();
    let engine = Engine::default();
    let provider = FixtureProvider::new(1, 1, 1);
    for prefix in ["clamp_max(counter_total, scalar(", "quantile(scalar("] {
        let suffix = if prefix.starts_with("quantile") {
            "), counter_total)"
        } else {
            "))"
        };
        let mut expression = prefix.repeat(DEPTH);
        expression.push_str("counter_total");
        expression.push_str(&suffix.repeat(DEPTH));
        let compiled = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let (answer, _) = compiled
            .collect(&provider, QueryRequest::Instant { time_ms: 1000 }, &control)
            .unwrap();
        // The lone fixture member is 1. Clamping at 1 and taking its 1-quantile both yield 1.
        assert!(matches!(
            answer.series[0].points[0].value,
            OwnedValue::Float(1.0)
        ));
        provider.assert_closed();
    }
}
