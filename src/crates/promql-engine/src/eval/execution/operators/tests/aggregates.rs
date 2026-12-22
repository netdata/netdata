// SPDX-License-Identifier: GPL-3.0-or-later
//! Aggregations over any input, and aggregations of aggregations.
use super::*;

#[test]
fn a_group_of_groups_moves_to_the_place_of_its_first_member() {
    // X has its first stored member at 9s, where the inner functions have no value for X any more:
    // its place in the outer aggregation falls at a step without a point of X. Expected values:
    // Prometheus v0.315.0 through the conformance oracle.
    fn line<const FIRST: i64, const FACTOR: i64>(index: usize) -> Sample {
        let second = index as i64 + FIRST;
        Sample {
            time_ms: second * 1000,
            start_time_ms: 0,
            value: SampleValue::Float((second * FACTOR) as f64),
        }
    }
    let members: [(&str, usize, fn(usize) -> Sample); 3] = [
        ("X", 1, line::<9, 1>),
        ("Y", 9, line::<1, 2>),
        ("X", 4, line::<1, 1>),
    ];
    let cases: &[(&str, &[&str])] = &[
        ("rate((sum by (g) (m))[2s:1s])", &["X", "Y"]),
        ("count by (g) (rate((sum by (g) (m))[2s:1s]))", &["X", "Y"]),
        ("max by (g) (-delta((sum by (g) (m))[2s:1s]))", &["X", "Y"]),
        (
            "quantile by (g) (0.5, delta((sum by (g) (m))[2s:1s]))",
            &["X", "Y"],
        ),
        // The parameter moves and the input does not: its rows keep the order of topk.
        (
            "quantile by (g) (0.5 * time() / time(), topk(2, m @ 9))",
            &["Y", "X"],
        ),
    ];
    let options = EngineOptions {
        lookback_ms: 1000,
        ..Default::default()
    };
    let control = Control::default();
    let engine = Engine::default();
    for page in [1, 17, 1024] {
        let mut provider = FixtureProvider::new(9, page, 3);
        for (index, (series, (group, count, sample))) in
            provider.series.iter_mut().zip(members).enumerate()
        {
            series.labels = vec![
                (b"__name__".to_vec(), b"m".to_vec()),
                (b"a".to_vec(), index.to_string().into_bytes()),
                (b"g".to_vec(), group.as_bytes().to_vec()),
            ];
            series.source.count = count;
            series.source.sample = sample;
        }
        for (input, expected) in cases {
            let expression = format!("last_over_time(({input})[10s:1s])");
            let query = engine
                .compile(expression.as_bytes(), options, &control)
                .unwrap();
            let (answer, _, account) =
                collect_with_account(&query, &provider, QueryRequest::Instant { time_ms: 9000 });
            let rows: Vec<_> = answer
                .series
                .iter()
                .map(|series| {
                    let label = series.labels.0.last().expect("row label");
                    String::from_utf8(label.value.to_vec()).unwrap()
                })
                .collect();
            assert_eq!(&rows, expected, "{expression}/{page}");
            drop(answer);
            account.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn general_aggregate_nested_fixed_and_dynamic_rules() {
    let control = Control::default();
    let engine = Engine::default();
    for fixed in [false, true] {
        let modifier = if fixed { " @ 1" } else { "" };
        let cases: [(String, f64); 4] = [
            (
                format!("sum by(job)(avg by(instance)(counter_total{modifier}))"),
                2.0,
            ),
            (
                format!("max by(job)(min by(instance)(counter_total{modifier}))"),
                1.0,
            ),
            (format!("sum(counter_total{modifier})"), 2.0),
            (format!("avg(counter_total{modifier})"), 1.0),
        ];
        for (expression, expected) in cases {
            let query = engine
                .compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let provider = FixtureProvider::new(3, 17, 2);
            let request = if fixed {
                range(2000, 4000, 1000)
            } else {
                QueryRequest::Instant { time_ms: 1000 }
            };
            let (answer, observations) = collect(&query, &provider, request);
            let expected: Vec<_> = if fixed {
                [2000, 3000, 4000]
                    .map(|time| (time, expected.to_bits()))
                    .to_vec()
            } else {
                vec![(1000, expected.to_bits())]
            };
            assert_eq!(floats(&answer.series[0]), expected, "{expression}");
            observations.assert_memory_released();
            provider.assert_closed();
        }
    }

    for (expression, first, second) in [
        ("topk by(instance)(time(),counter_total)", 1.0, 2.0),
        ("bottomk by(instance)(time(),counter_total)", 1.0, 2.0),
        ("quantile by(job)(time()/2000,counter_total)", 1.0, 2.0),
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let provider = FixtureProvider::new(3, 17, 2);
        let (answer, observations) = collect(&query, &provider, range(1000, 2000, 1000));
        let mut values: Vec<_> = answer
            .series
            .iter()
            .flat_map(|series| series.points.iter())
            .map(|point| {
                let OwnedValue::Float(value) = point.value else {
                    panic!("float rule result")
                };
                (point.time_ms, value)
            })
            .collect();
        values.sort_by(|a, b| a.0.cmp(&b.0).then(a.1.total_cmp(&b.1)));
        if !expression.starts_with("quantile") {
            assert_eq!(values.len(), 4, "{expression}");
            assert_eq!(values[0], (1000, first), "{expression}");
            assert_eq!(values[1], (1000, first), "{expression}");
            assert_eq!(
                values[2..],
                [(2000, second), (2000, second)],
                "{expression}"
            );
        } else {
            assert_eq!(values, vec![(1000, first), (2000, second)], "{expression}");
        }
        observations.assert_memory_released();
        provider.assert_closed();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn general_aggregate_selection_quantile_and_generated_labels() {
    let control = Control::default();
    let engine = Engine::default();
    for (expression, expected, rows) in [
        ("topk by(instance)(1,counter_total)", 1.0, 2),
        ("bottomk by(instance)(1,counter_total)", 1.0, 2),
        ("quantile by(job)(0.5,counter_total)", 1.0, 1),
        ("limitk(2,counter_total)", 1.0, 2),
        ("limit_ratio(1,counter_total)", 1.0, 2),
    ] {
        let query = engine
            .compile(
                expression.as_bytes(),
                EngineOptions {
                    parser: crate::frontend::ast::ParserOptions {
                        experimental_functions: true,
                        ..Default::default()
                    },
                    ..Default::default()
                },
                &control,
            )
            .unwrap();
        let provider = FixtureProvider::new(1, 1, 2);
        let (answer, observations) =
            collect(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
        let maximum: f64 = answer
            .series
            .iter()
            .filter_map(|series| series.points.first())
            .map(|point| {
                let OwnedValue::Float(value) = point.value else {
                    panic!("float selection result")
                };
                value
            })
            .fold(f64::NEG_INFINITY, f64::max);
        assert_eq!(maximum, expected, "{expression}");
        assert_eq!(answer.series.len(), rows, "{expression}");
        observations.assert_memory_released();
        provider.assert_closed();
    }

    let query = engine
        .compile(
            b"count_values(\"value\",counter_total)",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let mut provider = FixtureProvider::new(1, 1, 2);
    provider.series[1].source.sample = two_counter;
    let (answer, observations) =
        collect(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
    let mut values: Vec<_> = answer
        .series
        .iter()
        .map(|series| {
            let value = series
                .labels
                .0
                .iter()
                .find(|label| &*label.name == b"value")
                .expect("generated value label")
                .value
                .to_vec();
            (value, floats(series))
        })
        .collect();
    values.sort_by(|a, b| a.0.cmp(&b.0));
    assert_eq!(values.len(), 2);
    assert_eq!(values[0].0, b"1");
    assert_eq!(values[1].0, b"2");
    for (_, points) in values {
        assert_eq!(points, [(1000, 1f64.to_bits())]);
    }
    drop(answer);
    drop(query);
    observations.assert_memory_released();
    provider.assert_closed();

    let query = engine
        .compile(
            b"quantile by(job)(0.5,counter_total)",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let mut provider = FixtureProvider::new(1, 1, 1);
    provider.series[0]
        .labels
        .iter_mut()
        .find(|(name, _)| name == b"job")
        .expect("job label")
        .1
        .clear();
    let (answer, observations) =
        collect(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
    assert!(answer.series[0].labels.0.is_empty());
    drop(answer);
    observations.assert_memory_released();
    provider.assert_closed();
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn one_step_aggregations_order_groups_by_their_first_present_series() {
    // engine.go:1651-1667 numbers groups by their first series in the input matrix; on one
    // step (instant, a StepInvariantExpr, a one-step subquery) that matrix holds only the
    // series with a sample (1950-1953), and the result keeps group order (3946-4038,
    // 4232-4266, 854-866). z0, the first stored series of job="two", is stale at 1s, so
    // job="one" comes first, and wins the tie of topk over the averages. A range keeps the
    // first series with a point anywhere on its grid: z0 at 0s.
    // Expected values: Prometheus v0.315.0 through the conformance oracle.
    fn point(time_ms: i64, value: f64) -> Sample {
        Sample {
            time_ms,
            start_time_ms: 0,
            value: SampleValue::Float(value),
        }
    }
    fn z0(index: usize) -> Sample {
        point(
            index as i64 * 1000,
            [4.0, f64::from_bits(STALE_NAN_BITS)][index],
        )
    }
    fn z1(index: usize) -> Sample {
        point(index as i64 * 1000, [1.0, 1.0][index])
    }
    fn z2(index: usize) -> Sample {
        point(index as i64 * 1000, [2.0, 1.0][index])
    }
    fn z3(index: usize) -> Sample {
        point(index as i64 * 1000, [3.0, 2.0][index])
    }
    fn z4(index: usize) -> Sample {
        point(index as i64 * 1000, [5.0, 2.0][index])
    }
    let provider = |page| {
        let mut provider = FixtureProvider::new(2, page, 5);
        let samples: [fn(usize) -> Sample; 5] = [z0, z1, z2, z3, z4];
        for (index, member) in provider.series.iter_mut().enumerate() {
            member.labels = vec![
                (b"__name__".to_vec(), b"m".to_vec()),
                (
                    b"job".to_vec(),
                    if index % 2 == 0 {
                        b"two".to_vec()
                    } else {
                        b"one".to_vec()
                    },
                ),
                (b"z".to_vec(), index.to_string().into_bytes()),
            ];
            member.source.sample = samples[index];
        }
        provider
    };
    let options = EngineOptions {
        parser: crate::frontend::ast::ParserOptions {
            experimental_functions: true,
            ..Default::default()
        },
        ..Default::default()
    };
    let instant = QueryRequest::Instant { time_ms: 1000 };
    let (one, two, three) = (1f64.to_bits(), 1.5f64.to_bits(), 3f64.to_bits());
    let cases: [(&str, QueryRequest, &[(&str, Option<&str>, &[(i64, u64)])]); 8] = [
        (
            "sum by(job)(m)",
            instant,
            &[
                ("one", None, &[(1000, three)]),
                ("two", None, &[(1000, three)]),
            ],
        ),
        (
            "topk by(job)(1, m)",
            instant,
            &[
                ("one", Some("3"), &[(1000, 2f64.to_bits())]),
                ("two", Some("4"), &[(1000, 2f64.to_bits())]),
            ],
        ),
        (
            "quantile by(job)(0.5, m)",
            instant,
            &[("one", None, &[(1000, two)]), ("two", None, &[(1000, two)])],
        ),
        (
            "topk(1, avg by(job)(m))",
            instant,
            &[("one", None, &[(1000, two)])],
        ),
        (
            "limitk by(job)(1, m)",
            instant,
            &[
                ("one", Some("1"), &[(1000, one)]),
                ("two", Some("2"), &[(1000, one)]),
            ],
        ),
        (
            "last_over_time(topk(1, avg by(job)(m))[1s:1s])",
            instant,
            &[("one", None, &[(1000, two)])],
        ),
        (
            "topk(1, avg by(job)(m @ 1))",
            range(0, 1000, 1000),
            &[("one", None, &[(0, two), (1000, two)])],
        ),
        (
            "topk(1, avg by(job)(m))",
            range(0, 1000, 1000),
            &[("two", None, &[(0, 0x400d_5555_5555_5555), (1000, two)])],
        ),
    ];
    let control = Control::default();
    let engine = Engine::default();
    for page in [1, 17, 1024] {
        for (expression, request, expected) in cases {
            let query = engine
                .compile(expression.as_bytes(), options, &control)
                .unwrap();
            let members = provider(page);
            let (answer, _, account) = collect_with_account(&query, &members, request);
            let rows: Vec<_> = answer
                .series
                .iter()
                .map(|series| {
                    let label = |name: &[u8]| {
                        series
                            .labels
                            .0
                            .iter()
                            .find(|label| &*label.name == name)
                            .map(|label| String::from_utf8(label.value.to_vec()).unwrap())
                    };
                    (label(b"job").unwrap(), label(b"z"), floats(series))
                })
                .collect();
            let expected: Vec<_> = expected
                .iter()
                .map(|(job, z, points)| (job.to_string(), z.map(str::to_string), points.to_vec()))
                .collect();
            assert_eq!(rows, expected, "{expression}/{page}");
            drop(answer);
            account.snapshot().assert_memory_released();
            members.assert_closed();
        }
    }
}

#[test]
fn ranking_validates_the_complete_parameter_series_after_required_body_reads() {
    let control = Control::default();
    let engine = Engine::default();
    let query = engine
        .compile(
            b"topk((2 - time()) / 0, counter_total)",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    // At 1s the rank is +Inf. At 2s it is NaN, which Go tests before overflow in rangeEvalAgg.
    for (request, fault_page, error_text) in [
        (
            QueryRequest::Instant { time_ms: 1000 },
            None,
            "Scalar value +Inf overflows int64",
        ),
        (range(1000, 3000, 1000), None, "Parameter value is NaN"),
        (range(1000, 3000, 1000), Some(2), "injected page failure"),
    ] {
        let mut provider = FixtureProvider::new(4, 1, 1);
        // With a one-point page, page index 2 contains the required sample at 3s.
        provider.series[0].source.fail_position = fault_page;
        let mut sink = Transaction::default();
        let report = query.execute_reported(&provider, request, &control, &mut sink);
        let message = match &report.result {
            Err(ExecutionError::Evaluation(EvaluationError::Runtime(message)))
                if fault_page.is_none() =>
            {
                message
            }
            Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(
                message,
            )))) if fault_page.is_some() => message,
            result => panic!("unexpected ranking result: {result:?}"),
        };
        assert_eq!(&**message, error_text.as_bytes());
        assert_eq!((sink.commits, sink.aborts), (0, 1));
        provider.assert_closed();
    }
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn general_aggregate_selection_reads_body_before_parameter_errors() {
    let control = Control::default();
    let engine = Engine::default();
    for parameter in ["0", "NaN", "Inf", "9223372036854774784"] {
        let expression = format!("topk({parameter},counter_total)");
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(1, 1, 2);
        provider.series[1].source.fail_open = true;
        let mut sink = Transaction::default();
        let report = query.execute_reported(
            &provider,
            QueryRequest::Instant { time_ms: 1000 },
            &control,
            &mut sink,
        );
        assert!(matches!(
            &report.result,
            Err(ExecutionError::Evaluation(EvaluationError::Storage(
                StorageError::Provider(_)
            )))
        ));
        assert_eq!((sink.commits, sink.aborts), (0, 1), "{expression}");
        provider.assert_closed();
        report.assert_retained_callback_error_memory();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn general_aggregate_window_inputs_include_typed_pending_values() {
    let control = Control::default();
    let engine = Engine::default();
    for expression in [
        "sum by(job)(avg_over_time(counter_total[4s]))",
        "min without(instance)(rate(counter_total[4s]))",
        "quantile by(job)(0.5,rate(counter_total[4s]))",
        "topk by(job)(1,avg_over_time(counter_total[4s]))",
        "count_values(\"value\",avg_over_time(counter_total[4s]))",
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let provider = FixtureProvider::new(24, 2, 3);
        let request = range(4000, 8000, 1000);
        let (answer, observations) = collect(&query, &provider, request);
        reference::check(&query, None, &answer, &observations);
        observations.assert_memory_released();
        provider.assert_closed();
    }

    let query = engine
        .compile(
            b"sum by(job)(last_over_time(counter_total[2s]))",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let mut provider = FixtureProvider::new(3, 17, 2);
    for series in &mut provider.series {
        series.source.sample = native_counter;
    }
    let (answer, observations) =
        collect(&query, &provider, QueryRequest::Instant { time_ms: 2000 });
    let OwnedValue::Histogram(value) = &answer.series[0].points[0].value else {
        panic!("native grouped last_over_time")
    };
    assert_eq!(value.as_ref().count.to_bits(), 4f64.to_bits());
    assert_eq!(value.as_ref().sum.to_bits(), 8f64.to_bits());
    observations.assert_memory_released();
    provider.assert_closed();
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn general_aggregate_rebinds_generated_and_histogram_parent_identities() {
    let control = Control::default();
    let engine = Engine::default();
    for expression in [
        "sum(count_values(\"value\",counter_total))",
        "count_values(\"outer\",count_values(\"inner\",counter_total))",
        "label_replace(count_values(\"value\",counter_total),\"job\",\"rewritten\",\"job\",\".*\")",
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let provider = FixtureProvider::new(3, 17, 1);
        let (answer, observations) = collect(&query, &provider, range(1000, 3000, 1000));
        let points: Vec<_> = answer
            .series
            .iter()
            .flat_map(|series| series.points.iter())
            .map(|point| point.time_ms)
            .collect();
        assert_eq!(points, [1000, 2000, 3000], "{expression}");
        for series in &answer.series {
            assert!(
                floats(series)
                    .iter()
                    .all(|(_, bits)| *bits == 1f64.to_bits())
            );
            if expression.starts_with("label_replace") {
                assert!(
                    series
                        .labels
                        .0
                        .iter()
                        .any(|label| { &*label.name == b"job" && &*label.value == b"rewritten" })
                );
            }
        }
        observations.assert_memory_released();
        provider.assert_closed();
    }

    for expression in [
        "abs(histogram_quantile(0.5,counter_total))",
        "sum(histogram_quantile(0.5,counter_total))",
        "topk(1,histogram_quantile(0.5,counter_total))",
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(3, 17, 2);
        for series in &mut provider.series {
            series.source.sample = native_counter;
        }
        let request = QueryRequest::Instant { time_ms: 1000 };
        let (answer, observations) = collect(&query, &provider, request);
        reference::check(&query, None, &answer, &observations);
        observations.assert_memory_released();
        provider.assert_closed();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn computed_aggregates_bind_the_initial_child_cardinality() {
    let control = Control::default();
    let engine = Engine::default();

    let query = engine
        .compile(
            b"count(topk(1000,counter_total))",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let provider = FixtureProvider::new(3, 17, 2);
    let (answer, observations) =
        collect(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
    assert_eq!(floats(&answer.series[0]), [(1000, 2f64.to_bits())]);
    observations.assert_memory_released();
    provider.assert_closed();
    drop(query);

    let query = engine
        .compile(
            b"count(topk(1000,counter_total @ 1))",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let provider = FixtureProvider::new(3, 17, 2);
    let (answer, observations) = collect(&query, &provider, range(2000, 4000, 1000));
    assert_eq!(
        floats(&answer.series[0]),
        [
            (2000, 2f64.to_bits()),
            (3000, 2f64.to_bits()),
            (4000, 2f64.to_bits()),
        ]
    );
    observations.assert_memory_released();
    provider.assert_closed();
    drop(query);

    fn late_counter(_: usize) -> Sample {
        Sample {
            time_ms: 2000,
            start_time_ms: 0,
            value: SampleValue::Float(2.0),
        }
    }
    let query = engine
        .compile(
            b"count(topk(1000,counter_total))",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let mut provider = FixtureProvider::new(1, 17, 2);
    for series in &mut provider.series {
        series.source.sample = late_counter;
    }
    let (answer, observations) = collect(&query, &provider, range(1000, 2000, 1000));
    assert_eq!(floats(&answer.series[0]), [(2000, 2f64.to_bits())]);
    observations.assert_memory_released();
    provider.assert_closed();
    drop(query);

    let query = engine
        .compile(
            b"count(quantile by(instance)(0.5,counter_total))",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let provider = FixtureProvider::new(3, 17, 2);
    let (answer, observations) =
        collect(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
    assert_eq!(floats(&answer.series[0]), [(1000, 2f64.to_bits())]);
    observations.assert_memory_released();
    provider.assert_closed();
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn computed_aggregate_map_parents_grow_collision_tables() {
    let control = Control::default();
    let engine = Engine::default();
    for expression in [
        "avg(topk(11,counter_total)) - 52",
        "avg(topk(11,counter_total @ 1)) - 52",
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let provider = FixtureProvider::new(3, 17, 2);
        let fixed = expression.contains('@');
        let request = if fixed {
            range(2000, 3000, 1000)
        } else {
            QueryRequest::Instant { time_ms: 1000 }
        };
        let (answer, observations) = collect(&query, &provider, request);
        let bits = (-51f64).to_bits();
        let expected = if fixed {
            vec![(2000, bits), (3000, bits)]
        } else {
            vec![(1000, bits)]
        };
        assert_eq!(floats(&answer.series[0]), expected, "{expression}");
        observations.assert_memory_released();
        provider.assert_closed();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn raw_outer_arithmetic_composes_selector_aggregate_and_map_nodes() {
    let control = Control::default();
    let engine = Engine::default();
    let cases: [(&str, &str, &[f64]); 7] = [
        ("sum", "{child} - 2", &[0.0, 2.0, 4.0]),
        ("sum", "2 - {child}", &[0.0, -2.0, -4.0]),
        ("sum", "---{child}", &[-2.0, -4.0, -6.0]),
        (
            "sum",
            "-10^3 * -{child} ^ -1",
            &[500.0, 250.0, 1000.0 / 6.0],
        ),
        (
            "sum",
            "{child} / 0",
            &[f64::INFINITY, f64::INFINITY, f64::INFINITY],
        ),
        ("sum", "{child} == bool 2", &[1.0, 0.0, 0.0]),
        ("avg", "{child} - 1", &[0.0, 1.0, 2.0]),
    ];
    for (aggregate, template, values) in cases {
        for fixed in [false, true] {
            let modifier = if fixed { " @ 1" } else { "" };
            let child = format!("{aggregate} by(job)(counter_total{modifier})");
            let expression = template.replace("{child}", &child);
            let query = engine
                .compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let provider = FixtureProvider::new(3, 17, 2);
            let request = if fixed {
                range(2000, 4000, 1000)
            } else {
                range(1000, 3000, 1000)
            };
            let (answer, observations) = collect(&query, &provider, request);
            assert_eq!(answer.series.len(), 1, "{expression}");
            let expected: Vec<_> = if fixed {
                [2000, 3000, 4000]
                    .map(|time| (time, values[0].to_bits()))
                    .to_vec()
            } else {
                [1000, 2000, 3000]
                    .into_iter()
                    .zip(values)
                    .map(|(time, value)| (time, value.to_bits()))
                    .collect()
            };
            assert_eq!(floats(&answer.series[0]), expected, "{expression}");
            assert_eq!(observations.statistics.samples.total_queryable_samples, 6);
            observations.assert_memory_released();
            provider.assert_closed();
        }
    }

    for fixed in [false, true] {
        let modifier = if fixed { " @ 1" } else { "" };
        let expression = format!("sum by(job)(counter_total{modifier}) > 3");
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let provider = FixtureProvider::new(3, 17, 2);
        let request = if fixed {
            range(2000, 4000, 1000)
        } else {
            range(1000, 3000, 1000)
        };
        let (answer, observations) = collect(&query, &provider, request);
        if fixed {
            assert!(answer.series.is_empty(), "{expression}");
        } else {
            assert_eq!(
                floats(&answer.series[0]),
                [(2000, 4f64.to_bits()), (3000, 6f64.to_bits())]
            );
        }
        assert_eq!(observations.statistics.samples.total_queryable_samples, 6);
        observations.assert_memory_released();
        provider.assert_closed();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn raw_outer_arithmetic_owns_changed_labels_and_native_values_once() {
    let control = Control::default();
    let engine = Engine::default();

    let query = engine
        .compile(
            b"-sum by(__name__)(counter_total)",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let provider = FixtureProvider::new(1, 1, 1);
    let (answer, observations) =
        collect(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
    assert_eq!(floats(&answer.series[0]), [(1000, (-1f64).to_bits())]);
    assert!(
        answer.series[0]
            .labels
            .0
            .iter()
            .all(|label| &*label.name != b"__name__")
    );
    drop(answer);
    drop(query);
    observations.assert_memory_released();
    provider.assert_closed();

    let query = engine
        .compile(
            b"sum by(__name__)(counter_total) > 0",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let provider = FixtureProvider::new(1, 1, 1);
    let (answer, observations) =
        collect(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
    assert_eq!(floats(&answer.series[0]), [(1000, 1f64.to_bits())]);
    assert!(
        answer.series[0]
            .labels
            .0
            .iter()
            .any(|label| &*label.name == b"__name__")
    );
    drop(answer);
    drop(query);
    observations.assert_memory_released();
    provider.assert_closed();

    let query = engine
        .compile(
            b"sum by(__name__)(counter_total) + 1",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let provider = FixtureProvider::new(1, 1, 1);
    let (answer, observations) =
        collect(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
    assert_eq!(floats(&answer.series[0]), [(1000, 2f64.to_bits())]);
    assert!(
        answer.series[0]
            .labels
            .0
            .iter()
            .all(|label| &*label.name != b"__name__")
    );
    drop(answer);
    drop(query);
    observations.assert_memory_released();
    provider.assert_closed();

    let query = engine
        .compile(
            b"-sum by(job)(counter_total)",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let mut provider = FixtureProvider::new(1, 1, 1);
    provider.series[0].source.sample = |_| Sample {
        time_ms: 1000,
        start_time_ms: 0,
        value: SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
            count: 2.0,
            sum: 4.0,
            ..Default::default()
        }),
    };
    let (answer, observations) =
        collect(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
    let OwnedValue::Histogram(value) = &answer.series[0].points[0].value else {
        panic!("expected native negation")
    };
    let value = value.as_ref();
    assert_eq!(value.count.to_bits(), (-2f64).to_bits());
    assert_eq!(value.sum.to_bits(), (-4f64).to_bits());
    drop(answer);
    drop(query);
    observations.assert_memory_released();
    provider.assert_closed();

    let query = engine
        .compile(
            b"count by(job,instance)(counter_total)",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let mut provider = FixtureProvider::new(1, 1, 1);
    provider.series[0]
        .labels
        .iter_mut()
        .find(|(name, _)| name == b"instance")
        .expect("instance label")
        .1
        .clear();
    let (answer, observations) =
        collect(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
    assert_eq!(floats(&answer.series[0]), [(1000, 1f64.to_bits())]);
    assert!(
        answer.series[0]
            .labels
            .0
            .iter()
            .any(|label| &*label.name == b"job")
    );
    assert!(
        answer.series[0]
            .labels
            .0
            .iter()
            .all(|label| &*label.name != b"instance")
    );
    drop(answer);
    drop(query);
    observations.assert_memory_released();
    provider.assert_closed();

    let query = engine
        .compile(
            br#"sum by(__name__)({job="worker"}) == bool 0"#,
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let mut provider = FixtureProvider::new(1, 1, 2);
    provider.series[1]
        .labels
        .iter_mut()
        .find(|(name, _)| name == b"__name__")
        .expect("metric name")
        .1 = b"other_total".to_vec();
    let mut sink = Transaction::default();
    let report = query.execute_reported(
        &provider,
        QueryRequest::Instant { time_ms: 1000 },
        &control,
        &mut sink,
    );
    assert!(matches!(
        &report.result,
        Err(ExecutionError::Evaluation(EvaluationError::Invalid(
            "vector cannot contain metrics with the same labelset"
        )))
    ));
    assert_eq!((sink.commits, sink.aborts), (0, 1));
    provider.assert_closed();
    report.assert_retained_callback_error_memory();
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn raw_count_and_group_empty_and_disappearing_membership() {
    let control = Control::default();
    let engine = Engine::default();
    for operator in ["count", "group"] {
        for fixed in [false, true] {
            let modifier = if fixed { " @ 1" } else { "" };
            let expression = format!("{operator} by(instance)(counter_total{modifier})");
            let query = engine
                .compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let provider = FixtureProvider::new(0, 1, 2);
            let (answer, observations) = collect(&query, &provider, range(1000, 3000, 1000));
            assert!(answer.series.is_empty(), "{expression}");
            assert_eq!(observations.statistics.samples.total_queryable_samples, 0);
            assert_eq!(observations.statistics.samples.samples_read, 0);
            observations.assert_memory_released();
            provider.assert_closed();
        }

        let expression = format!("{operator} by(instance)(counter_total)");
        let query = engine
            .compile(
                expression.as_bytes(),
                EngineOptions {
                    lookback_ms: 1000,
                    ..EngineOptions::default()
                },
                &control,
            )
            .unwrap();
        let mut provider = FixtureProvider::new(1, 1, 2);
        provider.series[0].source.sample = |_| Sample {
            time_ms: 1000,
            start_time_ms: 0,
            value: SampleValue::Float(1.0),
        };
        provider.series[1].source.sample = |_| Sample {
            time_ms: 4000,
            start_time_ms: 0,
            value: SampleValue::Float(1.0),
        };
        let (answer, observations) = collect(&query, &provider, range(1000, 4000, 1000));
        assert_eq!(answer.series.len(), 2, "{expression}");
        assert_eq!(floats(&answer.series[0]), [(1000, 1f64.to_bits())]);
        assert_eq!(floats(&answer.series[1]), [(4000, 1f64.to_bits())]);
        assert_eq!(observations.statistics.samples.total_queryable_samples, 2);
        observations.assert_memory_released();
        provider.assert_closed();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn ranking_and_label_updates_consume_grouped_window_rows() {
    let control = Control::default();
    let engine = Engine::default();
    let mut provider = FixtureProvider::new(4, 1, 2);
    provider.series[1].source.sample = doubled_counter;
    let group = "sum by (__name__,job)(rate(counter_total[3s]))";
    for delayed in [false, true] {
        let options = EngineOptions {
            delayed_name_removal: delayed,
            ..Default::default()
        };
        for (expr, name) in [
            (format!("topk(10,{group})"), None),
            (
                format!(r#"label_replace({group},"__name__","$1","__name__","(.+)")"#),
                delayed.then_some(b"counter_total".as_slice()),
            ),
            (
                format!(r#"label_replace({group},"__name__","other","__name__","never")"#),
                None,
            ),
            (format!("sum by (job)(abs({group}))"), None),
        ] {
            let query = engine.compile(expr.as_bytes(), options, &control).unwrap();
            let (answer, cost, account) =
                collect_with_account(&query, &provider, range(3_000, 4_000, 1_000));
            let [row] = &*answer.series else {
                panic!("expected one grouped series for {expr}")
            };
            // Each three-point window has slopes 1/s and 2/s. Group before ranking or rewriting.
            assert_eq!(
                floats(row),
                [(3000, 3f64.to_bits()), (4000, 3f64.to_bits())],
                "{expr}"
            );
            assert_eq!(
                row.labels.0.len(),
                1 + usize::from(name.is_some()),
                "{expr}"
            );
            assert_eq!(
                row.labels
                    .0
                    .iter()
                    .find(|l| &*l.name == b"__name__")
                    .map(|l| &*l.value),
                name,
                "{expr}"
            );
            assert!(
                row.labels
                    .0
                    .iter()
                    .any(|l| &*l.name == b"job" && &*l.value == b"worker")
            );
            assert!(answer.annotations.is_empty(), "{expr}");
            assert_eq!(
                cost.statistics.samples.total_queryable_samples, 12,
                "{expr}"
            );
            drop((answer, query));
            account.snapshot().assert_memory_released();
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}
