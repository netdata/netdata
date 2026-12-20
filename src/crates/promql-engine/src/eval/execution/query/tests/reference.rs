// SPDX-License-Identifier: GPL-3.0-or-later
//! Value bits, labels, diagnostics and logical counts captured with pinned Prometheus.
use super::*;
use serde_json::{Value, json};

fn bits(value: f64) -> String {
    format!("{:016x}", value.to_bits())
}

fn encoded(value: &OwnedValue) -> Value {
    match value {
        OwnedValue::Float(value) => json!(bits(*value)),
        OwnedValue::Histogram(value) => {
            let h = value.as_ref();
            let spans = |v: Option<&[crate::histogram::Span]>| {
                v.map(|v| {
                    v.iter()
                        .map(|s| [i64::from(s.offset), i64::from(s.length)])
                        .collect::<Vec<_>>()
                })
            };
            let buckets =
                |v: Option<&[f64]>| v.map(|v| v.iter().copied().map(bits).collect::<Vec<_>>());
            json!({
                "reset_hint": h.reset_hint, "schema": h.schema,
                "zero_threshold": bits(h.zero_threshold), "zero_count": bits(h.zero_count),
                "count": bits(h.count), "sum": bits(h.sum),
                "positive_spans": spans(h.positive_spans), "negative_spans": spans(h.negative_spans),
                "positive_buckets": buckets(h.positive_buckets), "negative_buckets": buckets(h.negative_buckets),
                "custom_values": buckets(h.custom_values),
            })
        }
    }
}

pub(super) fn check(
    query: &CompiledQuery,
    fixture: Option<&str>,
    answer: &CollectedResult,
    work: &QueryObservations,
) {
    let source = std::str::from_utf8(&query.expression.source).unwrap();
    let mut cases = include_str!("query_test_reference.jsonl")
        .lines()
        .map(|line| serde_json::from_str::<Value>(line).unwrap())
        .filter(|case| {
            case["query"] == source
                && case["delayed"] == query.options.delayed_name_removal
                && case["fixture"].as_str() == fixture
        });
    let case = cases
        .next()
        .unwrap_or_else(|| panic!("missing reference for {source} {fixture:?}"));
    assert!(cases.next().is_none(), "ambiguous reference for {source}");
    let rows: Vec<_> = answer
        .series
        .iter()
        .map(|series| {
            let labels: Vec<_> = series
                .labels
                .0
                .iter()
                .map(|label| {
                    [
                        std::str::from_utf8(&label.name).unwrap(),
                        std::str::from_utf8(&label.value).unwrap(),
                    ]
                })
                .collect();
            let points: Vec<_> = series
                .points
                .iter()
                .map(|p| json!([p.time_ms, encoded(&p.value)]))
                .collect();
            json!([labels, points])
        })
        .collect();
    let notes: Vec<_> = answer.annotations.iter().map(|note| json!({
        "kind": format!("{:?}", note.kind), "severity": format!("{:?}", note.severity),
        "span": note.span.map(|s| [s.start, s.end]),
        "raw": std::str::from_utf8(note.raw_message).unwrap(),
        "message": std::str::from_utf8(note.message).unwrap(), "occurrences": note.occurrences,
    })).collect();
    assert_eq!(json!(rows), case["rows"], "{source}");
    assert_eq!(json!(notes), case["notes"], "{source}");
    assert_eq!(
        work.statistics.samples.total_queryable_samples,
        case["credits"].as_u64().unwrap(),
        "{source}"
    );
}
