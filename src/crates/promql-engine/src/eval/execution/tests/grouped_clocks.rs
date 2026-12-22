// SPDX-License-Identifier: GPL-3.0-or-later
//! Aggregations at several steps: results, reads, failures and when a query is complete.
use super::*;

fn grouped_subquery_provider(page: usize, groups: usize) -> FixtureProvider {
    let mut provider = ordered_binary_provider(page, groups);
    for (position, series) in provider.series.iter_mut().enumerate() {
        series.labels[0].1 = b"m_total".to_vec();
        series.labels.push((
            b"member".to_vec(),
            (position / groups).to_string().into_bytes(),
        ));
        series.source.count = 16;
    }
    provider
}

fn grouped_ratio_provider(page: usize, groups: usize) -> FixtureProvider {
    let mut provider = local_grouped_operand_provider(page, groups);
    for series in &mut provider.series {
        series.source.count = 16;
    }
    provider
}

fn grouped_histogram_provider(page: usize, groups: usize) -> FixtureProvider {
    fn point<const BUCKET: bool, const SCALE: u32>(
        index: usize,
    ) -> crate::testing::samples::Sample {
        let tick = index + 1;
        let value = if BUCKET {
            tick.min(8) * 70 + tick.saturating_sub(8) * 40
        } else {
            tick * 100
        };
        crate::testing::samples::Sample {
            time_ms: tick as i64 * 1000,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(value as f64 * f64::from(SCALE)),
        }
    }
    let mut provider = FixtureProvider::new(16, page, groups * 4);
    provider.filter_selectors = true;
    for (position, series) in provider.series.iter_mut().enumerate() {
        let bucket = position % 4 < 2;
        let member = position % 2;
        series.labels = vec![
            (b"__name__".to_vec(), b"duration_bucket".to_vec()),
            (
                b"id".to_vec(),
                format!("{:06}", groups - 1 - position / 4).into_bytes(),
            ),
            (
                b"le".to_vec(),
                if bucket {
                    b"1".as_slice()
                } else {
                    b"+Inf".as_slice()
                }
                .to_vec(),
            ),
            (b"member".to_vec(), member.to_string().into_bytes()),
        ];
        series.source.sample = match (bucket, member) {
            (true, 0) => point::<true, 1>,
            (true, _) => point::<true, 3>,
            (false, 0) => point::<false, 1>,
            (false, _) => point::<false, 3>,
        };
        series.source.counters = Default::default();
    }
    provider
}

fn grouped_map_test_expression(expression: String, wrapper: Option<&str>) -> String {
    let Some(wrapper) = wrapper else {
        return expression;
    };
    let child = expression
        .strip_prefix("max_over_time((")
        .unwrap()
        .strip_suffix(")[4s:1s])")
        .unwrap();
    let child = wrapper.replace("{child}", child);
    format!("max_over_time(({child})[4s:1s])")
}

#[test]
fn grouped_arithmetic_clocks_failures() {
    grouped_subquery_clocks_preserve_every_required_delivery_read_failure_case(
        "sum",
        false,
        Some("({child}) * 100"),
    );
    grouped_ratio_clocks_preserve_every_required_delivery_read_failure_case(
        "sum",
        false,
        Some("({child}) * 100"),
    );
}

#[test]
fn grouped_arithmetic_clocks_completion() {
    grouped_subquery_clocks_do_not_credit_truncated_endpoints_case(
        "sum",
        false,
        Some("({child}) * 100"),
    );
    grouped_ratio_clocks_keep_group_and_pair_completion_separate_case(
        "sum",
        false,
        Some("({child}) * 100"),
        true,
    );
}

#[test]
fn grouped_unary_float_clocks_failures() {
    for wrapper in ["-round({child},1)", "+(clamp_min(({child}),10))"] {
        grouped_subquery_clocks_preserve_every_required_delivery_read_failure_case(
            "sum",
            false,
            Some(wrapper),
        );
    }
}

#[test]
fn grouped_unary_float_clocks_completion() {
    for wrapper in ["-round({child},1)", "+(clamp_min(({child}),10))"] {
        grouped_subquery_clocks_do_not_credit_truncated_endpoints_case("sum", false, Some(wrapper));
    }
}

#[test]
fn delayed_group_clocks_completion() {
    for aggregate in ["sum", "avg"] {
        for (cancel, fault) in [(false, false), (true, false), (false, true)] {
            grouped_clocks_completion_case_with_delayed(
                aggregate, true, None, false, cancel, fault, true,
            );
        }
    }
}

#[test]
fn delayed_group_clocks_required_delivery_failures() {
    for aggregate in ["sum", "avg"] {
        grouped_subquery_clocks_preserve_every_required_delivery_read_failure_case_with_delayed(
            aggregate, true, None, true,
        );
    }
    for body in [
        "sum by(id)(m_total)",
        "avg without(member,__type__,__unit__)(m_total)",
    ] {
        grouped_subquery_clocks_preserve_every_required_delivery_read_failure_case_with_delayed(
            "sum",
            true,
            Some(body),
            true,
        );
    }
}

#[test]
fn grouped_selector_clocks_results() {
    grouped_selector_clocks_results_case(false);
}

#[test]
fn nested_grouped_clocks_unequal_members() {
    fn point(index: usize) -> crate::testing::samples::Sample {
        let mut sample = crate::testing::test_storage::counter(index);
        sample.value = crate::testing::samples::SampleValue::Float((index + 1) as f64);
        sample
    }
    for page in [1, 17, 1024] {
        for groups in [4, 16] {
            for leaf in ["m_total", "rate(m_total[3s])"] {
                let engine = Engine::default();
                let control = Control::default();
                let expression =
                    format!("max_over_time((sum by(id)(sum by(id,member)({leaf})))[8s:1s])");
                let query = engine
                    .compile(expression.as_bytes(), EngineOptions::default(), &control)
                    .unwrap();
                let mut provider = FixtureProvider::new(16, page, groups * 3);
                provider.filter_selectors = true;
                for (position, series) in provider.series.iter_mut().enumerate() {
                    series.source.sample = point;
                    series.labels = vec![
                        (b"__name__".to_vec(), b"m_total".to_vec()),
                        (b"id".to_vec(), format!("{:06}", position / 3).into_bytes()),
                        (
                            b"member".to_vec(),
                            if position % 3 == 0 { b"a" } else { b"b" }.to_vec(),
                        ),
                        (b"replica".to_vec(), (position % 3).to_string().into_bytes()),
                    ];
                }
                let report = query.collect_reported(
                    &provider,
                    QueryRequest::Instant { time_ms: 16000 },
                    &control,
                );
                let result = report.result.as_ref().unwrap();
                assert!(report.annotations.is_empty());
                assert_eq!(result.series.len(), groups);
                for (identity, row) in result.series.iter().enumerate() {
                    assert_eq!(row.labels.0.len(), 1);
                    assert_eq!(&*row.labels.0[0].name, b"id");
                    assert_eq!(&*row.labels.0[0].value, format!("{identity:06}").as_bytes());
                    assert_eq!(row.points.len(), 1);
                    assert_eq!(row.points[0].time_ms, 16000);
                    let expected: f64 = if leaf == "m_total" { 48.0 } else { 3.0 };
                    assert_eq!(float_bits(&row.points[0]), expected.to_bits());
                }
                provider.assert_closed();
                drop((report, query));
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn projected_grouped_clocks_results() {
    for page in [1, 17, 1024] {
        for count in [4, 16] {
            for (leaf, scale) in [("m_total", 16.0), ("rate(m_total[3s])", 1.0)] {
                for call in [
                    "label_join({group},\"service\",\"\",\"id\")",
                    "label_replace({group},\"service\",\"$1\",\"id\",\"(.*)\")",
                ] {
                    let engine = Engine::default();
                    let control = Control::default();
                    let body = call.replace("{group}", &format!("sum by(id)({leaf})"));
                    let expression = format!("max_over_time(({body})[8s:1s])");
                    let query = engine
                        .compile(expression.as_bytes(), EngineOptions::default(), &control)
                        .unwrap();
                    let provider = grouped_subquery_provider(page, count);
                    let report = query.collect_reported(
                        &provider,
                        QueryRequest::Instant { time_ms: 16000 },
                        &control,
                    );
                    let result = report.result.as_ref().unwrap();
                    assert!(report.annotations.is_empty());
                    assert_eq!(result.series.len(), count);
                    let mut rows = result.series.iter().collect::<Vec<_>>();
                    rows.sort_by(|a, b| a.labels.0[0].value.cmp(&b.labels.0[0].value));
                    for (identity, row) in rows.into_iter().enumerate() {
                        let id = format!("{identity:06}");
                        assert_eq!(
                            row.labels
                                .0
                                .iter()
                                .map(|v| (&*v.name, &*v.value))
                                .collect::<Vec<_>>(),
                            vec![
                                (b"id".as_slice(), id.as_bytes()),
                                (b"service".as_slice(), id.as_bytes())
                            ]
                        );
                        assert_eq!(row.points.len(), 1);
                        assert_eq!(row.points[0].time_ms, 16000);
                        let expected: f64 = scale
                            * if identity.is_multiple_of(2) {
                                6.0
                            } else {
                                12.0
                            };
                        assert_eq!(float_bits(&row.points[0]), expected.to_bits());
                    }
                    provider.assert_closed();
                    drop((report, query));
                    engine.accounting.snapshot().assert_memory_released();
                }
            }
        }
    }
}

#[test]
fn nested_grouped_clocks_results() {
    grouped_selector_clocks_results_case(true);
}

fn grouped_selector_clocks_results_case(nested: bool) {
    for aggregate in [
        "sum", "avg", "count", "group", "min", "max", "stdvar", "stddev",
    ] {
        for page in [1, 17, 1024] {
            for count in [4, 16] {
                let engine = Engine::default();
                let control = Control::default();
                let child = if nested {
                    "max by(id,member)(m_total)"
                } else {
                    "m_total"
                };
                let expression = format!("max_over_time(({aggregate} by(id)({child}))[8s:1s])");
                let query = engine
                    .compile(expression.as_bytes(), EngineOptions::default(), &control)
                    .unwrap();
                let provider = grouped_subquery_provider(page, count);
                let report = query.collect_reported(
                    &provider,
                    QueryRequest::Instant { time_ms: 16000 },
                    &control,
                );
                let result = report.result.as_ref().unwrap();
                assert!(report.annotations.is_empty());
                assert_eq!(result.series.len(), count);
                let mut rows = result.series.iter().collect::<Vec<_>>();
                rows.sort_by(|a, b| a.labels.0[0].value.cmp(&b.labels.0[0].value));
                for (identity, row) in rows.into_iter().enumerate() {
                    assert_eq!(row.labels.0.len(), 1);
                    assert_eq!(&*row.labels.0[0].name, b"id");
                    assert_eq!(&*row.labels.0[0].value, format!("{identity:06}").as_bytes());
                    let even = identity.is_multiple_of(2);
                    let value: f64 = match aggregate {
                        "sum" => {
                            if even {
                                96.0
                            } else {
                                192.0
                            }
                        }
                        "avg" => {
                            if even {
                                48.0
                            } else {
                                96.0
                            }
                        }
                        "count" => 2.0,
                        "group" => 1.0,
                        "min" => {
                            if even {
                                32.0
                            } else {
                                64.0
                            }
                        }
                        "max" => {
                            if even {
                                64.0
                            } else {
                                128.0
                            }
                        }
                        "stdvar" => {
                            if even {
                                256.0
                            } else {
                                1024.0
                            }
                        }
                        "stddev" => {
                            if even {
                                16.0
                            } else {
                                32.0
                            }
                        }
                        _ => unreachable!(),
                    };
                    assert_eq!(row.points.len(), 1);
                    assert_eq!(row.points[0].time_ms, 16000);
                    assert_eq!(float_bits(&row.points[0]), value.to_bits());
                }
                assert_eq!(report.observations.output_samples, count as u64);
                assert_eq!(
                    report
                        .observations
                        .statistics
                        .samples
                        .total_queryable_samples,
                    (8 * count) as u64
                );
                if count == 16 && page == 17 {
                    assert!(report.observations.samples_fetched < 100_000);
                }
                assert!(
                    provider.series.iter().all(|series| series
                        .source
                        .counters
                        .peak
                        .load(Ordering::Relaxed)
                        == 1)
                );
                provider.assert_closed();
                drop((report, query));
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn grouped_selector_clocks_failures() {
    for body in ["sum by(id)(m_total)", "avg without(member)(m_total)"] {
        grouped_subquery_clocks_preserve_every_required_delivery_read_failure_case(
            "sum",
            false,
            Some(body),
        );
    }
}

#[test]
fn grouped_selector_clocks_completion() {
    for body in ["sum by(id)(m_total)", "avg without(member)(m_total)"] {
        grouped_subquery_clocks_do_not_credit_truncated_endpoints_case("sum", false, Some(body));
    }
}

#[test]
fn value_mapped_grouped_clocks_failures() {
    for wrapper in ["round({child},1)", "-({child})"] {
        grouped_subquery_clocks_preserve_every_required_delivery_read_failure_case(
            "sum",
            false,
            Some(wrapper),
        );
        grouped_ratio_clocks_preserve_every_required_delivery_read_failure_case(
            "sum",
            false,
            Some(wrapper),
        );
    }
}

#[test]
fn value_mapped_grouped_clocks_completion() {
    for wrapper in ["round({child},1)", "+({child})", "-({child})"] {
        grouped_subquery_clocks_do_not_credit_truncated_endpoints_case("sum", false, Some(wrapper));
    }
    for (wrapper, pair_finishes) in [
        ("round({child},1)", false),
        ("round(({child}),1)", false),
        ("+({child})", true),
        ("-({child})", true),
    ] {
        grouped_ratio_clocks_keep_group_and_pair_completion_separate_case(
            "sum",
            false,
            Some(wrapper),
            pair_finishes,
        );
    }
}

#[test]
fn value_mapped_grouped_clocks_filtering() {
    for page in [1, 17, 1024] {
        for ratio in [false, true] {
            for (template, empty) in [
                ("clamp({child},10,2)", true),
                ("clamp({child},NaN,100)", false),
                ("-clamp({child},10,2)", true),
                ("+(clamp(({child}),NaN,100))", false),
            ] {
                let engine = Engine::default();
                let control = Control::default();
                let group = "sum by(id)(rate(m_total[3s]))";
                let child = if ratio {
                    format!("{group}/sum by(id)(rate(n_total[3s]))")
                } else {
                    group.to_owned()
                };
                let body = template.replace("{child}", &child);
                let expression = format!("last_over_time(({body})[8s:1s])");
                let query = engine
                    .compile(expression.as_bytes(), EngineOptions::default(), &control)
                    .unwrap();
                let provider = if ratio {
                    grouped_ratio_provider(page, 4)
                } else {
                    grouped_subquery_provider(page, 4)
                };
                let report = query.collect_reported(
                    &provider,
                    QueryRequest::Instant { time_ms: 16000 },
                    &control,
                );
                let result = report.result.as_ref().unwrap();
                assert!(report.annotations.is_empty());
                assert_eq!(result.series.len(), if empty { 0 } else { 4 });
                for row in &result.series {
                    assert_eq!(row.points.len(), 1);
                    assert_eq!(row.points[0].time_ms, 16000);
                    assert!(f64::from_bits(float_bits(&row.points[0])).is_nan());
                }
                provider.assert_closed();
                drop(report);
                // An empty result does not bypass errors while preparing the vector argument.
                if empty {
                    let mut provider = if ratio {
                        grouped_ratio_provider(page, 4)
                    } else {
                        grouped_subquery_provider(page, 4)
                    };
                    provider.series[0].source.fail_acquisition = Some(1);
                    let report = query.collect_reported(
                        &provider,
                        QueryRequest::Instant { time_ms: 16000 },
                        &control,
                    );
                    assert!(
                        matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes)))) if &**bytes == b"injected page failure")
                    );
                    report.assert_retained_callback_error_memory();
                    provider.assert_closed();
                }
                drop(query);
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn value_mapped_grouped_clocks_results() {
    // Pinned Go final-value results for direct 6/12 and quadratic-ratio 45/180.
    let cases: &[(&str, [u64; 4])] = &[
        (
            "abs({child})",
            [
                0x4018000000000000,
                0x4028000000000000,
                0x4046800000000000,
                0x4066800000000000,
            ],
        ),
        (
            "round({child})",
            [
                0x4018000000000000,
                0x4028000000000000,
                0x4046800000000000,
                0x4066800000000000,
            ],
        ),
        (
            "round({child},100)",
            [
                0x0000000000000000,
                0x0000000000000000,
                0x0000000000000000,
                0x4069000000000000,
            ],
        ),
        (
            "round(({child}),100)",
            [
                0x0000000000000000,
                0x0000000000000000,
                0x0000000000000000,
                0x4069000000000000,
            ],
        ),
        (
            "clamp_min({child},10)",
            [
                0x4024000000000000,
                0x4028000000000000,
                0x4046800000000000,
                0x4066800000000000,
            ],
        ),
        (
            "clamp_max({child},100)",
            [
                0x4018000000000000,
                0x4028000000000000,
                0x4046800000000000,
                0x4059000000000000,
            ],
        ),
        (
            "clamp({child},2,100)",
            [
                0x4018000000000000,
                0x4028000000000000,
                0x4046800000000000,
                0x4059000000000000,
            ],
        ),
        (
            "year({child})",
            [
                0x409ec80000000000,
                0x409ec80000000000,
                0x409ec80000000000,
                0x409ec80000000000,
            ],
        ),
        (
            "sgn({child})",
            [
                0x3ff0000000000000,
                0x3ff0000000000000,
                0x3ff0000000000000,
                0x3ff0000000000000,
            ],
        ),
        (
            "+({child})",
            [
                0x4018000000000000,
                0x4028000000000000,
                0x4046800000000000,
                0x4066800000000000,
            ],
        ),
        (
            "-({child})",
            [
                0xc018000000000000,
                0xc028000000000000,
                0xc046800000000000,
                0xc066800000000000,
            ],
        ),
    ];
    for page in [1, 17, 1024] {
        for count in [4, 16] {
            for ratio in [false, true] {
                for &(template, expected) in cases {
                    let engine = Engine::default();
                    let control = Control::default();
                    let group = "sum by(id)(rate(m_total[3s]))";
                    let child = if ratio {
                        format!("{group}/sum by(id)(rate(n_total[3s]))")
                    } else {
                        group.to_owned()
                    };
                    let body = template.replace("{child}", &child);
                    let expression = format!("last_over_time(({body})[8s:1s])");
                    let query = engine
                        .compile(expression.as_bytes(), EngineOptions::default(), &control)
                        .unwrap();
                    let provider = if ratio {
                        grouped_ratio_provider(page, count)
                    } else {
                        grouped_subquery_provider(page, count)
                    };
                    let report = query.collect_reported(
                        &provider,
                        QueryRequest::Instant { time_ms: 16000 },
                        &control,
                    );
                    let result = report.result.as_ref().unwrap();
                    assert!(report.annotations.is_empty());
                    assert_eq!(result.series.len(), count);
                    let mut rows = result.series.iter().collect::<Vec<_>>();
                    rows.sort_by(|a, b| a.labels.0[0].value.cmp(&b.labels.0[0].value));
                    for (identity, row) in rows.into_iter().enumerate() {
                        let id = format!("{identity:06}");
                        assert_eq!(
                            row.labels
                                .0
                                .iter()
                                .map(|label| (&*label.name, &*label.value))
                                .collect::<Vec<_>>(),
                            [(b"id".as_slice(), id.as_bytes())]
                        );
                        assert_eq!(row.points.len(), 1);
                        assert_eq!(row.points[0].time_ms, 16000);
                        assert_eq!(
                            float_bits(&row.points[0]),
                            expected[usize::from(ratio) * 2 + identity % 2],
                            "{expression}"
                        );
                    }
                    assert_eq!(
                        report
                            .observations
                            .statistics
                            .samples
                            .total_queryable_samples,
                        (count * 8) as u64
                    );
                    assert_eq!(report.observations.output_samples, count as u64);
                    assert_eq!(
                        report.observations.memory[MemoryKind::Workspace as usize].current,
                        0
                    );
                    assert!(
                        provider.series.iter().all(|series| series
                            .source
                            .counters
                            .peak
                            .load(Ordering::Relaxed)
                            == 1)
                    );
                    if !ratio && count == 16 && page == 17 {
                        assert!(
                            report.observations.samples_fetched < 100_000,
                            "{expression}: {}",
                            report.observations.samples_fetched
                        );
                    }
                    provider.assert_closed();
                    drop((report, query));
                    engine.accounting.snapshot().assert_memory_released();
                }
            }
        }
    }
}

#[test]
fn grouped_arithmetic_clocks_results() {
    // Pinned Go final-value results for direct 6/12 and quadratic-ratio 45/180.
    let cases: &[(&str, bool, [u64; 4])] = &[
        (
            "+",
            true,
            [
                0x4020000000000000,
                0x402c000000000000,
                0x4047800000000000,
                0x4066c00000000000,
            ],
        ),
        (
            "+",
            false,
            [
                0x4020000000000000,
                0x402c000000000000,
                0x4047800000000000,
                0x4066c00000000000,
            ],
        ),
        (
            "-",
            true,
            [
                0xc010000000000000,
                0xc024000000000000,
                0xc045800000000000,
                0xc066400000000000,
            ],
        ),
        (
            "-",
            false,
            [
                0x4010000000000000,
                0x4024000000000000,
                0x4045800000000000,
                0x4066400000000000,
            ],
        ),
        (
            "*",
            true,
            [
                0x4028000000000000,
                0x4038000000000000,
                0x4056800000000000,
                0x4076800000000000,
            ],
        ),
        (
            "*",
            false,
            [
                0x4028000000000000,
                0x4038000000000000,
                0x4056800000000000,
                0x4076800000000000,
            ],
        ),
        (
            "/",
            true,
            [
                0x3fd5555555555555,
                0x3fc5555555555555,
                0x3fa6c16c16c16c17,
                0x3f86c16c16c16c17,
            ],
        ),
        (
            "/",
            false,
            [
                0x4008000000000000,
                0x4018000000000000,
                0x4036800000000000,
                0x4056800000000000,
            ],
        ),
        (
            "%",
            true,
            [
                0x4000000000000000,
                0x4000000000000000,
                0x4000000000000000,
                0x4000000000000000,
            ],
        ),
        (
            "%",
            false,
            [
                0x0000000000000000,
                0x0000000000000000,
                0x3ff0000000000000,
                0x0000000000000000,
            ],
        ),
        (
            "^",
            true,
            [
                0x4050000000000000,
                0x40b0000000000000,
                0x42c0000000000000,
                0x4b30000000000000,
            ],
        ),
        (
            "^",
            false,
            [
                0x4042000000000000,
                0x4062000000000000,
                0x409fa40000000000,
                0x40dfa40000000000,
            ],
        ),
        (
            "atan2",
            true,
            [
                0x3fd4978fa3269ee1,
                0x3fc52397843c9add,
                0x3fa6bd9751dc4e01,
                0x3f86c12eb904e9c8,
            ],
        ),
        (
            "atan2",
            false,
            [
                0x3ff3fc176b7a8560,
                0x3ff67d8863bc99bc,
                0x3ff86c0e99b54aa8,
                0x3ff8f478f6d22344,
            ],
        ),
    ];
    for page in [1, 17, 1024] {
        for count in [4, 16] {
            for ratio in [false, true] {
                for &(operator, scalar_left, expected) in cases {
                    let engine = Engine::default();
                    let control = Control::default();
                    let group = "sum by(id)(rate(m_total[3s]))";
                    let child = if ratio {
                        format!("{group}/sum by(id)(rate(n_total[3s]))")
                    } else {
                        group.to_owned()
                    };
                    let body = if scalar_left {
                        format!("2 {operator} ({child})")
                    } else {
                        format!("({child}) {operator} 2")
                    };
                    let expression = format!("last_over_time(({body})[8s:1s])");
                    let query = engine
                        .compile(expression.as_bytes(), EngineOptions::default(), &control)
                        .unwrap();
                    let provider = if ratio {
                        grouped_ratio_provider(page, count)
                    } else {
                        grouped_subquery_provider(page, count)
                    };
                    let report = query.collect_reported(
                        &provider,
                        QueryRequest::Instant { time_ms: 16000 },
                        &control,
                    );
                    let result = report.result.as_ref().unwrap();
                    assert!(report.annotations.is_empty());
                    assert_eq!(result.series.len(), count);
                    let mut rows = result.series.iter().collect::<Vec<_>>();
                    rows.sort_by(|a, b| a.labels.0[0].value.cmp(&b.labels.0[0].value));
                    for (identity, row) in rows.into_iter().enumerate() {
                        let id = format!("{identity:06}");
                        assert_eq!(
                            row.labels
                                .0
                                .iter()
                                .map(|label| (&*label.name, &*label.value))
                                .collect::<Vec<_>>(),
                            [(b"id".as_slice(), id.as_bytes())]
                        );
                        assert_eq!(row.points.len(), 1);
                        assert_eq!(row.points[0].time_ms, 16000);
                        assert_eq!(
                            float_bits(&row.points[0]),
                            expected[usize::from(ratio) * 2 + identity % 2],
                            "{expression}"
                        );
                    }
                    assert_eq!(
                        report
                            .observations
                            .statistics
                            .samples
                            .total_queryable_samples,
                        (count * 8) as u64
                    );
                    assert_eq!(report.observations.output_samples, count as u64);
                    assert_eq!(
                        report.observations.memory[MemoryKind::Workspace as usize].current,
                        0
                    );
                    assert!(
                        provider.series.iter().all(|series| series
                            .source
                            .counters
                            .peak
                            .load(Ordering::Relaxed)
                            == 1)
                    );
                    if count == 16 && page == 17 {
                        assert!(
                            report.observations.samples_fetched
                                < if ratio { 200_000 } else { 100_000 },
                            "{expression}: {}",
                            report.observations.samples_fetched
                        );
                    }
                    provider.assert_closed();
                    drop((report, query));
                    engine.accounting.snapshot().assert_memory_released();
                }
            }
        }
    }
}

#[test]
fn grouped_arithmetic_clocks_nonfinite_samples_remain_present() {
    for page in [1, 17, 1024] {
        for ratio in [false, true] {
            for (operator, scalar_left, expected) in [
                ("/", false, f64::INFINITY),
                ("%", false, f64::NAN),
                ("*", false, 0.0),
                ("/", true, 0.0),
            ] {
                let engine = Engine::default();
                let control = Control::default();
                let group = "sum by(id)(rate(m_total[3s]))";
                let child = if ratio {
                    format!("{group}/sum by(id)(rate(n_total[3s]))")
                } else {
                    group.to_owned()
                };
                let body = if scalar_left {
                    format!("0 {operator} ({child})")
                } else {
                    format!("({child}) {operator} 0")
                };
                let expression = format!("last_over_time(({body})[8s:1s])");
                let query = engine
                    .compile(expression.as_bytes(), EngineOptions::default(), &control)
                    .unwrap();
                let provider = if ratio {
                    grouped_ratio_provider(page, 4)
                } else {
                    grouped_subquery_provider(page, 4)
                };
                let report = query.collect_reported(
                    &provider,
                    QueryRequest::Instant { time_ms: 16000 },
                    &control,
                );
                let result = report.result.as_ref().unwrap();
                assert!(report.annotations.is_empty());
                assert_eq!(result.series.len(), 4);
                for row in &result.series {
                    assert_eq!(row.points.len(), 1);
                    assert_eq!(row.points[0].time_ms, 16000);
                    let value = f64::from_bits(float_bits(&row.points[0]));
                    if expected.is_nan() {
                        assert!(value.is_nan());
                    } else {
                        assert_eq!(value.to_bits(), expected.to_bits());
                    }
                }
                assert_eq!(
                    report
                        .observations
                        .statistics
                        .samples
                        .total_queryable_samples,
                    32
                );
                assert_eq!(report.observations.output_samples, 4);
                provider.assert_closed();
                drop((report, query));
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn grouped_comparison_clocks_failures() {
    grouped_subquery_clocks_preserve_every_required_delivery_read_failure_case(
        "sum",
        false,
        Some("({child}) > bool 0"),
    );
    grouped_ratio_clocks_preserve_every_required_delivery_read_failure_case(
        "sum",
        false,
        Some("({child}) > bool 0"),
    );
}

#[test]
fn grouped_comparison_clocks_completion() {
    grouped_subquery_clocks_do_not_credit_truncated_endpoints_case(
        "sum",
        false,
        Some("({child}) > bool 0"),
    );
    grouped_ratio_clocks_keep_group_and_pair_completion_separate_case(
        "sum",
        false,
        Some("({child}) > bool 0"),
        true,
    );
}

#[test]
fn grouped_comparison_clocks_results() {
    for page in [1, 17, 1024] {
        for count in [4, 16] {
            for ratio in [false, true] {
                for boolean in [false, true] {
                    for scalar_left in [false, true] {
                        let engine = Engine::default();
                        let control = Control::default();
                        let group = "sum by(id)(rate(m_total[3s]))";
                        let child = if ratio {
                            format!("{group}/sum by(id)(rate(n_total[3s]))")
                        } else {
                            group.to_string()
                        };
                        let threshold = if ratio { 100 } else { 9 };
                        let modifier = if boolean { " bool" } else { "" };
                        let comparison = if scalar_left {
                            format!("{threshold} <{modifier} ({child})")
                        } else {
                            format!("({child}) >{modifier} {threshold}")
                        };
                        let function = if boolean {
                            "sum_over_time"
                        } else {
                            "count_over_time"
                        };
                        let expression = format!("{function}(({comparison})[8s:1s])");
                        let query = engine
                            .compile(expression.as_bytes(), EngineOptions::default(), &control)
                            .unwrap();
                        let provider = if ratio {
                            grouped_ratio_provider(page, count)
                        } else {
                            grouped_subquery_provider(page, count)
                        };
                        let report = query.collect_reported(
                            &provider,
                            QueryRequest::Instant { time_ms: 16000 },
                            &control,
                        );
                        let result = report.result.as_ref().unwrap();
                        assert!(report.annotations.is_empty());
                        assert_eq!(result.series.len(), if boolean { count } else { count / 2 });
                        let mut rows = result.series.iter().collect::<Vec<_>>();
                        rows.sort_by(|a, b| a.labels.0[0].value.cmp(&b.labels.0[0].value));
                        for (position, row) in rows.into_iter().enumerate() {
                            let identity = if boolean { position } else { 2 * position + 1 };
                            let id = format!("{identity:06}");
                            assert_eq!(
                                row.labels
                                    .0
                                    .iter()
                                    .map(|label| (&*label.name, &*label.value))
                                    .collect::<Vec<_>>(),
                                [(b"id".as_slice(), id.as_bytes())]
                            );
                            assert_eq!(row.points.len(), 1);
                            assert_eq!(row.points[0].time_ms, 16000);
                            let value: f64 = if identity.is_multiple_of(2) {
                                0.0
                            } else if ratio {
                                7.0
                            } else {
                                8.0
                            };
                            assert_eq!(float_bits(&row.points[0]), value.to_bits(), "{expression}");
                        }
                        let expected_samples = if boolean {
                            count * 8
                        } else {
                            count / 2 * if ratio { 7 } else { 8 }
                        };
                        assert_eq!(
                            report
                                .observations
                                .statistics
                                .samples
                                .total_queryable_samples,
                            expected_samples as u64
                        );
                        assert_eq!(
                            report.observations.output_samples,
                            result.series.len() as u64
                        );
                        assert_eq!(
                            report.observations.memory[MemoryKind::Workspace as usize].current,
                            0
                        );
                        assert!(
                            provider.series.iter().all(|series| series
                                .source
                                .counters
                                .peak
                                .load(Ordering::Relaxed)
                                == 1)
                        );
                        if boolean && count == 16 && page == 17 {
                            assert!(
                                report.observations.samples_fetched
                                    < if ratio { 200_000 } else { 100_000 },
                                "{expression}: {}",
                                report.observations.samples_fetched
                            );
                        }
                        provider.assert_closed();
                        drop((report, query));
                        engine.accounting.snapshot().assert_memory_released();
                    }
                }
            }
        }
    }
}

fn grouped_clock_rates(full_matrix: bool) -> &'static [(&'static str, f64)] {
    if full_matrix {
        &[("rate", 1.0), ("increase", 3.0), ("delta", 3.0)]
    } else {
        &[("rate", 1.0)]
    }
}

fn grouped_clock_pages(full_matrix: bool) -> &'static [usize] {
    if full_matrix { &[1, 17, 1024] } else { &[17] }
}

#[test]
fn ordinary_grouped_clocks_results() {
    for aggregate in ["count", "min", "max", "group", "stdvar", "stddev"] {
        grouped_histogram_discovery_preserves_changing_results_and_paged_reads_case(
            aggregate, false,
        );
        grouped_ratio_clocks_preserve_results_statistics_and_paged_reads_case(aggregate, false);
        grouped_subquery_clocks_preserve_results_statistics_and_paged_reads_case(aggregate, false);
    }
}

#[test]
fn ordinary_grouped_clocks_failures() {
    for aggregate in ["count", "min", "max", "group", "stdvar", "stddev"] {
        grouped_histogram_discovery_preserves_every_required_delivery_read_failure_case(
            aggregate, false,
        );
        grouped_ratio_clocks_preserve_every_required_delivery_read_failure_case(
            aggregate, false, None,
        );
        grouped_subquery_clocks_preserve_every_required_delivery_read_failure_case(
            aggregate, false, None,
        );
    }
}

#[test]
fn ordinary_grouped_clocks_completion() {
    for aggregate in ["count", "min", "max", "group", "stdvar", "stddev"] {
        grouped_histogram_discovery_keeps_cold_completion_fresh_reads_and_clearing_case(
            aggregate, false,
        );
        grouped_ratio_clocks_keep_group_and_pair_completion_separate_case(
            aggregate, false, None, true,
        );
        grouped_subquery_clocks_do_not_credit_truncated_endpoints_case(aggregate, false, None);
    }
}

#[test]
fn grouped_histogram_discovery_preserves_changing_results_and_paged_reads() {
    for aggregate in ["sum", "avg"] {
        grouped_histogram_discovery_preserves_changing_results_and_paged_reads_case(
            aggregate, true,
        );
    }
}

fn grouped_histogram_discovery_preserves_changing_results_and_paged_reads_case(
    aggregate: &str,
    full_matrix: bool,
) {
    for &(rate_function, _) in grouped_clock_rates(full_matrix) {
        for &page in grouped_clock_pages(full_matrix) {
            for &delayed in if full_matrix {
                &[false, true][..]
            } else {
                &[false][..]
            } {
                for (function, expected) in [
                    ("min", 10.0 / 11.0),
                    ("max", 1.0),
                    ("avg", (10.0 / 11.0 + 7.0) / 8.0),
                ]
                .into_iter()
                .skip(if full_matrix { 0 } else { 1 })
                .take(if full_matrix { 3 } else { 1 })
                {
                    let engine = Engine::default();
                    let control = Control::default();
                    let query = engine.compile(
                        format!("{function}_over_time((histogram_quantile(.5,{aggregate} by(id,le)({rate_function}(duration_bucket[3s]))))[8s:1s])").as_bytes(),
                        options(delayed), &control,
                    ).unwrap();
                    let provider = grouped_histogram_provider(page, 2);
                    let report = query.collect_reported(
                        &provider,
                        QueryRequest::Instant { time_ms: 16000 },
                        &control,
                    );
                    let result = report.result.as_ref().unwrap();
                    assert!(report.annotations.is_empty());
                    assert_eq!(result.series.len(), 2);
                    let mut rows = result.series.iter().collect::<Vec<_>>();
                    rows.sort_by(|a, b| a.labels.0[0].value.cmp(&b.labels.0[0].value));
                    for (identity, row) in rows.into_iter().enumerate() {
                        assert_eq!(row.labels.0.len(), 1);
                        assert_eq!(&*row.labels.0[0].name, b"id");
                        assert_eq!(&*row.labels.0[0].value, format!("{identity:06}").as_bytes());
                        assert_eq!(row.points.len(), 1);
                        assert_eq!(row.points[0].time_ms, 16000);
                        let value = f64::from_bits(float_bits(&row.points[0]));
                        let expected = match aggregate {
                            "count" | "group" => 0.5,
                            "stdvar" => 1.0,
                            _ => expected,
                        };
                        assert!(
                            (value - expected).abs() < 1e-14,
                            "{function}/{rate_function}: {value} != {expected}"
                        );
                    }
                    assert_eq!(report.observations.output_samples, 2);
                    assert_eq!(
                        report
                            .observations
                            .statistics
                            .samples
                            .total_queryable_samples,
                        16
                    );
                    assert_eq!(
                        report.observations.memory[MemoryKind::Workspace as usize].current,
                        0
                    );
                    assert!(
                        provider.series.iter().all(|row| row
                            .source
                            .counters
                            .peak
                            .load(Ordering::Relaxed)
                            == 1)
                    );
                    provider.assert_closed();
                    drop((report, query));
                    engine.accounting.snapshot().assert_memory_released();
                }
            }
        }
    }
}

#[test]
fn grouped_histogram_discovery_preserves_every_required_delivery_read_failure() {
    for aggregate in ["sum", "avg"] {
        grouped_histogram_discovery_preserves_every_required_delivery_read_failure_case(
            aggregate, true,
        );
    }
}

fn grouped_histogram_discovery_preserves_every_required_delivery_read_failure_case(
    aggregate: &str,
    full_matrix: bool,
) {
    for &(rate_function, _) in grouped_clock_rates(full_matrix) {
        let request = QueryRequest::Instant { time_ms: 8000 };
        for &page in grouped_clock_pages(full_matrix) {
            let engine = Engine::default();
            let control = Control::default();
            let query = engine.compile(
                format!("max_over_time((histogram_quantile(.5,{aggregate} by(id,le)({rate_function}(duration_bucket[3s]))))[4s:1s])").as_bytes(),
                EngineOptions::default(), &control,
            ).unwrap();
            let provider = grouped_histogram_provider(page, 2);
            let mut sink = RecordingSink::default();
            let report = query.execute_reported(&provider, request, &control, &mut sink);
            assert!(report.result.is_ok());
            assert!(sink.begun && sink.committed && !sink.aborted);
            let last = provider
                .series
                .iter()
                .map(|row| row.source.counters.opened.load(Ordering::Relaxed))
                .collect::<Vec<_>>();
            provider.assert_closed();
            drop(report);
            assert!(!last.contains(&0), "a series that no step reads: {last:?}");
            for (position, &last) in last.iter().enumerate() {
                for acquisition in 1..=last {
                    let mut provider = grouped_histogram_provider(page, 2);
                    provider.series[position].source.fail_acquisition = Some(acquisition);
                    let mut sink = RecordingSink::default();
                    let report = query.execute_reported(&provider, request, &control, &mut sink);
                    assert!(
                        matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes)))) if &**bytes == b"injected page failure")
                    );
                    assert!(sink.begun && sink.aborted && !sink.committed);
                    assert_eq!(
                        provider.series[position]
                            .source
                            .counters
                            .opened
                            .load(Ordering::Relaxed),
                        acquisition
                    );
                    report.assert_retained_callback_error_memory();
                    provider.assert_closed();
                }
            }
            drop(query);
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn grouped_histogram_discovery_keeps_cold_completion_fresh_reads_and_clearing() {
    for aggregate in ["sum", "avg"] {
        grouped_histogram_discovery_keeps_cold_completion_fresh_reads_and_clearing_case(
            aggregate, true,
        );
    }
}

fn grouped_histogram_discovery_keeps_cold_completion_fresh_reads_and_clearing_case(
    aggregate: &str,
    full_matrix: bool,
) {
    let expected = match aggregate {
        "count" | "group" => 0.5,
        "stdvar" => 1.0,
        _ => 5.0 / 7.0,
    };
    for &page in grouped_clock_pages(full_matrix) {
        let engine = Engine::default();
        let control = Control::default();
        let expression = format!(
            "max_over_time((histogram_quantile(.5,{aggregate} by(id,le)(rate(duration_bucket[3s]))))[4s:1s])"
        );
        let compiled = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let provider = grouped_histogram_provider(page, 2);
        let (answer, _) = compiled
            .collect(&provider, QueryRequest::Instant { time_ms: 8000 }, &control)
            .unwrap();
        assert_eq!(answer.series.len(), 2);
        for series in &answer.series {
            assert_eq!(series.points.len(), 1);
            let OwnedValue::Float(value) = series.points[0].value else {
                panic!("expected quantile")
            };
            assert!((value - expected).abs() < 1e-14);
        }
        drop((answer, compiled));
        provider.assert_closed();
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn grouped_ratio_clocks_preserve_results_statistics_and_paged_reads() {
    for aggregate in ["sum", "avg"] {
        grouped_ratio_clocks_preserve_results_statistics_and_paged_reads_case(aggregate, true);
    }
}

fn grouped_ratio_clocks_preserve_results_statistics_and_paged_reads_case(
    aggregate: &str,
    full_matrix: bool,
) {
    for &(rate_function, _) in grouped_clock_rates(full_matrix) {
        for &page in grouped_clock_pages(full_matrix) {
            for &count in if full_matrix { &[4, 16][..] } else { &[2][..] } {
                for &delayed in if full_matrix {
                    &[false, true][..]
                } else {
                    &[false][..]
                } {
                    for (function, factor) in [
                        ("max_over_time", 1.0),
                        ("min_over_time", 8.0 / 15.0),
                        ("avg_over_time", 11.5 / 15.0),
                        ("sum_over_time", 92.0 / 15.0),
                    ]
                    .into_iter()
                    .take(if full_matrix { 4 } else { 1 })
                    {
                        let engine = Engine::default();
                        let control = Control::default();
                        let expression = format!(
                            "{function}(({aggregate} by(id)({rate_function}(m_total[3s])) / {aggregate} by(id)({rate_function}(n_total[3s])))[8s:1s])"
                        );
                        let query = engine
                            .compile(expression.as_bytes(), options(delayed), &control)
                            .unwrap();
                        let provider = grouped_ratio_provider(page, count);
                        let report = query.collect_reported(
                            &provider,
                            QueryRequest::Instant { time_ms: 16000 },
                            &control,
                        );
                        let result = report.result.as_ref().unwrap();
                        assert!(report.annotations.is_empty());
                        assert_eq!(result.series.len(), count);
                        // Instant group order follows discovery; compare every label/value pair.
                        let mut rows = result.series.iter().collect::<Vec<_>>();
                        rows.sort_by(|a, b| a.labels.0[0].value.cmp(&b.labels.0[0].value));
                        for (identity, row) in rows.into_iter().enumerate() {
                            let id = format!("{identity:06}");
                            assert_eq!(
                                row.labels
                                    .0
                                    .iter()
                                    .map(|label| (&*label.name, &*label.value))
                                    .collect::<Vec<_>>(),
                                [(b"id".as_slice(), id.as_bytes())]
                            );
                            assert_eq!(row.points.len(), 1);
                            assert_eq!(row.points[0].time_ms, 16000);
                            let even = identity.is_multiple_of(2);
                            let value: f64 = match aggregate {
                                "sum" | "avg" => {
                                    if even {
                                        45.0
                                    } else {
                                        180.0
                                    }
                                }
                                "count" | "group" => 1.0,
                                "min" => {
                                    if even {
                                        60.0
                                    } else {
                                        240.0
                                    }
                                }
                                "max" => {
                                    if even {
                                        40.0
                                    } else {
                                        160.0
                                    }
                                }
                                "stdvar" => {
                                    if even {
                                        900.0
                                    } else {
                                        14400.0
                                    }
                                }
                                "stddev" => {
                                    if even {
                                        30.0
                                    } else {
                                        120.0
                                    }
                                }
                                _ => unreachable!(),
                            };
                            assert_eq!(float_bits(&row.points[0]), (value * factor).to_bits());
                        }
                        assert_eq!(report.observations.output_samples, count as u64);
                        assert_eq!(
                            report
                                .observations
                                .statistics
                                .samples
                                .total_queryable_samples,
                            (8 * count) as u64
                        );
                        assert_eq!(
                            report.observations.memory[MemoryKind::Workspace as usize].current,
                            0
                        );
                        assert!(
                            provider.series.iter().all(|row| {
                                row.source.counters.peak.load(Ordering::Relaxed) == 1
                            })
                        );
                        if !delayed && count == 16 && page == 17 && function == "max_over_time" {
                            assert!(report.observations.samples_fetched < 200_000);
                        }
                        provider.assert_closed();
                        drop((report, query));
                        engine.accounting.snapshot().assert_memory_released();
                    }
                }
            }
        }
    }
}

#[test]
fn delayed_ratio_clocks_required_delivery_failures() {
    for aggregate in ["sum", "avg"] {
        grouped_ratio_clocks_preserve_every_required_delivery_read_failure_case_with_delayed(
            aggregate, true, None, true,
        );
    }
}

#[test]
fn delayed_ratio_clocks_completion() {
    for aggregate in ["sum", "avg"] {
        for cancel in [false, true] {
            grouped_ratio_clocks_keep_group_and_pair_completion_separate_case_with_delayed(
                aggregate, true, None, true, true, cancel,
            );
        }
    }
}

#[test]
fn grouped_ratio_clocks_preserve_every_required_delivery_read_failure() {
    for aggregate in ["sum", "avg"] {
        grouped_ratio_clocks_preserve_every_required_delivery_read_failure_case(
            aggregate, true, None,
        );
    }
}

fn grouped_ratio_clocks_preserve_every_required_delivery_read_failure_case(
    aggregate: &str,
    full_matrix: bool,
    wrapper: Option<&str>,
) {
    grouped_ratio_clocks_preserve_every_required_delivery_read_failure_case_with_delayed(
        aggregate,
        full_matrix,
        wrapper,
        false,
    );
}

fn grouped_ratio_clocks_preserve_every_required_delivery_read_failure_case_with_delayed(
    aggregate: &str,
    full_matrix: bool,
    wrapper: Option<&str>,
    delayed: bool,
) {
    for &(rate_function, _) in grouped_clock_rates(full_matrix) {
        let request = QueryRequest::Instant { time_ms: 8000 };
        for &page in grouped_clock_pages(full_matrix) {
            let engine = Engine::default();
            let control = Control::default();
            let query = engine
                .compile(
                    grouped_map_test_expression(format!("max_over_time(({aggregate} by(id)({rate_function}(m_total[3s])) / {aggregate} by(id)({rate_function}(n_total[3s])))[4s:1s])"), wrapper)
                        .as_bytes(),
                    EngineOptions { delayed_name_removal: delayed, ..EngineOptions::default() },
                    &control,
                )
                .unwrap();
            let provider = grouped_ratio_provider(page, 2);
            let mut sink = RecordingSink::default();
            let report = query.execute_reported(&provider, request, &control, &mut sink);
            assert!(report.result.is_ok());
            assert!(sink.begun && sink.committed && !sink.aborted);
            let last = provider
                .series
                .iter()
                .map(|row| row.source.counters.opened.load(Ordering::Relaxed))
                .collect::<Vec<_>>();
            provider.assert_closed();
            drop(report);
            assert!(!last.contains(&0), "a series that no step reads: {last:?}");
            for (position, &last) in last.iter().enumerate() {
                for acquisition in 1..=last {
                    let mut provider = grouped_ratio_provider(page, 2);
                    provider.series[position].source.fail_acquisition = Some(acquisition);
                    let mut sink = RecordingSink::default();
                    let report = query.execute_reported(&provider, request, &control, &mut sink);
                    assert!(
                        matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes))))
                        if &**bytes == b"injected page failure")
                    );
                    assert!(sink.begun && sink.aborted && !sink.committed);
                    assert_eq!(
                        provider.series[position]
                            .source
                            .counters
                            .opened
                            .load(Ordering::Relaxed),
                        acquisition
                    );
                    assert!(report.annotations.is_empty());
                    report.assert_retained_callback_error_memory();
                    provider.assert_closed();
                }
            }
            drop(query);
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn grouped_subquery_clocks_preserve_results_statistics_and_paged_reads() {
    for aggregate in ["sum", "avg"] {
        grouped_subquery_clocks_preserve_results_statistics_and_paged_reads_case(aggregate, true);
    }
}

fn grouped_subquery_clocks_preserve_results_statistics_and_paged_reads_case(
    aggregate: &str,
    full_matrix: bool,
) {
    for &(rate_function, rate_factor) in grouped_clock_rates(full_matrix) {
        for &page in grouped_clock_pages(full_matrix) {
            for &count in if full_matrix { &[4, 16][..] } else { &[2][..] } {
                for &delayed in if full_matrix {
                    &[false, true][..]
                } else {
                    &[false][..]
                } {
                    for (function, factor) in [
                        ("max_over_time", 1.0),
                        ("min_over_time", 1.0),
                        ("avg_over_time", 1.0),
                        ("sum_over_time", 8.0),
                    ]
                    .into_iter()
                    .take(if full_matrix { 4 } else { 1 })
                    {
                        let engine = Engine::default();
                        let control = Control::default();
                        let expression = format!(
                            "{function}(({aggregate} by(id)({rate_function}(m_total[3s])))[8s:1s])"
                        );
                        let query = engine
                            .compile(expression.as_bytes(), options(delayed), &control)
                            .unwrap();
                        let provider = grouped_subquery_provider(page, count);
                        let report = query.collect_reported(
                            &provider,
                            QueryRequest::Instant { time_ms: 16000 },
                            &control,
                        );
                        let result = report.result.as_ref().unwrap();
                        assert!(report.annotations.is_empty());
                        assert_eq!(result.series.len(), count);
                        // Instant group order follows discovery; compare every label/value pair.
                        let mut rows = result.series.iter().collect::<Vec<_>>();
                        rows.sort_by(|a, b| a.labels.0[0].value.cmp(&b.labels.0[0].value));
                        for (identity, row) in rows.into_iter().enumerate() {
                            let id = format!("{identity:06}");
                            assert_eq!(
                                row.labels
                                    .0
                                    .iter()
                                    .map(|label| (&*label.name, &*label.value))
                                    .collect::<Vec<_>>(),
                                [(b"id".as_slice(), id.as_bytes())]
                            );
                            assert_eq!(row.points.len(), 1);
                            assert_eq!(row.points[0].time_ms, 16000);
                            let even = identity.is_multiple_of(2);
                            let value: f64 = match aggregate {
                                "sum" => {
                                    if even {
                                        6.0
                                    } else {
                                        12.0
                                    }
                                }
                                "avg" => {
                                    if even {
                                        3.0
                                    } else {
                                        6.0
                                    }
                                }
                                "count" => 2.0,
                                "group" => 1.0,
                                "min" => {
                                    if even {
                                        2.0
                                    } else {
                                        4.0
                                    }
                                }
                                "max" => {
                                    if even {
                                        4.0
                                    } else {
                                        8.0
                                    }
                                }
                                "stdvar" => {
                                    if even {
                                        1.0
                                    } else {
                                        4.0
                                    }
                                }
                                "stddev" => {
                                    if even {
                                        1.0
                                    } else {
                                        2.0
                                    }
                                }
                                _ => unreachable!(),
                            };
                            let scale = match aggregate {
                                "count" | "group" => 1.0,
                                "stdvar" => rate_factor * rate_factor,
                                _ => rate_factor,
                            };
                            assert_eq!(
                                float_bits(&row.points[0]),
                                (value * factor * scale).to_bits()
                            );
                        }
                        assert_eq!(report.observations.output_samples, count as u64);
                        assert_eq!(
                            report
                                .observations
                                .statistics
                                .samples
                                .total_queryable_samples,
                            (8 * count) as u64
                        );
                        assert_eq!(
                            report.observations.memory[MemoryKind::Workspace as usize].current,
                            0
                        );
                        assert!(
                            provider.series.iter().all(|row| {
                                row.source.counters.peak.load(Ordering::Relaxed) == 1
                            })
                        );
                        if !delayed && count == 16 && page == 17 && function == "max_over_time" {
                            assert!(report.observations.samples_fetched < 100_000);
                        }
                        provider.assert_closed();
                        drop((report, query));
                        engine.accounting.snapshot().assert_memory_released();
                    }
                }
            }
        }
    }
}

#[test]
fn dry_progress_preserves_first_final_and_later_child_failures() {
    fn make_provider(page: usize) -> FixtureProvider {
        let mut provider = FixtureProvider::new(13, page, 4);
        // Fault indices must belong to this series, rather than the fixture's shared counter.
        for row in &mut provider.series {
            row.source.counters =
                std::sync::Arc::new(crate::testing::test_storage::CursorCounts::default());
        }
        provider
    }
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            let engine = Engine::default();
            let control = Control::default();
            let query = engine
                .compile(
                    b"quantile_over_time(.5,(sum by(instance)(counter_total))[4s:1s])",
                    EngineOptions {
                        delayed_name_removal: delayed,
                        ..Default::default()
                    },
                    &control,
                )
                .unwrap();
            let request = QueryRequest::Range {
                start_ms: 4000,
                end_ms: 12000,
                step_ms: 1000,
            };
            let provider = make_provider(page);
            let report =
                query.execute_reported(&provider, request, &control, &mut RecordingSink::default());
            assert!(report.result.is_ok());
            drop(report);
            let last = provider
                .series
                .iter()
                .map(|row| row.source.counters.opened.load(Ordering::Relaxed))
                .collect::<Vec<_>>();
            provider.assert_closed();
            for (position, &total) in last.iter().enumerate() {
                for acquisition in 1..=total {
                    let mut provider = make_provider(page);
                    provider.series[position].source.fail_acquisition = Some(acquisition);
                    let mut sink = RecordingSink::default();
                    let report = query.execute_reported(&provider, request, &control, &mut sink);
                    assert!(
                        matches!(&report.result,
                        Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes))))
                        if &**bytes == b"injected page failure"),
                        "page={page} delayed={delayed} position={position} acquisition={acquisition} total={total}: {:?}",
                        report.result
                    );
                    assert!(sink.begun && sink.aborted && !sink.committed);
                    report.assert_retained_callback_error_memory();
                    provider.assert_closed();
                }
            }
            drop(query);
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn grouped_subquery_clocks_preserve_every_required_delivery_read_failure() {
    for aggregate in ["sum", "avg"] {
        grouped_subquery_clocks_preserve_every_required_delivery_read_failure_case(
            aggregate, true, None,
        );
    }
}

fn grouped_subquery_clocks_preserve_every_required_delivery_read_failure_case(
    aggregate: &str,
    full_matrix: bool,
    wrapper: Option<&str>,
) {
    grouped_subquery_clocks_preserve_every_required_delivery_read_failure_case_with_delayed(
        aggregate,
        full_matrix,
        wrapper,
        false,
    );
}

fn grouped_subquery_clocks_preserve_every_required_delivery_read_failure_case_with_delayed(
    aggregate: &str,
    full_matrix: bool,
    wrapper: Option<&str>,
    delayed: bool,
) {
    grouped_subquery_clocks_preserve_every_required_delivery_read_failure_case_with_options(
        aggregate,
        full_matrix,
        wrapper,
        options(delayed),
    );
}

fn grouped_subquery_clocks_preserve_every_required_delivery_read_failure_case_with_options(
    aggregate: &str,
    full_matrix: bool,
    wrapper: Option<&str>,
    settings: EngineOptions,
) {
    for &(rate_function, _) in grouped_clock_rates(full_matrix) {
        let wrapper = wrapper.map(|value| value.replace("{rate}", rate_function));
        let wrapper = wrapper.as_deref();
        let request = QueryRequest::Instant { time_ms: 8000 };
        for &page in grouped_clock_pages(full_matrix) {
            let engine = Engine::default();
            let control = Control::default();
            let query = engine
                .compile(
                    grouped_map_test_expression(format!("max_over_time(({aggregate} by(id)({rate_function}(m_total[3s])))[4s:1s])"), wrapper)
                        .as_bytes(),
                    settings,
                    &control,
                )
                .unwrap();
            let provider = grouped_subquery_provider(page, 2);
            let mut sink = RecordingSink::default();
            let report = query.execute_reported(&provider, request, &control, &mut sink);
            assert!(report.result.is_ok());
            assert!(sink.begun && sink.committed && !sink.aborted);
            let last = provider
                .series
                .iter()
                .map(|row| row.source.counters.opened.load(Ordering::Relaxed))
                .collect::<Vec<_>>();
            provider.assert_closed();
            drop(report);
            assert!(!last.contains(&0), "a series that no step reads: {last:?}");
            for (position, &last) in last.iter().enumerate() {
                for acquisition in 1..=last {
                    let mut provider = grouped_subquery_provider(page, 2);
                    provider.series[position].source.fail_acquisition = Some(acquisition);
                    let mut sink = RecordingSink::default();
                    let report = query.execute_reported(&provider, request, &control, &mut sink);
                    assert!(
                        matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes))))
                        if &**bytes == b"injected page failure")
                    );
                    assert!(sink.begun && sink.aborted && !sink.committed);
                    assert_eq!(
                        provider.series[position]
                            .source
                            .counters
                            .opened
                            .load(Ordering::Relaxed),
                        acquisition
                    );
                    assert!(report.annotations.is_empty());
                    report.assert_retained_callback_error_memory();
                    provider.assert_closed();
                }
            }
            drop(query);
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn grouped_ratio_clocks_keep_group_and_pair_completion_separate() {
    for aggregate in ["sum", "avg"] {
        grouped_ratio_clocks_keep_group_and_pair_completion_separate_case(
            aggregate, true, None, true,
        );
    }
}

fn grouped_ratio_clocks_keep_group_and_pair_completion_separate_case(
    aggregate: &str,
    full_matrix: bool,
    wrapper: Option<&str>,
    pair_intervals: bool,
) {
    grouped_ratio_clocks_keep_group_and_pair_completion_separate_case_with_delayed(
        aggregate,
        full_matrix,
        wrapper,
        pair_intervals,
        false,
        false,
    );
}

fn grouped_ratio_clocks_keep_group_and_pair_completion_separate_case_with_delayed(
    aggregate: &str,
    full_matrix: bool,
    wrapper: Option<&str>,
    _pair_intervals: bool,
    delayed: bool,
    cancel: bool,
) {
    for &(rate_function, _) in grouped_clock_rates(full_matrix) {
        for (page, fault) in grouped_clock_pages(full_matrix)
            .iter()
            .copied()
            .flat_map(|page| [(page, "none"), (page, "right"), (page, "both")])
        {
            let engine = Engine::default();
            let control = Control::default();
            let compiled = engine
                .compile(
                    grouped_map_test_expression(format!("max_over_time(({aggregate} by(id)({rate_function}(m_total[3s])) / {aggregate} by(id)({rate_function}(n_total[3s])))[4s:1s])"), wrapper)
                        .as_bytes(),
                    EngineOptions { delayed_name_removal: delayed, ..EngineOptions::default() },
                    &control,
                )
                .unwrap();
            let mut provider = grouped_ratio_provider(page, 2);
            if fault != "none" {
                provider.series[4].source.fail_page = Some(0);
            }
            if fault == "both" {
                provider.series[0].source.fail_page = Some(0);
            }
            let request = QueryRequest::Instant { time_ms: 8000 };
            if fault != "none" {
                let report = compiled.collect_reported(&provider, request, &control);
                assert!(
                    matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes)))) if &**bytes == b"injected page failure")
                );
                provider.assert_closed();
            } else if cancel {
                control.cancellation.cancel();
                assert!(matches!(
                    compiled.collect(&provider, request, &control),
                    Err(ExecutionError::Evaluation(EvaluationError::Interrupted(
                        Interrupted::Cancelled
                    )))
                ));
            } else {
                let (answer, _) = compiled.collect(&provider, request, &control).unwrap();
                assert_eq!(answer.series.len(), 2);
            }
            drop(compiled);
            provider.assert_closed();
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn grouped_subquery_clocks_do_not_credit_truncated_endpoints() {
    for aggregate in ["sum", "avg"] {
        grouped_subquery_clocks_do_not_credit_truncated_endpoints_case(aggregate, true, None);
    }
}

fn grouped_subquery_clocks_do_not_credit_truncated_endpoints_case(
    aggregate: &str,
    full_matrix: bool,
    wrapper: Option<&str>,
) {
    grouped_clocks_completion_case(aggregate, full_matrix, wrapper, false, false, false);
}

#[test]
fn projected_grouped_clocks_completion() {
    for wrapper in [
        "label_join({child},\"service\",\"\",\"id\")",
        "label_replace({child},\"service\",\"$1\",\"id\",\"(.*)\")",
        "label_join(sum by(id)(m_total),\"service\",\"\",\"id\")",
        "label_replace(sum by(id)(m_total),\"service\",\"$1\",\"id\",\"(.*)\")",
    ] {
        for (cancel, fault) in [(false, false), (true, false), (false, true)] {
            grouped_clocks_completion_case("sum", false, Some(wrapper), false, cancel, fault);
        }
    }
}

#[test]
fn projected_grouped_clocks_failures() {
    for wrapper in [
        "label_join({child},\"service\",\"\",\"id\")",
        "label_replace({child},\"service\",\"$1\",\"id\",\"(.*)\")",
        "label_join(sum by(id)(m_total),\"service\",\"\",\"id\")",
        "label_replace(sum by(id)(m_total),\"service\",\"$1\",\"id\",\"(.*)\")",
    ] {
        grouped_subquery_clocks_preserve_every_required_delivery_read_failure_case(
            "sum",
            false,
            Some(wrapper),
        );
    }
}

#[test]
fn projected_grouped_clocks_validation_errors() {
    for (body, invalid_pattern) in [
        (
            "label_replace(sum by(id)(m_total),\"id\",\"merged\",\"id\",\".*\")",
            false,
        ),
        (
            "label_replace(sum by(id)(m_total),\"service\",\"$1\",\"id\",\"[\")",
            true,
        ),
    ] {
        let engine = Engine::default();
        let control = Control::default();
        let expression = format!("max_over_time(({body})[4s:1s])");
        let compiled = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = grouped_subquery_provider(17, 2);
        if invalid_pattern {
            for row in &mut provider.series {
                row.source.fail_acquisition = Some(1);
            }
        }
        let mut sink = RecordingSink::default();
        let report = compiled.execute_reported(
            &provider,
            QueryRequest::Instant { time_ms: 8000 },
            &control,
            &mut sink,
        );
        if invalid_pattern {
            assert!(
                matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Runtime(bytes)))
                if &**bytes == b"invalid regular expression in label_replace(): [")
            );
            assert!(
                provider.series.iter().all(|row| row
                    .source
                    .counters
                    .opened
                    .load(Ordering::Relaxed)
                    == 0)
            );
        } else {
            assert!(matches!(
                &report.result,
                Err(ExecutionError::Evaluation(EvaluationError::Invalid(
                    "vector cannot contain metrics with the same labelset"
                )))
            ));
        }
        assert!(sink.begun && sink.aborted && !sink.committed);
        provider.assert_closed();
        drop((report, compiled));
        engine.accounting.snapshot().assert_memory_released();
    }
}

#[test]
fn delayed_nested_clocks_completion() {
    let settings = EngineOptions {
        delayed_name_removal: true,
        ..EngineOptions::default()
    };
    for aggregate in ["sum", "avg"] {
        for (cancel, fault) in [(false, false), (true, false), (false, true)] {
            grouped_clocks_completion_case_with_options(
                aggregate, true, None, true, cancel, fault, settings,
            );
        }
    }
    for (cancel, fault) in [(false, false), (true, false), (false, true)] {
        grouped_clocks_completion_case_with_options(
            "sum",
            false,
            Some("sum by(id)(max by(id,member)(m_total))"),
            true,
            cancel,
            fault,
            settings,
        );
    }
}

#[test]
fn delayed_nested_clocks_required_delivery_failures() {
    let settings = EngineOptions {
        delayed_name_removal: true,
        ..EngineOptions::default()
    };
    for outer in ["sum", "avg"] {
        let body = format!("{outer} by(id)(max by(id,member)({{rate}}(m_total[3s])))");
        grouped_subquery_clocks_preserve_every_required_delivery_read_failure_case_with_options(
            "sum",
            true,
            Some(&body),
            settings,
        );
    }
    grouped_subquery_clocks_preserve_every_required_delivery_read_failure_case_with_options(
        "sum",
        false,
        Some("sum by(id)(max by(id,member)(m_total))"),
        settings,
    );
}

#[test]
fn nested_grouped_clocks_completion() {
    for cancel in [false, true] {
        grouped_clocks_completion_case("sum", true, None, true, cancel, false);
        grouped_clocks_completion_case(
            "sum",
            false,
            Some("sum by(id)(max by(id,member)(m_total))"),
            true,
            cancel,
            false,
        );
    }
}

#[test]
fn nested_grouped_clocks_first_failure_has_no_credit() {
    grouped_clocks_completion_case("sum", false, None, true, false, true);
    grouped_clocks_completion_case(
        "sum",
        false,
        Some("sum by(id)(max by(id,member)(m_total))"),
        true,
        false,
        true,
    );
}

#[test]
fn nested_grouped_clocks_failures() {
    for body in [
        "sum by(id)(max by(id,member)(m_total))",
        "sum by(id)(max by(id,member)(rate(m_total[3s])))",
    ] {
        grouped_subquery_clocks_preserve_every_required_delivery_read_failure_case(
            "sum",
            false,
            Some(body),
        );
    }
}

fn grouped_clocks_completion_case(
    aggregate: &str,
    full_matrix: bool,
    wrapper: Option<&str>,
    nested: bool,
    cancel: bool,
    fault: bool,
) {
    grouped_clocks_completion_case_with_delayed(
        aggregate,
        full_matrix,
        wrapper,
        nested,
        cancel,
        fault,
        false,
    );
}

fn grouped_clocks_completion_case_with_delayed(
    aggregate: &str,
    full_matrix: bool,
    wrapper: Option<&str>,
    nested: bool,
    cancel: bool,
    fault: bool,
    delayed: bool,
) {
    grouped_clocks_completion_case_with_options(
        aggregate,
        full_matrix,
        wrapper,
        nested,
        cancel,
        fault,
        options(delayed),
    );
}

fn grouped_clocks_completion_case_with_options(
    aggregate: &str,
    full_matrix: bool,
    wrapper: Option<&str>,
    nested: bool,
    cancel: bool,
    fault: bool,
    settings: EngineOptions,
) {
    for &(rate_function, _) in grouped_clock_rates(full_matrix) {
        for &page in grouped_clock_pages(full_matrix) {
            let engine = Engine::default();
            let control = Control::default();
            let leaf = format!("{rate_function}(m_total[3s])");
            let leaf = if nested {
                format!("max by(id,member)({leaf})")
            } else {
                leaf
            };
            let compiled = engine
                .compile(
                    grouped_map_test_expression(
                        format!("max_over_time(({aggregate} by(id)({leaf}))[4s:1s])"),
                        wrapper,
                    )
                    .as_bytes(),
                    settings,
                    &control,
                )
                .unwrap();
            let mut provider = grouped_subquery_provider(page, 2);
            if fault {
                provider.series[0].source.fail_page = Some(0);
                let report = compiled.collect_reported(
                    &provider,
                    QueryRequest::Instant { time_ms: 8000 },
                    &control,
                );
                assert!(
                    matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes)))) if &**bytes == b"injected page failure")
                );
                provider.assert_closed();
            } else {
                if cancel {
                    control.cancellation.cancel();
                }
                let result =
                    compiled.collect(&provider, QueryRequest::Instant { time_ms: 8000 }, &control);
                if cancel {
                    assert!(matches!(
                        result,
                        Err(ExecutionError::Evaluation(EvaluationError::Interrupted(
                            Interrupted::Cancelled
                        )))
                    ));
                } else {
                    assert_eq!(result.unwrap().0.series.len(), 2);
                }
            }
            provider.assert_closed();
            drop(compiled);
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}
