// SPDX-License-Identifier: GPL-3.0-or-later
//! Subqueries and the windows over them.
use super::*;

#[test]
fn nested_subqueries_use_each_producers_aligned_grid() {
    let control = Control::default();
    let engine = Engine::default();
    for (expression, expected) in [
        (
            "sum_over_time(sum_over_time(counter_total[2s:1s])[2s:1s])",
            8.,
        ),
        (
            "sum_over_time(sum_over_time((counter_total + counter_total)[2s:1s])[2s:1s])",
            16.,
        ),
        (
            "sum_over_time(sum_over_time((counter_total + counter_total + counter_total)[2s:1s])[2s:1s])",
            24.,
        ),
        (
            "sum_over_time(sum_over_time(counter_total[2s:1s] @ 2)[2s:1s])",
            6.,
        ),
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let provider = FixtureProvider::new(4, 1, 1);
        let (answer, cost) = collect(&query, &provider, QueryRequest::Instant { time_ms: 3000 });
        // The outer window counts two sums, regardless of how many binary operands produced them.
        assert_eq!(
            floats(&answer.series[0]),
            [(3000, f64::to_bits(expected))],
            "{expression}"
        );
        assert_eq!(
            cost.statistics.samples.total_queryable_samples, 2,
            "{expression}"
        );
        assert!(answer.annotations.is_empty());
        drop((answer, query));
        cost.assert_memory_released();
    }
}

#[test]
fn mapped_computed_windows_expose_the_name_until_delayed_cleanup() {
    let engine = Engine::default();
    let control = Control::default();
    for delayed in [true, false] {
        let options = EngineOptions {
            delayed_name_removal: delayed,
            ..Default::default()
        };
        for (expr, copied) in [
            ("-sum_over_time(counter_total[2s:1s])", false),
            (
                r#"label_replace(-last_over_time(counter_total[2s:1s]), "src", "$1", "__name__", "(.+)")"#,
                delayed,
            ),
        ] {
            let query = engine.compile(expr.as_bytes(), options, &control).unwrap();
            let (answer, _) = collect(
                &query,
                &FixtureProvider::new(3, 1, 1),
                range(2000, 3000, 1000),
            );
            let [series] = &answer.series[..] else {
                panic!("one productive window")
            };
            assert!(
                !series
                    .labels
                    .0
                    .iter()
                    .any(|label| &*label.name == b"__name__"),
                "{expr}"
            );
            assert_eq!(
                series
                    .labels
                    .0
                    .iter()
                    .find(|label| &*label.name == b"src")
                    .map(|l| &l.value[..]),
                copied.then_some(&b"counter_total"[..]),
                "{expr}"
            );
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn direct_timestamp_inside_a_fixed_subquery_uses_the_selector_reference() {
    let engine = Engine::default();
    let query = engine
        .compile(
            b"sum_over_time(timestamp(timestamp(counter_total @ 999))[10s:1s] @ 10)",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    let mut provider = FixtureProvider::new(1, 1, 1);
    provider.series[0].source.sample = |_| Sample {
        time_ms: 999_000,
        start_time_ms: 0,
        value: SampleValue::Float(1.0),
    };
    let (answer, cost) = collect(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
    // The inner timestamp reads the point at 999s once. The outer timestamp stamps ticks 1s through 10s.
    assert_eq!(floats(&answer.series[0]), [(1000, 55.0_f64.to_bits())]);
    let stats = cost.statistics.samples;
    assert_eq!((stats.total_queryable_samples, stats.samples_read), (10, 1));
    drop((answer, query));
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn computed_ranges_consume_stored_window_values_and_empty_windows() {
    let control = Control::default();
    let engine = Engine::default();
    for (expression, value, units) in [
        (
            "present_over_time(last_over_time(counter_total[1s])[2s:1s])",
            Some(1.),
            2,
        ),
        (
            "avg_over_time(last_over_time(counter_total[1s])[2s:1s])",
            Some(2.5),
            2,
        ),
        ("absent_over_time(rate(missing[2s])[2s:1s])", Some(1.), 0),
        ("present_over_time(rate(missing[2s])[2s:1s])", None, 0),
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, 1);
        provider.filter_selectors = true;
        let (answer, cost) = collect(&query, &provider, QueryRequest::Instant { time_ms: 3000 });
        // The inner last returns 2 at 2s and 3 at 3s. The missing rate produces no inner members.
        if let Some(value) = value {
            assert_eq!(answer.series.len(), 1, "{expression}");
            assert_eq!(
                floats(&answer.series[0]),
                [(3000, f64::to_bits(value))],
                "{expression}"
            );
        } else {
            assert!(answer.series.is_empty(), "{expression}");
        }
        assert_eq!(
            cost.statistics.samples.total_queryable_samples, units,
            "{expression}"
        );
        drop((answer, query));
        cost.assert_memory_released();
    }
}

#[test]
fn an_empty_aligned_subquery_opens_its_input_without_reading_a_point() {
    let control = Control::default();
    let engine = Engine::default();
    // At 12m the open interval (11m,12m] contains no multiple of five minutes.
    for expression in [
        "min_over_time((topk(1, counter_total))[1m:5m])",
        "counter_total[1m:5m]",
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(1, 1, 1);
        provider.series[0].source.fail_page = Some(0);
        let (answer, cost) = collect(
            &query,
            &provider,
            QueryRequest::Instant { time_ms: 720_000 },
        );
        assert!(answer.series.is_empty(), "{expression}");
        assert_eq!(cost.statistics.samples.total_queryable_samples, 0);
        assert_eq!(cost.samples_fetched, 0);
        assert!(provider.counts.selections_opened.load(Ordering::Relaxed) > 0);
        drop((answer, query));
        cost.assert_memory_released();
    }
}

#[test]
fn a_subquery_without_a_step_evaluates_and_refuses_nothing_below_it() {
    // At 3s and 4s the windows (2s,3s] and (3s,4s] hold no multiple of five seconds. Go returns
    // an empty matrix before it looks at the expression (engine.go:2116), so an input that
    // cannot be opened, would warn, fail or be refused shows nothing. Expected answers:
    // Prometheus v0.315.0 through the conformance oracle.
    let control = Control::default();
    let engine = Engine::default();
    let options = EngineOptions {
        parser: crate::frontend::ast::ParserOptions {
            experimental_functions: true,
            extended_range_selectors: true,
            ..Default::default()
        },
        ..Default::default()
    };
    let one = 1f64.to_bits();
    for page in [1, 17, 1024] {
        for input in [
            "counter_total",
            "counter_total @ start()",
            "counter_total smoothed",
            "timestamp(counter_total)",
            "last_over_time(counter_total[1s])",
            "last_over_time(counter_total[1s] @ 5)",
            "last_over_time(counter_total[1s] anchored)",
            "rate(counter_total[1s] smoothed)",
            "sort(counter_total)",
            "quantile(2, counter_total)",
            "sum by (instance) (counter_total)",
            "(-counter_total)",
            "(counter_total + counter_total)",
            r#"label_replace(counter_total, "a", "$1", "instance", "(")"#,
            r#"label_replace(counter_total, "instance", "same", "", "")"#,
            "double_exponential_smoothing(counter_total[3s], 5, 7)",
            "max_over_time(counter_total[2s:1s])",
            "last_over_time(last_over_time(counter_total[1s])[1s:5s])",
        ] {
            for (call, reports_absence) in [
                (format!("last_over_time({input}[1s:5s])"), false),
                (format!("sum(count_over_time({input}[1s:5s]))"), false),
                (
                    format!("quantile_over_time(scalar(vector(0.5)), {input}[1s:5s])"),
                    false,
                ),
                (
                    format!("last_over_time(max_over_time({input}[1s:5s])[2s:1s])"),
                    false,
                ),
                (format!("absent_over_time({input}[1s:5s])"), true),
            ] {
                let query = engine.compile(call.as_bytes(), options, &control).unwrap();
                for (request, points) in [
                    (QueryRequest::Instant { time_ms: 3000 }, &[(3000, one)][..]),
                    (range(3000, 4000, 1000), &[(3000, one), (4000, one)]),
                ] {
                    let mut provider = FixtureProvider::new(4, page, 2);
                    for series in &mut provider.series {
                        series.source.fail_open = true;
                    }
                    let (answer, cost) = collect(&query, &provider, request);
                    let rows: Vec<_> = answer.series.iter().map(floats).collect();
                    let expected: Vec<_> = reports_absence
                        .then(|| points.to_vec())
                        .into_iter()
                        .collect();
                    assert_eq!(rows, expected, "{call}/{page}");
                    assert!(answer.annotations.is_empty(), "{call}/{page}");
                    assert_eq!(cost.statistics.samples.total_queryable_samples, 0);
                    assert_eq!(cost.samples_fetched, 0, "{call}/{page}");
                    drop(answer);
                    cost.assert_memory_released();
                }
            }
        }
    }
}

#[test]
fn a_fixed_subquery_reads_nothing_from_windows_beyond_the_data_of_the_query() {
    // The clock of `[1s:5s] @ 4` over 6s..18s starts at 5s, but the query reads no data after
    // 4s (engine.go:1982). Expected answers: Prometheus v0.315.0 through the conformance oracle.
    let control = Control::default();
    let engine = Engine::default();
    let one = 1f64.to_bits();
    let absent = [(6000, one), (12000, one), (18000, one)];
    for page in [1, 17, 1024] {
        for input in [
            "last_over_time(counter_total[1s])",
            "abs(last_over_time(counter_total[1s]))",
            "sum by (instance) (rate(counter_total[1s]))",
            "quantile_over_time(0.5, counter_total[1s])",
            "deriv(counter_total[1s])",
        ] {
            for (call, expected) in [
                (format!("predict_linear({input}[1s:5s] @ 4, 5)"), None),
                (
                    format!("quantile_over_time(1 / time(), {input}[1s:5s] @ 4)"),
                    None,
                ),
                (
                    format!("absent(predict_linear({input}[1s:5s] @ 4, time()))"),
                    Some(absent.to_vec()),
                ),
            ] {
                let query = engine
                    .compile(call.as_bytes(), EngineOptions::default(), &control)
                    .unwrap();
                let provider = FixtureProvider::new(20, page, 2);
                let (answer, cost) = collect(&query, &provider, range(6000, 18000, 6000));
                let rows: Vec<_> = answer.series.iter().map(floats).collect();
                assert_eq!(
                    rows,
                    expected.into_iter().collect::<Vec<_>>(),
                    "{call}/{page}"
                );
                assert!(answer.annotations.is_empty(), "{call}/{page}");
                assert_eq!(cost.statistics.samples.total_queryable_samples, 0);
                assert_eq!(cost.samples_fetched, 0, "{call}/{page}");
                drop(answer);
                cost.assert_memory_released();
            }
        }
    }
}

#[test]
fn a_fixed_subquery_passes_the_samples_before_the_end_that_no_step_reads() {
    // The clock of `[1s:3s] @ 10` has steps at 9s and 12s. The lookup at 12s lies past the end of
    // the selector's range, and the sample at 10s was never read. Expected answers: Prometheus
    // v0.315.0 through the conformance oracle.
    fn histogram(index: usize) -> Sample {
        Sample {
            time_ms: index as i64 * 1000,
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                count: 1.0,
                sum: 1.0,
                zero_count: 1.0,
                ..Default::default()
            }),
        }
    }
    let options = EngineOptions {
        lookback_ms: 1000,
        ..Default::default()
    };
    let control = Control::default();
    let engine = Engine::default();
    let one = 1f64.to_bits();
    let constant: Vec<_> = (6..=12).map(|second| (second * 1000, one)).collect();
    for page in [1, 17, 1024] {
        let mut provider = FixtureProvider::new(20, page, 1);
        provider.series[0].source.sample = histogram;
        for (expression, expected) in [
            ("predict_linear(count(counter_total)[1s:3s] @ 10, 5)", None),
            (
                "predict_linear(count(counter_total)[5s:3s] @ 10, 5)",
                Some(&constant),
            ),
            (
                "quantile_over_time(1 / time(), group(counter_total)[5s:3s] @ 10)",
                Some(&constant),
            ),
        ] {
            let query = engine
                .compile(expression.as_bytes(), options, &control)
                .unwrap();
            let (answer, cost) = collect(&query, &provider, range(6000, 12000, 1000));
            let rows: Vec<_> = answer.series.iter().map(floats).collect();
            assert_eq!(
                rows.iter().collect::<Vec<_>>(),
                expected.into_iter().collect::<Vec<_>>(),
                "{expression}/{page}"
            );
            drop(answer);
            cost.assert_memory_released();
        }
    }
}

#[test]
fn a_range_function_reads_the_rows_of_a_subquery_in_the_order_of_its_matrix() {
    // Go completes the matrix of a subquery before a range function walks it. A selector, a
    // range function and a rewrite in place leave storage order (engine.go:1888, 2316), an
    // aggregation the order of each group's first member with a point (1651). Expected values:
    // Prometheus v0.315.0 through the conformance oracle, except for `abs`, whose map has no
    // order in Go: first seen, first placed.
    fn after<const SECONDS: i64>(index: usize) -> Sample {
        Sample {
            time_ms: (index as i64 + SECONDS) * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(1.0),
        }
    }
    let samples: [fn(usize) -> Sample; 4] = [after::<9>, after::<3>, after::<1>, after::<2>];
    let provider = |page| {
        let mut provider = FixtureProvider::new(5, page, 4);
        for (index, series) in provider.series.iter_mut().enumerate() {
            series.labels = vec![
                (b"__name__".to_vec(), b"m".to_vec()),
                (
                    b"g".to_vec(),
                    if index % 2 == 0 {
                        b"two".to_vec()
                    } else {
                        b"one".to_vec()
                    },
                ),
                (b"z".to_vec(), index.to_string().into_bytes()),
            ];
            series.source.sample = samples[index];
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
    let instant = QueryRequest::Instant { time_ms: 5000 };
    let over_time = range(3000, 5000, 1000);
    let cases: &[(&str, QueryRequest, &[&str])] = &[
        ("last_over_time(m[5s:1s])", instant, &["1", "2", "3"]),
        ("deriv(m[5s:1s])", instant, &["1", "2", "3"]),
        (
            "quantile_over_time(scalar(vector(0.5)), m[5s:1s])",
            instant,
            &["1", "2", "3"],
        ),
        ("sort(last_over_time(m[5s:1s]))", instant, &["1", "2", "3"]),
        ("limitk(1, last_over_time(m[5s:1s]))", instant, &["1"]),
        ("topk(1, last_over_time((-m)[5s:1s]))", instant, &["1"]),
        (
            "limitk(1, sum_over_time((rate(m[2s]))[5s:1s]))",
            instant,
            &["1"],
        ),
        (
            "limitk(1, last_over_time((last_over_time(m[1s:1s]))[5s:1s]))",
            instant,
            &["1"],
        ),
        ("last_over_time((abs(m))[5s:1s])", instant, &["2", "3", "1"]),
        (
            "last_over_time((abs(last_over_time(m[1s])))[5s:1s])",
            instant,
            &["2", "3", "1"],
        ),
        (
            "last_over_time((-abs(rate(m[2s])))[5s:1s])",
            instant,
            &["2", "3", "1"],
        ),
        (
            "last_over_time((sum by (g) (m))[5s:1s])",
            instant,
            &["one", "two"],
        ),
        (
            "last_over_time((-sum by (g) (last_over_time(m[1s])))[5s:1s])",
            instant,
            &["one", "two"],
        ),
        (
            "last_over_time((max by (g) (sum by (g, z) (m)))[5s:1s])",
            instant,
            &["one", "two"],
        ),
        (
            "last_over_time((quantile by (g) (0.5, m))[5s:1s])",
            instant,
            &["one", "two"],
        ),
        (
            "last_over_time((group by (g) (last_over_time(m[1s:1s])))[5s:1s])",
            instant,
            &["one", "two"],
        ),
        ("limitk(1, last_over_time(m[5s:1s]))", over_time, &["1"]),
        (
            "topk(1, group by (g) (last_over_time(m[5s:1s])))",
            over_time,
            &["one"],
        ),
    ];
    let control = Control::default();
    let engine = Engine::default();
    for page in [1, 17, 1024] {
        for delayed_name_removal in [false, true] {
            for &(expression, request, expected) in cases {
                let query = engine
                    .compile(
                        expression.as_bytes(),
                        EngineOptions {
                            delayed_name_removal,
                            ..options
                        },
                        &control,
                    )
                    .unwrap();
                let members = provider(page);
                let (answer, _, account) = collect_with_account(&query, &members, request);
                let rows: Vec<_> = answer
                    .series
                    .iter()
                    .map(|series| {
                        let label = series.labels.0.last().expect("row label");
                        String::from_utf8(label.value.to_vec()).unwrap()
                    })
                    .collect();
                assert_eq!(rows, expected, "{expression}/{page}/{delayed_name_removal}");
                drop(answer);
                account.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn a_joined_row_stands_at_the_first_of_its_members_for_the_whole_query() {
    // The first and the third series become one row when the type is dropped. Expected values:
    // Prometheus v0.315.0 with its maps read in the order of insertion, which the engine defines.
    fn after<const SECONDS: i64>(index: usize) -> Sample {
        Sample {
            time_ms: (index as i64 + SECONDS) * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(1.0),
        }
    }
    let rows = [(true, "0"), (true, "1"), (false, "0"), (false, "2")];
    let earlier: [fn(usize) -> Sample; 4] = [after::<1>, after::<3>, after::<6>, after::<2>];
    // The first series has its points last, so before them the engine cannot know the place of the
    // joined row (class N11). It is right at the end.
    let later: [fn(usize) -> Sample; 4] = [after::<6>, after::<3>, after::<1>, after::<2>];
    let control = Control::default();
    let engine = Engine::default();
    for (operand, order) in [
        ("-last_over_time(m[1s])", ["0", "1", "2"]),
        (
            "-last_over_time((last_over_time(m[1s]))[1s:1s])",
            ["0", "1", "2"],
        ),
        (
            "-max by (__type__, z) (last_over_time(m[1s]))",
            ["0", "1", "2"],
        ),
        // These rows are placed when they are first seen.
        ("-(last_over_time(m[1s]) > 0)", ["0", "2", "1"]),
        (
            "label_join(-(last_over_time(m[1s]) > 0), 'y', '', 'x')",
            ["0", "2", "1"],
        ),
    ] {
        let whole = format!("last_over_time(({operand})[10s:1s])");
        // The joined row has a point at each step, so a choice between equal values keeps it.
        let ranked = format!("last_over_time((topk(1, {operand}))[10s:1s])");
        let nested =
            format!("last_over_time((topk(1, last_over_time(({operand})[1s:1s])))[10s:1s])");
        for (samples, expression, expected) in [
            (earlier, &whole, &order[..]),
            (earlier, &ranked, &["0"]),
            (earlier, &nested, &["0"]),
            (later, &whole, &order[..]),
        ] {
            for page in [1, 17] {
                let mut provider = FixtureProvider::new(5, page, 4);
                for (index, series) in provider.series.iter_mut().enumerate() {
                    let (typed, z) = rows[index];
                    let label = |name: &str, value: &str| (name.into(), value.into());
                    series.labels = vec![label("__name__", "m")];
                    series.labels.extend(typed.then(|| label("__type__", "c")));
                    series.labels.push(label("z", z));
                    series.source.sample = samples[index];
                }
                let options = EngineOptions {
                    delayed_name_removal: false,
                    ..Default::default()
                };
                let query = engine
                    .compile(expression.as_bytes(), options, &control)
                    .unwrap();
                let request = QueryRequest::Instant { time_ms: 10_000 };
                let (answer, _, account) = collect_with_account(&query, &provider, request);
                let found: Vec<_> = answer
                    .series
                    .iter()
                    .map(|series| {
                        let label = series.labels.0.last().expect("row label");
                        String::from_utf8(label.value.to_vec()).unwrap()
                    })
                    .collect();
                assert_eq!(found, expected, "{expression}/{page}");
                drop(answer);
                account.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn computed_windows_keep_fixed_and_offset_membership_on_the_prepared_grid() {
    let control = Control::default();
    let engine = Engine::default();
    for (expression, values, units) in [
        (
            "sum_over_time(counter_total[2s:1s] @ 3 offset 1s)",
            [3., 3., 3.],
            6,
        ),
        (
            "sum_over_time(counter_total[2s:1s] offset 1s)",
            [1., 3., 5.],
            5,
        ),
        (
            "quantile_over_time(scalar(q), counter_total[3s:1s] @ 3)",
            [1., 2., 3.],
            12,
        ),
        // q at 3s is 0.5. Three outputs each credit the median's three members and one scalar.
        (
            "quantile_over_time(scalar(q @ 3), counter_total[3s:1s] @ 3)",
            [2., 2., 2.],
            12,
        ),
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, 2);
        provider.filter_selectors = true;
        provider.series[1].labels[0].1 = b"q".to_vec();
        provider.series[1].source.sample = |i| Sample {
            time_ms: (i as i64 + 1) * 1000,
            start_time_ms: 0,
            value: SampleValue::Float((i as f64 - 1.) / 2.),
        };
        let (answer, cost) = collect(&query, &provider, range(2000, 4000, 1000));
        // The fixed sum always sees 1 and 2. The moving sums see [1], [1,2], [2,3].
        // The three quantiles use the same [1,2,3], with q from the request at 2s, 3s and 4s.
        assert_eq!(answer.series.len(), 1, "{expression}");
        let points: Vec<_> = (2..=4)
            .zip(values)
            .map(|(s, v): (i64, f64)| (s * 1000, v.to_bits()))
            .collect();
        assert_eq!(floats(&answer.series[0]), points, "{expression}");
        assert_eq!(
            cost.statistics.samples.total_queryable_samples, units,
            "{expression}"
        );
        drop((answer, query));
        cost.assert_memory_released();
    }
}

#[test]
fn subquery_quantile_warnings_use_the_inner_request_clock() {
    let control = Control::default();
    let engine = Engine::default();
    let query = engine
        .compile(
            b"avg_over_time((sum(histogram_quantile(time(), last_over_time(missing[2s]))))[4s:1s])",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let request = range(10_000, 14_000, 2_000);
    let (actual, observed) = collect(&query, &FixtureProvider::new(0, 1, 0), request);
    assert_eq!(actual.annotations.len(), 8);
    reference::check(&query, None, &actual, &observed);
    drop((actual, query));
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn computed_quantile_evaluates_vector_sourced_scalar_arithmetic_on_the_parent_tick() {
    let engine = Engine::default();
    let control = Control::default();
    for (expr, units) in [
        (
            "quantile_over_time(scalar(q) + 1, counter_total[3s:1s] @ 3)",
            12,
        ),
        (
            "quantile_over_time(scalar(q) + scalar(counter_total @ 1), counter_total[3s:1s] @ 3)",
            15,
        ),
        (
            "quantile_over_time(scalar(missing) + 1, missing[3s:1s] @ 3)",
            0,
        ),
        ("quantile_over_time(scalar(q) + 1, missing[3s:1s] @ 3)", 3),
    ] {
        let query = engine
            .compile(expr.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = binary_provider(3, 1, &[b"counter_total", b"q"]);
        provider.filter_selectors = true;
        provider.series[1].source.sample = |i| Sample {
            time_ms: (i as i64 + 1) * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(i as f64 / 2. - 1.),
        };
        let (answer, cost) = collect(&query, &provider, range(1000, 3000, 1000));
        if expr.contains("missing[") {
            assert!(answer.series.is_empty());
        } else {
            // q + 1 is 0, 0.5, 1. Their quantiles over [1,2,3] are 1, 2 and 3.
            assert_eq!(
                floats(&answer.series[0]),
                [
                    (1000, 1.0_f64.to_bits()),
                    (2000, 2.0_f64.to_bits()),
                    (3000, 3.0_f64.to_bits())
                ]
            );
        }
        assert_eq!(
            cost.statistics.samples.total_queryable_samples, units,
            "{expr}"
        );
        drop((answer, query));
        cost.assert_memory_released();
    }
}

#[test]
fn vector_sourced_scalar_uses_one_value_per_tick_for_maps_rules_and_windows() {
    fn parameter(index: usize) -> Sample {
        Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: SampleValue::Float(index as f64 / 2.0),
        }
    }
    let engine = Engine::default();
    let control = Control::default();
    for (expression, values, units) in [
        ("counter_total * scalar(arg)", [0., 1., 3.], 6),
        ("scalar(arg) * counter_total", [0., 1., 3.], 6),
        ("topk(scalar(counter_total), arg)", [0., 0.5, 1.], 6),
        (
            "quantile_over_time(scalar(arg), counter_total[3s] @ 3)",
            [1., 2., 3.],
            12,
        ),
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(3, 1, 2);
        provider.filter_selectors = true;
        provider.series[1].labels[0].1 = b"arg".to_vec();
        provider.series[1].source.sample = parameter;
        let (answer, cost) = collect(&query, &provider, range(1000, 3000, 1000));
        assert_eq!(answer.series.len(), 1, "{expression}");
        let expected: Vec<_> = (1..=3)
            .zip(values)
            .map(|(s, v): (i64, f64)| (s * 1000, v.to_bits()))
            .collect();
        assert_eq!(floats(&answer.series[0]), expected, "{expression}");
        // Each selector contributes three ticks. The fixed three-point window contributes nine memberships.
        assert_eq!(
            cost.statistics.samples.total_queryable_samples, units,
            "{expression}"
        );
        assert!(answer.annotations.is_empty());
        drop((answer, query));
        cost.assert_memory_released();
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn scalar_argument_faults_follow_the_written_operand_order() {
    let control = Control::default();
    for (expression, first) in [
        ("topk(scalar(arg), counter_total)", 1),
        (
            "topk(scalar(arg) + scalar(counter_total), counter_total)",
            1,
        ),
        ("topk(scalar(counter_total) + scalar(arg), arg)", 0),
        ("quantile_over_time(scalar(arg), counter_total[2s])", 1),
        ("scalar(arg) * counter_total", 1),
        ("counter_total * scalar(arg)", 0),
        ("quantile_over_time(scalar(arg), counter_total[2s:1s])", 0),
    ] {
        let mut provider = FixtureProvider::new(3, 1, 2);
        provider.filter_selectors = true;
        provider.series[1].labels[0].1 = b"arg".to_vec();
        for (index, member) in provider.series.iter_mut().enumerate() {
            member.source.counters = Default::default();
            member.source.fail_acquisition = Some(1);
            member.source.failure_message = Some(if index == 0 { b"body" } else { b"parameter" });
        }
        let query = Engine::default()
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut sink = Transaction::default();
        let report = query.execute_reported(
            &provider,
            QueryRequest::Instant { time_ms: 2000 },
            &control,
            &mut sink,
        );
        let expected: &[u8] = if first == 0 { b"body" } else { b"parameter" };
        assert!(
            matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(message)))) if &**message == expected),
            "{expression}: {:?}",
            report.result
        );
        assert_eq!(
            provider.series[1 - first]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed),
            0,
            "{expression}"
        );
        assert_eq!((sink.commits, sink.aborts), (0, 1));
        provider.assert_closed();
    }
}

#[test]
fn count_values_subquery_allocates_fixed_rings_on_first_appearance() {
    let control = Control::default();
    let engine = Engine::default();
    for modifier in ["", " @ 4"] {
        let expression =
            format!("avg_over_time((count_values(\"value\",counter_total{modifier}))[4s:1s])");
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let provider = FixtureProvider::new(8, 17, 1);
        let request = range(4000, 8000, 1000);
        let (answer, observations) = collect(&query, &provider, request);
        assert!(!answer.series.is_empty(), "{expression}");
        reference::check(&query, None, &answer, &observations);
        observations.assert_memory_released();
        provider.assert_closed();
    }

    let query = engine
        .compile(
            br#"avg_over_time((count_values by(__name__,value)("value",{job="worker"}))[4s:1s])"#,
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

fn grouped_clock_fixture(page_size: usize) -> FixtureProvider {
    fn point((time_ms, value): (i64, f64)) -> Sample {
        Sample {
            time_ms,
            start_time_ms: 0,
            value: SampleValue::Float(value),
        }
    }
    let mut provider = FixtureProvider::new(11, page_size, 2);
    provider.series[0].source.sample = |i| {
        point(
            [
                (1000, 2.),
                (2000, 4.),
                (3000, 4.),
                (4000, 8.),
                (6000, 7.),
                (7000, 8.),
                (8000, 16.),
                (9000, 14.),
                (10000, 28.),
                (11000, 100.),
                (12000, 200.),
            ][i],
        )
    };
    provider.series[1].source.count = 5;
    provider.series[1].source.sample = |i| {
        point(
            [
                (3000, 2.),
                (4000, 4.),
                (6000, f64::from_bits(STALE_NAN_BITS)),
                (7000, 2.),
                (8000, 4.),
            ][i],
        )
    };
    provider
}

#[test]
fn computed_range_checks_its_own_output_hash_after_grouping() {
    let control = Control::default();
    let engine = Engine::default();
    let request = range(2_000, 4_000, 1_000);
    for (expression, outer) in [
        ("sum by (a) (rate(counter_total[2s]))", false),
        (
            "avg_over_time((sum by (a) (rate(counter_total[2s])))[2s:1s])",
            true,
        ),
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = FixtureProvider::new(4, 1, 2);
        for (i, row) in provider.series.iter_mut().enumerate() {
            row.labels = vec![
                (b"__name__".to_vec(), b"counter_total".to_vec()),
                (
                    b"a".to_vec(),
                    crate::testing::test_storage::FULL_LABEL_HASH_COLLISION_VALUES[i].to_vec(),
                ),
                (b"z".to_vec(), vec![b'a' + i as u8]),
            ];
        }
        let (answer, cost) = collect(&query, &provider, request);
        assert!(answer.annotations.is_empty());
        assert_eq!(answer.series.len(), 2);
        for value in crate::testing::test_storage::FULL_LABEL_HASH_COLLISION_VALUES {
            let series = answer
                .series
                .iter()
                .find(|row| {
                    matches!(&row.labels.0[..], [label]
                if &*label.name == b"a" && &*label.value == value)
                })
                .expect("distinct group");
            assert_eq!(
                floats(series),
                [2000, 3000, 4000].map(|t| (t, 1f64.to_bits()))
            );
        }
        // At 1s the child rate has only one sample. The outer windows hold 1, 2 and 2 points per group.
        let logical = if outer { 2 * (1 + 2 + 2) } else { 2 * 3 * 2 };
        let samples = cost.statistics.samples;
        assert_eq!(
            (samples.total_queryable_samples, samples.samples_read),
            (logical, 8)
        );
        assert_eq!(cost.output_samples, 6);
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed),
            2
        );
        drop(answer);
        cost.assert_memory_released();
    }
}

#[test]
fn computed_window_ring_releases_only_produced_inner_ticks() {
    let control = Control::default();
    let engine = Engine::default();
    let query = engine
        .compile(
            b"sum_over_time(counter_total[50s:5s])",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let mut provider = FixtureProvider::new(2, 1, 1);
    provider.series[0].source.sample = |i| Sample {
        time_ms: i as i64 * 10_000,
        ..crate::testing::test_storage::counter(i)
    };
    let (answer, work) = collect(&query, &provider, range(-50_000, 70_000, 60_000));
    // At 10s the inner grid contributes 1, 1 and 2. At 70s ten inner ticks each contribute 2.
    assert_eq!(
        floats(&answer.series[0]),
        [(10_000, 4.0_f64.to_bits()), (70_000, 20.0_f64.to_bits())]
    );
    assert_eq!(work.statistics.samples.total_queryable_samples, 13);
    drop((answer, query));
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn computed_count_releases_inner_points_in_overlapping_and_disjoint_windows() {
    let control = Control::default();
    let engine = Engine::default();
    let query = engine
        .compile(
            b"count_over_time(counter_total[4s:1s])",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    // At 4s and 6s, the four-point windows share 3s and 4s. At 4s and 8s they
    // are disjoint. Both report eight logical memberships from one delivery per input.
    for (last, step) in [(6_000_i64, 2_000), (8_000, 4_000)] {
        let provider = FixtureProvider::new((last / 1_000) as usize, 1, 1);
        let (answer, work) = collect(&query, &provider, range(4_000, last, step));
        assert_eq!(
            floats(&answer.series[0]),
            [(4_000, 4.0_f64.to_bits()), (last, 4.0_f64.to_bits())]
        );
        assert_eq!(work.statistics.samples.total_queryable_samples, 8);
        assert_eq!(work.samples_fetched, (last / 1_000) as u64);
    }
    drop(query);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn computed_endpoints_and_transitions_feed_overlapping_windows() {
    let control = Control::default();
    let engine = Engine::default();
    let provider = FixtureProvider::new(6, 1, 1);
    // y=t has three rising transitions and no resets in each four-point window.
    for (function, first, second) in [
        ("first_over_time", 1.0_f64, 3.0_f64),
        ("last_over_time", 4.0, 6.0),
        ("changes", 3.0, 3.0),
        ("resets", 0.0, 0.0),
    ] {
        let expression = format!("{function}(counter_total[4s:1s])");
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let (answer, work) = collect(&query, &provider, range(4_000, 6_000, 2_000));
        assert_eq!(
            floats(&answer.series[0]),
            [(4_000, first.to_bits()), (6_000, second.to_bits())],
            "{function}"
        );
        assert_eq!(work.samples_fetched, 6);
        assert_eq!(work.statistics.samples.total_queryable_samples, 8);
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn computed_rates_fold_the_same_float_inputs_once() {
    let control = Control::default();
    let engine = Engine::default();
    let provider = FixtureProvider::new(6, 1, 1);
    // Each four-second window sees y=t across three elapsed seconds. The
    // extrapolation adds the missing leading second, including the zero at t=0.
    for (function, value) in [("rate", 1.0_f64), ("increase", 4.0), ("delta", 4.0)] {
        let expression = format!("{function}(counter_total[4s:1s])");
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let (answer, work) = collect(&query, &provider, range(4_000, 6_000, 2_000));
        assert_eq!(
            floats(&answer.series[0]),
            [(4_000, value.to_bits()), (6_000, value.to_bits())],
            "{function}"
        );
        assert_eq!(work.samples_fetched, 6);
        assert_eq!(work.statistics.samples.total_queryable_samples, 8);
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn header_instant_tails_fetch_every_physical_input_once() {
    let control = Control::default();
    let engine = Engine::default();
    let mut provider = FixtureProvider::new(6, 1, 1);
    provider.series[0].source.sample = |index| {
        let count = index as f64 + 1.0;
        Sample {
            value: SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                count,
                zero_count: count,
                ..Default::default()
            }),
            ..crate::testing::test_storage::counter(index)
        }
    };
    for (selector, fetched) in [("counter_total[4s]", 6), ("counter_total[4s] @ 4", 4)] {
        for function in ["irate", "idelta"] {
            let query = engine
                .compile(
                    format!("histogram_count({function}({selector}))").as_bytes(),
                    EngineOptions::default(),
                    &control,
                )
                .unwrap();
            let (answer, work) = collect(&query, &provider, range(4_000, 6_000, 2_000));
            let bits = 1.0_f64.to_bits(); // The newest two counts increase by one over one second.
            assert_eq!(floats(&answer.series[0]), [(4_000, bits), (6_000, bits)]);
            assert_eq!(work.samples_fetched, fetched, "{function} {selector}");
            assert_eq!(work.statistics.samples.total_queryable_samples, 8 * 11);
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn forward_native_rate_applies_resets_to_the_difference_in_order() {
    let control = Control::default();
    let engine = Engine::default();
    // In the first window (0 - 1e16) + 1e16 + 1 = 1. Adding the resets
    // together first would round away the 1. In the second window the first
    // pair replaces its predecessor with zero, then the reset adds 1 to 2.
    for source in ["counter_total[4s]", "counter_total[4s:1s]"] {
        let mut provider = FixtureProvider::new(5, 1, 1);
        provider.series[0].source.sample = |index| {
            let count = [1e16, 1e16, 1.0, 0.0, 2.0][index];
            Sample {
                value: SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                    count,
                    zero_count: count,
                    ..Default::default()
                }),
                ..crate::testing::test_storage::counter(index)
            }
        };
        let expression = format!("increase({source})");
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let (answer, work) = collect(&query, &provider, range(4_000, 5_000, 1_000));
        let points = &answer.series[0].points;
        assert_eq!(points.len(), 2);
        for (point, expected) in points.iter().zip([4.0_f64 / 3.0, 4.0]) {
            let OwnedValue::Histogram(histogram) = &point.value else {
                panic!("expected native increase");
            };
            assert_eq!(
                histogram.as_ref().count.to_bits(),
                expected.to_bits(),
                "{source}"
            );
        }
        assert_eq!(work.samples_fetched, 5);
        assert_eq!(work.statistics.samples.total_queryable_samples, 8 * 11);
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn computed_native_sum_and_average_keep_chronological_window_membership() {
    let control = Control::default();
    let engine = Engine::default();
    let mut provider = FixtureProvider::new(6, 1, 1);
    provider.series[0].source.sample = |index| {
        let count = index as f64 + 1.0;
        Sample {
            value: SampleValue::FloatHistogram(crate::histogram::FloatHistogram {
                count,
                zero_count: count,
                ..Default::default()
            }),
            ..crate::testing::test_storage::counter(index)
        }
    };
    for (function, first, second) in [
        ("sum_over_time", 10.0_f64, 18.0_f64),
        ("avg_over_time", 2.5, 4.5),
    ] {
        let expression = format!("histogram_count({function}(counter_total[4s:1s]))");
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let (answer, work) = collect(&query, &provider, range(4_000, 6_000, 2_000));
        // The two native populations have counts 1..=4 and 3..=6.
        assert_eq!(
            floats(&answer.series[0]),
            [(4_000, first.to_bits()), (6_000, second.to_bits())],
            "{function}"
        );
        assert_eq!(work.samples_fetched, 6);
        // Each bucket-free histogram contributes eleven logical sample units.
        assert_eq!(work.statistics.samples.total_queryable_samples, 8 * 11);
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn computed_count_sample_peak_is_independent_of_inner_history() {
    let control = Control::default();
    let engine = Engine::default();
    let peaks = [8, 128].map(|width| {
        let expression = format!("count_over_time(counter_total[{width}s:1s])");
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let provider = FixtureProvider::new(width, 1, 1);
        let tick = width as i64 * 1_000;
        let (answer, work) = collect(&query, &provider, QueryRequest::Instant { time_ms: tick });
        assert_eq!(
            floats(&answer.series[0]),
            [(tick, (width as f64).to_bits())]
        );
        assert_eq!(
            work.statistics.samples.total_queryable_samples,
            width as u64
        );
        assert_eq!(work.samples_fetched, width as u64);
        work.statistics.samples.peak_samples
    });
    // With one series and one outer tick the child publishes one value at a time.
    // The accumulator holds only counts, so the 120 extra inner ticks own no extra samples.
    assert_eq!(peaks[0], peaks[1]);
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn invariant_computed_count_uses_one_inner_window_for_all_request_ticks() {
    let control = Control::default();
    let engine = Engine::default();
    let query = engine
        .compile(
            b"count_over_time(counter_total[4s:1s] @ 4)",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let provider = FixtureProvider::new(4, 1, 1);
    let (answer, work) = collect(&query, &provider, range(6_000, 10_000, 2_000));
    // The fixed source members at 1s through 4s contribute to each of three outputs.
    assert_eq!(
        floats(&answer.series[0]),
        [
            (6_000, 4.0_f64.to_bits()),
            (8_000, 4.0_f64.to_bits()),
            (10_000, 4.0_f64.to_bits())
        ]
    );
    assert_eq!(work.statistics.samples.total_queryable_samples, 12);
    assert_eq!(work.samples_fetched, 4);
    drop((answer, query));
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn computed_predict_keeps_request_origin_while_releasing_offset_inner_points() {
    let control = Control::default();
    let engine = Engine::default();
    let query = engine
        .compile(
            b"predict_linear(counter_total[4s:1s] offset 1s, 2)",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let provider = FixtureProvider::new(6, 1, 1);
    let (answer, work) = collect(&query, &provider, range(5_000, 7_000, 2_000));
    // The source windows end at 4s and 6s. The source values are y=t in seconds,
    // so the request clocks of 5s and 7s predict 7 and 9 at a two-second horizon.
    assert_eq!(
        floats(&answer.series[0]),
        [(5_000, 7.0_f64.to_bits()), (7_000, 9.0_f64.to_bits())]
    );
    assert_eq!(work.statistics.samples.total_queryable_samples, 8);
    assert_eq!(work.samples_fetched, 6);
    drop((answer, query));
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn computed_ring_replays_both_typed_lanes_from_one_fixed_slot() {
    use crate::eval::series::{TickLanes, Vector};
    use crate::model::result::OwnedHistogram;
    let account = EngineAccounting::default().query();
    let control = Control::default();
    let mut row = crate::eval::series::Row::new(&control, &account);
    let bounds = TimeBounds {
        start_ms: 0,
        end_ms: 1_000,
    };
    let float = || {
        (
            200,
            TickLanes::single(crate::base::statistics::ValueParts::new(
                OwnedValue::Float(-0.0),
                &account,
            )),
        )
    };
    let histogram = || {
        (
            300,
            TickLanes::Histogram(OwnedHistogram::new(
                crate::histogram::FloatHistogram::default(),
                AllocationContext::new(&account, MemoryKind::Workspace),
            )),
        )
    };
    for pair in [(float(), float()), (histogram(), histogram())] {
        assert!(matches!(
            TickLanes::pair(pair.0, pair.1),
            Err(ExecutionError::Evaluation(EvaluationError::Invalid(
                crate::histogram::call::DUPLICATE_LABELSET
            )))
        ));
    }
    let hist_weight = crate::base::statistics::weight(SampleValueRef::FloatHistogram(
        crate::histogram::FloatHistogram::default().as_ref(),
    ));
    for float_first in [true, false] {
        let mut reader = crate::eval::series::direct_values(bounds, 1, &account).unwrap();
        let (hist_start, lanes) = if float_first {
            TickLanes::pair(float(), histogram())
        } else {
            TickLanes::pair(histogram(), float())
        }
        .unwrap();
        reader
            .produce(1_000, hist_start, Some(lanes), &mut row)
            .unwrap();
        // Both the owned values and their participation in the ring are charged.
        assert_eq!(account.current_samples(), 2 * (1 + hist_weight));
        for matrix_end in [1_000, 1_500] {
            let mut observed = Vec::new();
            reader
                .window_row(0, matrix_end, &mut row, &mut |point| {
                    let sample = point.sample;
                    let bits = match sample.value {
                        SampleValueRef::Float(value) => Some(value.to_bits()),
                        SampleValueRef::FloatHistogram(_) => None,
                        _ => panic!("unexpected integer histogram"),
                    };
                    observed.push((sample.time_ms, sample.start_time_ms, bits));
                    Ok(ControlFlow::Continue(()))
                })
                .unwrap();
            let float_lane = (1_000, 200, Some((-0.0f64).to_bits()));
            assert_eq!(observed[0], float_lane);
            if matrix_end == 1_000 {
                assert_eq!(observed.len(), 1);
            } else {
                // Acquisition ends at 1000, interior to the requested matrix.
                assert_eq!(&observed[1..], &[(1_000, 300, None)]);
            }
        }
        reader.release(1_001, &mut row).unwrap();
        assert_eq!(account.current_samples(), 0);
        drop(reader);
        account.snapshot().assert_memory_released();
    }
}

#[test]
fn disjoint_subquery_ring_rejects_a_sixth_unreleased_point() {
    let grid = Grid {
        start_ms: 0,
        end_ms: 120_000,
        interval_ms: 60_000,
    };
    let (schedule, _) = window_schedule(grid, 5_000_000_000, 0).unwrap();
    let capacity = computed_ring_capacity(schedule.width, 1_000).unwrap();
    let account = EngineAccounting::default().query();
    let control = Control::default();
    let mut row = crate::eval::series::Row::new(&control, &account);
    let bounds = TimeBounds {
        start_ms: 0,
        end_ms: 6_000,
    };
    let mut input = crate::eval::series::direct_values(bounds, capacity, &account).unwrap();
    let point = || {
        Some(crate::base::statistics::ValueParts::new(
            OwnedValue::Float(1.0),
            &account,
        ))
    };
    // Exactly five integer-second points can coexist in (T-5s,T].
    for second in 1..=5 {
        input
            .produce(
                second * 1_000,
                0,
                point().map(crate::eval::series::TickLanes::single),
                &mut row,
            )
            .unwrap();
    }
    assert!(matches!(
        input.produce(
            6_000,
            0,
            point().map(crate::eval::series::TickLanes::single),
            &mut row
        ),
        Err(ExecutionError::Internal)
    ));
    drop(input);
    account.snapshot().assert_memory_released();
}

#[test]
fn subquery_ring_covers_a_fractional_window_across_the_epoch() {
    let control = Control::default();
    let engine = Engine::default();
    let query = engine
        .compile(
            b"sum_over_time(counter_total[2500ms:1s])",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let mut provider = FixtureProvider::new(8, 1, 1);
    provider.series[0].source.sample = |index| Sample {
        time_ms: (index as i64 - 6) * 1_000,
        start_time_ms: 0,
        value: SampleValue::Float(1.0),
    };
    let (answer, work) = collect(&query, &provider, range(-3_000, 1_000, 500));
    // The open 2.5-second window holds three whole seconds at integer ends and two at half seconds.
    assert_eq!(answer.series.len(), 1);
    assert!(
        floats(&answer.series[0])
            .into_iter()
            .eq([3.0_f64, 2.0, 3.0, 2.0, 3.0, 2.0, 3.0, 2.0, 3.0]
                .into_iter()
                .enumerate()
                .map(|(i, v)| (-3_000 + i as i64 * 500, v.to_bits())))
    );
    assert_eq!(work.statistics.samples.total_queryable_samples, 23);
    drop((answer, query));
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn disjoint_subquery_releases_gap_ticks_before_each_five_second_window() {
    let control = Control::default();
    let engine = Engine::default();
    let query = engine
        .compile(
            b"sum_over_time(m[5s:1s])",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let mut provider = binary_provider(2, 1, &[b"m"]);
    provider.series[0].source.sample = |index| Sample {
        time_ms: index as i64 * 10_000,
        ..crate::testing::test_storage::counter(index)
    };
    let (answer, work) = collect(&query, &provider, range(0, 120_000, 60_000));
    // At 0 only the first sample exists. Each later (T-5s,T] has five lookups of 2.
    assert_eq!(
        floats(&answer.series[0]),
        [
            (0, 1.0_f64.to_bits()),
            (60_000, 10.0_f64.to_bits()),
            (120_000, 10.0_f64.to_bits())
        ]
    );
    assert_eq!(work.statistics.samples.total_queryable_samples, 11);
    drop((answer, query));
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn computed_window_histogram_hints_describe_the_sampled_subquery() {
    use crate::histogram::{COUNTER_RESET, FloatHistogram, GAUGE, NOT_RESET, UNKNOWN_RESET};
    fn counter_histogram(index: usize) -> Sample {
        let (time_ms, count, reset_hint) = [
            (3000, 109.0, UNKNOWN_RESET),
            (5000, 3.0, COUNTER_RESET),
            (6000, 6.0, NOT_RESET),
            (9000, 15.0, NOT_RESET),
        ][index];
        Sample {
            time_ms,
            start_time_ms: 0,
            value: SampleValue::FloatHistogram(FloatHistogram {
                count,
                zero_count: count,
                sum: 0.0,
                reset_hint,
                ..Default::default()
            }),
        }
    }
    let engine = Engine::default();
    let control = Control::default();
    let mut provider = FixtureProvider::new(4, 1, 1);
    provider.series[0].source.sample = counter_histogram;
    let query = engine
        .compile(
            b"increase(counter_total[10s:3s])",
            EngineOptions::default(),
            &control,
        )
        .unwrap();
    let (answer, _) = collect(&query, &provider, QueryRequest::Instant { time_ms: 10_000 });
    // The subquery selects 109, 6, 15 and misses the raw reset at 5s. The corrected increase is 15 * (10/6).
    let OwnedValue::Histogram(value) = &answer.series[0].points[0].value else {
        panic!("native increase")
    };
    assert_eq!(value.as_ref().count, 25.0);
    drop((answer, query));
    fn with_hint<const H: u8>(i: usize) -> Sample {
        let mut sample = counter_histogram(0);
        sample.time_ms = 1000 * (i as i64 + 1);
        let SampleValue::FloatHistogram(h) = &mut sample.value else {
            unreachable!()
        };
        h.reset_hint = H;
        sample
    }
    let fixtures: [(fn(usize) -> Sample, u8, u8); 4] = [
        (with_hint::<COUNTER_RESET>, COUNTER_RESET, UNKNOWN_RESET),
        (with_hint::<NOT_RESET>, NOT_RESET, UNKNOWN_RESET),
        (with_hint::<UNKNOWN_RESET>, UNKNOWN_RESET, UNKNOWN_RESET),
        (with_hint::<GAUGE>, GAUGE, GAUGE),
    ];
    for (sample, bare, consumed) in fixtures {
        let mut provider = FixtureProvider::new(1, 1, 1);
        provider.series[0].source.sample = sample;
        for (expr, expected) in [
            ("counter_total[1s:1s]", bare),
            ("last_over_time(counter_total[1s:1s])", consumed),
        ] {
            let query = engine
                .compile(expr.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let (answer, _) = collect(&query, &provider, QueryRequest::Instant { time_ms: 1000 });
            let OwnedValue::Histogram(value) = &answer.series[0].points[0].value else {
                panic!("native subquery")
            };
            assert_eq!(value.as_ref().reset_hint, expected, "{expr}");
        }
    }
    engine.accounting.snapshot().assert_memory_released();
}

#[test]
fn computed_groups_follow_the_subquery_clock_and_count_outer_memberships() {
    let q = Engine::default()
        .compile(
            b"avg_over_time((sum by (job) (rate(counter_total[2s])))[4s:2s])",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    // Only the child has a tick at six seconds, and neither input has a productive rate there.
    let points = [
        (5000, 4.0f64.to_bits()),
        (8000, 10.0f64.to_bits()),
        (11000, 12.0f64.to_bits()),
    ];
    for (first, want, total, present) in [(5000, &points[..], 5, 13), (8000, &points[1..], 3, 7)] {
        let request = range(first, 12000, 3000);
        for size in [1, 2, 1024] {
            let p = grouped_clock_fixture(size);
            let (answer, stats) = collect(&q, &p, request);
            assert_eq!(answer.series.len(), 1);
            assert_eq!(floats(&answer.series[0]), want);
            assert_eq!(stats.statistics.samples.total_queryable_samples, total);
            assert_eq!(stats.statistics.samples.samples_read, present);
            let counts = &p.series[0].source.counters;
            assert_eq!(counts.opened.load(Ordering::Relaxed), 2);
            stats.assert_memory_released();
        }
    }
    let p = grouped_clock_fixture(1);
    let control = Control::default();
    let mut sink = Transaction {
        cancel_on_chunk: Some(control.cancellation.clone()),
        ..Default::default()
    };
    let report = q.execute_reported(&p, range(5000, 12000, 3000), &control, &mut sink);
    assert!(report.result.is_err());
    assert_eq!((sink.commits, sink.aborts, sink.points), (0, 1, 1));
    p.assert_closed();
}

#[test]
fn extending_the_subquery_clock_keeps_the_same_live_workspace() {
    let q = Engine::default()
        .compile(
            b"avg_over_time((sum by (job) (rate(counter_total[60s])))[60s:10s])",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    let mut peaks = Vec::new();
    for end in [900_000, 5_400_000] {
        let p = FixtureProvider::new(5_500, 17, 3);
        let mut sink = Transaction::default();
        let report = q.execute_reported(
            &p,
            range(600_000, end, 15_000),
            &Control::default(),
            &mut sink,
        );
        report.result.unwrap();
        assert_eq!(sink.points, ((end - 600_000) / 15_000 + 1) as usize);
        assert_eq!(
            p.series[0].source.counters.opened.load(Ordering::Relaxed),
            3
        );
        peaks.push((
            report.observations.statistics.samples.peak_samples,
            report.observations.memory[MemoryKind::Workspace as usize].peak,
        ));
        report.observations.assert_memory_released();
        p.assert_closed();
    }
    assert_eq!(peaks[0], peaks[1]);
}

#[test]
fn a_final_point_is_delivered_after_the_stored_cursor_closes() {
    let p = FixtureProvider::new(12, 1, 1);
    let q = Engine::default()
        .compile(
            b"rate(counter_total[4s])",
            EngineOptions::default(),
            &Control::default(),
        )
        .unwrap();
    let mut sink = Transaction {
        require_closed: Some(p.series[0].source.counters.clone()),
        ..Default::default()
    };
    let report = q.execute_reported(&p, range(8000, 8000, 1000), &Control::default(), &mut sink);
    report.result.unwrap();
    assert_eq!((sink.points, sink.commits, sink.aborts), (1, 1, 0));
    p.assert_closed();
}

#[test]
fn subquery_producers_without_matched_rows_contribute_no_outer_memberships() {
    let engine = Engine::default();
    let control = Control::default();
    for (expression, duplicate) in [
        ("sum_over_time((lhs + on(instance) rhs)[2s:1s])", false),
        ("count_over_time((lhs > on(job) rhs)[2s:1s])", true),
    ] {
        let query = engine
            .compile(expression.as_bytes(), EngineOptions::default(), &control)
            .unwrap();
        let mut provider = binary_provider(2, 1, &[b"lhs", b"lhs", b"rhs"]);
        provider.filter_selectors = true;
        let mut sink = Transaction::default();
        let report = query.execute_reported(
            &provider,
            QueryRequest::Instant { time_ms: 2000 },
            &control,
            &mut sink,
        );
        if duplicate {
            assert!(matches!(
                report.result,
                Err(ExecutionError::Evaluation(EvaluationError::Invalid(
                    "multiple matches for labels: many-to-one matching must be explicit (group_left/group_right)"
                )))
            ));
        } else {
            report.result.unwrap();
        }
        // Instance keys are disjoint, or matching by job fails before a matrix member exists.
        assert_eq!(
            report
                .observations
                .statistics
                .samples
                .total_queryable_samples,
            0
        );
        assert_eq!(
            (sink.points, sink.commits, sink.aborts),
            (0, usize::from(!duplicate), usize::from(duplicate))
        );
        provider.assert_closed();
    }
    engine.accounting.snapshot().assert_memory_released();
}
