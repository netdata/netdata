// SPDX-License-Identifier: GPL-3.0-or-later
//! Rows that borrow the labels of their series: results, label work and failures.
use super::*;

fn native_mapped_group_provider(page: usize, groups: usize) -> FixtureProvider {
    native_group_provider::<false>(page, groups)
}

fn native_variance_group_provider(page: usize, groups: usize) -> FixtureProvider {
    native_group_provider::<true>(page, groups)
}

fn native_group_field_expected(function: &str, average: bool, group: usize, time: f64) -> f64 {
    let factor = if group.is_multiple_of(2) { 1.0 } else { 2.0 };
    let divisor = if average { 2.0 } else { 1.0 };
    match function {
        "histogram_sum" => factor * 14.0 * time * time / divisor,
        "histogram_count" => 4.0 * time / divisor,
        "histogram_avg" => factor * 3.5 * time,
        "histogram_stdvar" => {
            let distance = 2.0 - factor * 3.5 * time;
            distance * distance
        }
        "histogram_stddev" => (2.0 - factor * 3.5 * time).abs(),
        _ => panic!("unknown native field map"),
    }
}

#[test]
fn native_group_maps_check_complete_results_before_bounded_source_reads() {
    let mut growth = Vec::new();
    for function in [
        "histogram_sum",
        "histogram_count",
        "histogram_avg",
        "histogram_stdvar",
        "histogram_stddev",
    ] {
        for operator in ["sum", "avg"] {
            for delayed in [false, true] {
                for page in [1, 17, 1024] {
                    for groups in [2_usize, 4, 8, 16] {
                        let variance = function.starts_with("histogram_std");
                        let provider = if variance {
                            native_variance_group_provider(page, groups)
                        } else {
                            native_mapped_group_provider(page, groups)
                        };
                        let engine = Engine::default();
                        let control = Control::default();
                        let expression =
                            format!("{function}({operator} by(instance)(counter_total))");
                        let query = engine
                            .compile(expression.as_bytes(), options(delayed), &control)
                            .unwrap();
                        let report = query.collect_reported(
                            &provider,
                            QueryRequest::Range {
                                start_ms: 3000,
                                end_ms: 5000,
                                step_ms: 1000,
                            },
                            &control,
                        );
                        let result = report.result.as_ref().unwrap();
                        assert!(report.annotations.is_empty());
                        assert_eq!(result.series.len(), groups);
                        for (group, row) in result.series.iter().enumerate() {
                            assert_eq!(row.labels.0.len(), 1);
                            assert_eq!(&*row.labels.0[0].name, b"instance");
                            assert_eq!(&*row.labels.0[0].value, format!("g{group:04}").as_bytes());
                            assert_eq!(row.points.len(), 3);
                            for (tick, point) in row.points.iter().enumerate() {
                                let time = (tick + 3) as f64;
                                assert_eq!(point.time_ms, (tick as i64 + 3) * 1000);
                                assert_eq!(
                                    float_bits(point),
                                    native_group_field_expected(
                                        function,
                                        operator == "avg",
                                        group,
                                        time
                                    )
                                    .to_bits()
                                );
                            }
                        }
                        assert_eq!(report.observations.output_samples, (3 * groups) as u64);
                        assert_eq!(
                            report
                                .observations
                                .statistics
                                .samples
                                .total_queryable_samples,
                            (if variance { 78 } else { 66 } * groups) as u64
                        );
                        assert_eq!(
                            report.observations.memory[MemoryKind::Workspace as usize].current,
                            0
                        );
                        provider.assert_closed();
                        growth.push(report.observations.samples_fetched);
                        drop((report, query));
                        engine.accounting.snapshot().assert_memory_released();
                    }
                }
            }
        }
    }
    // Complete values and ownership precede the read-growth assertion.
    assert!(
        growth.chunks_exact(4).all(|group| group[3] <= 3 * group[2]),
        "native field maps must avoid unrelated group rereads: {growth:?}"
    );
}

#[test]
fn aggregate_label_borrows_outlive_machines_and_materialize_at_descriptor_boundaries() {
    for (expression, expected_labels, value_factor) in [
        ("abs(sum by(instance)(counter_total))", 1, 1.0),
        ("topk(2,sum by(instance)(counter_total))", 1, 1.0),
        ("bottomk(2,sum by(instance)(counter_total))", 1, 1.0),
        ("abs(topk(2,sum by(instance)(counter_total)))", 1, 1.0),
        (
            "label_join(topk(2,sum by(instance)(counter_total)), \"row\", \"/\", \"instance\")",
            2,
            1.0,
        ),
        (
            "label_join(abs(sum by(instance)(counter_total)), \"row\", \"/\", \"instance\")",
            2,
            1.0,
        ),
        (
            "sum by(instance)(counter_total) + on(instance) sum by(instance)(counter_total)",
            1,
            2.0,
        ),
        (
            "sum by(instance)(counter_total) or sum by(instance)(counter_total)",
            1,
            1.0,
        ),
        ("quantile by(instance)(0.5,counter_total)", 1, 0.5),
        ("abs(quantile by(instance)(0.5,counter_total))", 1, 0.5),
        (
            "label_join(quantile by(instance)(0.5,counter_total), \"row\", \"/\", \"instance\")",
            2,
            0.5,
        ),
    ] {
        for delayed in [false, true] {
            for page in [1, 17, 1024] {
                let (collected, retained) = {
                    let input = mapped_group_provider(page, 2);
                    let engine = Engine::default();
                    let control = Control::default();
                    let query = engine
                        .compile(expression.as_bytes(), options(delayed), &control)
                        .unwrap();
                    let request = QueryRequest::Range {
                        start_ms: 1000,
                        end_ms: 2000,
                        step_ms: 1000,
                    };
                    let (result, _) = query.collect(&input, request, &control).unwrap();
                    input.assert_closed();
                    (result, engine.accounting.clone())
                };
                assert_eq!(collected.series.len(), 2);
                for (group, row) in collected.series.iter().enumerate() {
                    assert_eq!(
                        row.labels.0[0].value.as_ref(),
                        format!("g{group:04}").as_bytes()
                    );
                    assert_eq!(row.labels.0.len(), expected_labels);
                    if expected_labels == 2 {
                        assert_eq!(row.labels.0[1].name.as_ref(), b"row");
                        assert_eq!(row.labels.0[1].value, row.labels.0[0].value);
                    }
                    assert_eq!(row.points.len(), 2);
                    for (tick, point) in row.points.iter().enumerate() {
                        assert_eq!(point.time_ms, (tick as i64 + 1) * 1000);
                        assert_eq!(
                            float_bits(point),
                            (value_factor * 2.0 * (group + 1) as f64 * (tick + 1) as f64).to_bits()
                        );
                    }
                }
                drop(collected);
                retained.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn projected_groups_check_complete_results_before_bounded_source_reads() {
    let mut scaling = Vec::new();
    let mut complete = 0;
    for delayed in [false, true] {
        for page in [1, 17, 1024] {
            for window in [false, true] {
                let body = if window {
                    "rate(counter_total[3s])"
                } else {
                    "counter_total"
                };
                let aggregate = format!("sum by(instance)({body})");
                let join = format!("label_join({aggregate},\"row\",\"/\",\"instance\")");
                let replace =
                    format!("label_replace({aggregate},\"row\",\"$1\",\"instance\",\"(.*)\")");
                let expressions = [
                    join.clone(),
                    replace.clone(),
                    format!("abs({join})"),
                    format!("label_join({replace},\"alias\",\"/\",\"instance\")"),
                ];
                for (request_index, request) in [
                    QueryRequest::Instant { time_ms: 3000 },
                    QueryRequest::Range {
                        start_ms: 3000,
                        end_ms: 3000,
                        step_ms: 1000,
                    },
                    QueryRequest::Range {
                        start_ms: 3000,
                        end_ms: 5000,
                        step_ms: 1000,
                    },
                ]
                .into_iter()
                .enumerate()
                {
                    for (shape, expression) in expressions.iter().enumerate() {
                        let mut reads = Vec::new();
                        for groups in [2, 4, 8, 16] {
                            let provider = mapped_group_provider(page, groups);
                            let engine = Engine::default();
                            let control = Control::default();
                            let query = engine
                                .compile(expression.as_bytes(), options(delayed), &control)
                                .unwrap();
                            let report = query.collect_reported(&provider, request, &control);
                            let result = report.result.as_ref().unwrap();
                            assert!(report.annotations.is_empty());
                            assert_eq!(result.series.len(), groups);
                            let points = if request_index == 2 { 3 } else { 1 };
                            let mut seen = vec![false; groups];
                            for (position, row) in result.series.iter().enumerate() {
                                let instance = row
                                    .labels
                                    .0
                                    .iter()
                                    .find(|label| &*label.name == b"instance")
                                    .unwrap();
                                let group = std::str::from_utf8(&instance.value).unwrap()[1..]
                                    .parse::<usize>()
                                    .unwrap();
                                assert!(group < groups && !seen[group]);
                                seen[group] = true;
                                if request_index != 0 {
                                    assert_eq!(group, position);
                                }
                                assert_eq!(row.labels.0.len(), if shape == 3 { 3 } else { 2 });
                                let expected = format!("g{group:04}");
                                for label in &*row.labels.0 {
                                    assert!(matches!(
                                        &*label.name,
                                        b"instance" | b"row" | b"alias"
                                    ));
                                    assert_eq!(&*label.value, expected.as_bytes());
                                }
                                assert_eq!(row.points.len(), points);
                                for (tick, point) in row.points.iter().enumerate() {
                                    assert_eq!(point.time_ms, (tick as i64 + 3) * 1000);
                                    let scale = if group % 2 == 0 { 2.0 } else { 4.0 };
                                    let expected = if window {
                                        scale
                                    } else {
                                        scale * (tick + 3) as f64
                                    };
                                    assert_eq!(float_bits(point), expected.to_bits());
                                }
                            }
                            assert!(seen.into_iter().all(|present| present));
                            assert_eq!(
                                report.observations.output_samples,
                                (points * groups) as u64
                            );
                            assert_eq!(
                                report.observations.memory[MemoryKind::Workspace as usize].current,
                                0
                            );
                            reads.push(report.observations.samples_fetched);
                            provider.assert_closed();
                            drop((report, query));
                            engine.accounting.snapshot().assert_memory_released();
                            complete += 1;
                        }
                        scaling.push((delayed, page, window, request_index, shape, reads));
                    }
                }
            }
        }
    }
    assert_eq!(complete, 576);
    // Check growth only after every full numerical and ownership outcome has passed.
    for (delayed, page, window, request, shape, reads) in scaling {
        if !window {
            assert!(
                reads[3] <= reads[2] * 3,
                "quadratic projection reads: delayed={delayed} page={page} request={request} shape={shape} reads={reads:?}"
            );
        }
    }
}

#[test]
fn mapped_ranges_keep_nested_map_materialization_on_the_owned_path() {
    for function in [
        "rate",
        "increase",
        "delta",
        "irate",
        "idelta",
        "sum_over_time",
        "avg_over_time",
        "min_over_time",
        "max_over_time",
        "count_over_time",
        "present_over_time",
        "stdvar_over_time",
        "stddev_over_time",
    ] {
        for aggregate in [false, true] {
            let child = format!("abs(abs({function}(counter_total[3s])))");
            let expression = if aggregate {
                format!("sum by(instance)({child})")
            } else {
                child
            };
            for page in [1, 17, 1024] {
                for delayed in [false, true] {
                    let mut provider = mapped_group_provider(page, 2);
                    for row in &mut provider.series {
                        row.labels.extend([
                            (b"__type__".to_vec(), b"counter".to_vec()),
                            (b"__unit__".to_vec(), b"raw".to_vec()),
                        ]);
                        row.labels.sort_by(|left, right| left.0.cmp(&right.0));
                    }
                    let engine = Engine::default();
                    let control = Control::default();
                    let query = engine
                        .compile(expression.as_bytes(), options(delayed), &control)
                        .unwrap();
                    let report = query.collect_reported(
                        &provider,
                        QueryRequest::Range {
                            start_ms: 3000,
                            end_ms: 5000,
                            step_ms: 1000,
                        },
                        &control,
                    );
                    assert_eq!(
                        report.result.as_ref().unwrap().series.len(),
                        if aggregate { 2 } else { 4 }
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
fn mapped_ranges_borrow_complete_labels_with_child_metadata_projection() {
    let mut pairs = 0;
    for function in [
        "rate",
        "increase",
        "delta",
        "irate",
        "idelta",
        "sum_over_time",
        "avg_over_time",
    ] {
        for shape in 0..8 {
            let child = format!("{function}(counter_total[3s])");
            let threshold = match function {
                "sum_over_time" => 9.0,
                "avg_over_time" => 3.0,
                "increase" | "delta" => 4.5,
                _ => 1.5,
            };
            let parameter = format!("scalar(vector({threshold}))");
            let expression = match shape {
                0 => format!("{child}/3"),
                1 => format!("3/{child}"),
                2 => format!("abs({child})"),
                3 => format!("ceil({child})"),
                4 => format!("{child}>{parameter}"),
                5 => format!("{child}>bool {parameter}"),
                6 => format!("{parameter}<{child}"),
                _ => format!("{parameter}<bool {child}"),
            };
            for delayed in [false, true] {
                for page in [1, 17, 1024] {
                    let mut provider = mapped_group_provider(page, 2);
                    for row in &mut provider.series {
                        row.labels.extend([
                            (b"__type__".to_vec(), b"counter".to_vec()),
                            (b"__unit__".to_vec(), b"KiB".to_vec()),
                        ]);
                        row.labels.sort_by(|left, right| left.0.cmp(&right.0));
                    }
                    let engine = Engine::default();
                    let control = Control::default();
                    let query = engine
                        .compile(expression.as_bytes(), options(delayed), &control)
                        .unwrap();
                    let report = query.collect_reported(
                        &provider,
                        QueryRequest::Range {
                            start_ms: 3000,
                            end_ms: 5000,
                            step_ms: 1000,
                        },
                        &control,
                    );
                    let result = report.result.as_ref().unwrap();
                    assert!(report.annotations.is_empty());
                    assert_eq!(
                        result.series.len(),
                        if matches!(shape, 4 | 6)
                            && !matches!(function, "sum_over_time" | "avg_over_time")
                        {
                            2
                        } else {
                            4
                        }
                    );
                    for row in &*result.series {
                        let labels = row
                            .labels
                            .0
                            .iter()
                            .map(|label| (&*label.name, &*label.value))
                            .collect::<Vec<_>>();
                        assert_eq!(
                            labels.iter().map(|(key, _)| *key).collect::<Vec<_>>(),
                            [b"instance".as_slice(), b"member".as_slice()]
                        );
                        assert!(matches!(labels[0].1, b"g0000" | b"g0001"));
                        assert!(matches!(labels[1].1, b"0" | b"1"));
                        let scale = if labels[0].1 == b"g0000" { 1.0 } else { 2.0 };
                        let expected = (3..=5)
                            .filter_map(|time| {
                                let value = scale
                                    * match function {
                                        "sum_over_time" => (time - 1) as f64 * 3.0,
                                        "avg_over_time" => (time - 1) as f64,
                                        "increase" | "delta" => 3.0,
                                        _ => 1.0,
                                    };
                                if matches!(shape, 4 | 6) && value <= threshold {
                                    return None;
                                }
                                let mapped: f64 = match shape {
                                    0 => value / 3.0,
                                    1 => 3.0 / value,
                                    5 | 7 => f64::from(value > threshold),
                                    _ => value,
                                };
                                Some((time * 1000, mapped.to_bits()))
                            })
                            .collect::<Vec<_>>();
                        assert_eq!(
                            row.points
                                .iter()
                                .map(|point| (point.time_ms, float_bits(point)))
                                .collect::<Vec<_>>(),
                            expected
                        );
                    }
                    provider.assert_closed();
                    drop((report, query));
                    engine.accounting.snapshot().assert_memory_released();
                    pairs += 1;
                }
            }
        }
    }
    assert_eq!(pairs, 336);
}

#[test]
fn mapped_reducers_borrow_labels_with_independent_values_and_membership() {
    let mut pairs = 0;
    for function in [
        "min_over_time",
        "max_over_time",
        "count_over_time",
        "present_over_time",
        "stdvar_over_time",
        "stddev_over_time",
    ] {
        for aggregate in [false, true] {
            for shape in 0..8 {
                let child = format!("{function}(counter_total[3s])");
                let threshold = match function {
                    "min_over_time" | "count_over_time" => 2.5,
                    "max_over_time" => 4.5,
                    "present_over_time" => 0.5,
                    "stdvar_over_time" => 1.5,
                    _ => 1.1,
                };
                let parameter = format!("scalar(vector({threshold}))");
                let mapped = match shape {
                    0 => format!("{child}/3"),
                    1 => format!("3/{child}"),
                    2 => format!("abs({child})"),
                    3 => format!("ceil({child})"),
                    4 => format!("{child}>{parameter}"),
                    5 => format!("{child}>bool {parameter}"),
                    6 => format!("{parameter}<{child}"),
                    _ => format!("{parameter}<bool {child}"),
                };
                let expression = if aggregate {
                    format!("sum by(instance)({mapped})")
                } else {
                    mapped
                };
                for delayed in [false, true] {
                    for page in [1, 17, 1024] {
                        let mut provider = mapped_group_provider(page, 2);
                        for row in &mut provider.series {
                            row.labels.extend([
                                (b"__type__".to_vec(), b"gauge".to_vec()),
                                (b"__unit__".to_vec(), b"KiB".to_vec()),
                            ]);
                            row.labels.sort_by(|a, b| a.0.cmp(&b.0));
                        }
                        let engine = Engine::default();
                        let control = Control::default();
                        let query = engine
                            .compile(expression.as_bytes(), options(delayed), &control)
                            .unwrap();
                        let report = query.collect_reported(
                            &provider,
                            QueryRequest::Range {
                                start_ms: 3000,
                                end_ms: 5000,
                                step_ms: 1000,
                            },
                            &control,
                        );
                        let result = report.result.as_ref().unwrap();
                        assert!(report.annotations.is_empty());
                        let mut expected = Vec::new();
                        for group in 0..2 {
                            let scale = (group + 1) as f64;
                            let points = (3..=5)
                                .filter_map(|time| {
                                    let value = match function {
                                        "min_over_time" => (time - 2) as f64 * scale,
                                        "max_over_time" => time as f64 * scale,
                                        "count_over_time" => 3.0,
                                        "present_over_time" => 1.0,
                                        "stdvar_over_time" => (2.0 / 3.0) * scale * scale,
                                        // Population deviation of three consecutive integers.
                                        _ => 0.816_496_580_927_726 * scale,
                                    };
                                    if matches!(shape, 4 | 6) && value <= threshold {
                                        return None;
                                    }
                                    let value = match shape {
                                        0 => value / 3.0,
                                        1 => 3.0 / value,
                                        3 => value.ceil(),
                                        5 | 7 => f64::from(value > threshold),
                                        _ => value,
                                    };
                                    Some((
                                        time * 1000,
                                        (if aggregate { value + value } else { value }).to_bits(),
                                    ))
                                })
                                .collect::<Vec<_>>();
                            if points.is_empty() {
                                continue;
                            }
                            for member in 0..if aggregate { 1 } else { 2 } {
                                let mut labels = vec![(
                                    b"instance".to_vec(),
                                    format!("g{group:04}").into_bytes(),
                                )];
                                if !aggregate {
                                    labels.push((
                                        b"member".to_vec(),
                                        member.to_string().into_bytes(),
                                    ));
                                }
                                expected.push((labels, points.clone()));
                            }
                        }
                        let mut actual = result
                            .series
                            .iter()
                            .map(|row| {
                                (
                                    row.labels
                                        .0
                                        .iter()
                                        .map(|l| (l.name.to_vec(), l.value.to_vec()))
                                        .collect::<Vec<_>>(),
                                    row.points
                                        .iter()
                                        .map(|p| (p.time_ms, float_bits(p)))
                                        .collect::<Vec<_>>(),
                                )
                            })
                            .collect::<Vec<_>>();
                        actual.sort();
                        expected.sort();
                        assert_eq!(
                            actual, expected,
                            "{expression} delayed={delayed} page={page}"
                        );
                        provider.assert_closed();
                        drop((report, query));
                        engine.accounting.snapshot().assert_memory_released();
                        pairs += 1;
                    }
                }
            }
        }
    }
    assert_eq!(pairs, 576);
}

#[test]
fn mapped_reducers_preserve_mixed_diagnostics_and_native_counts() {
    use crate::model::annotations::AnnotationKind;
    fn sample<const STATE: u8>(index: usize) -> crate::testing::samples::Sample {
        let mut point = native_range_sample(index % 3);
        point.time_ms = (index as i64 + 1) * 1000;
        point.start_time_ms = 0;
        if STATE != 2 && !(STATE == 1 && index % 3 == 1) {
            point.value = crate::testing::samples::SampleValue::Float(if STATE == 3 {
                f64::from_bits(0x7ff0_0000_0000_0002)
            } else {
                (index % 3 + 1) as f64
            });
        }
        point
    }
    for function in [
        "min_over_time",
        "max_over_time",
        "count_over_time",
        "present_over_time",
        "stdvar_over_time",
        "stddev_over_time",
    ] {
        for state in 0..6 {
            for delayed in [false, true] {
                for page in [1, 17, 1024] {
                    let mut provider = mapped_group_provider(page, 2);
                    for row in &mut provider.series {
                        row.source.count = match state {
                            4 => 0,
                            5 => 1,
                            _ => 5,
                        };
                        row.source.sample = match state {
                            1 => sample::<1>,
                            2 => sample::<2>,
                            3 => sample::<3>,
                            _ => sample::<0>,
                        };
                    }
                    let engine = Engine::default();
                    let control = Control::default();
                    let source = format!("sum by(instance)(abs({function}(counter_total[3s])))");
                    let query = engine
                        .compile(source.as_bytes(), options(delayed), &control)
                        .unwrap();
                    let report = query.collect_reported(
                        &provider,
                        QueryRequest::Range {
                            start_ms: 3000,
                            end_ms: 5000,
                            step_ms: 1000,
                        },
                        &control,
                    );
                    let result = report.result.as_ref().unwrap();
                    let expected: Option<f64> = match (function, state) {
                        (_, 3 | 4) => None,
                        ("count_over_time", 5) => Some(1.0),
                        ("count_over_time", _) => Some(3.0),
                        ("present_over_time", _) => Some(1.0),
                        (_, 2) => None,
                        ("stdvar_over_time" | "stddev_over_time", 5) => Some(0.0),
                        (_, 5) | ("min_over_time", _) => Some(1.0),
                        ("max_over_time", _) => Some(3.0),
                        (_, 1) => Some(1.0),
                        ("stdvar_over_time", _) => Some(2.0 / 3.0),
                        _ => Some(0.816_496_580_927_726),
                    };
                    assert_eq!(result.series.len(), if expected.is_some() { 2 } else { 0 });
                    if let Some(value) = expected {
                        for row in &*result.series {
                            assert_eq!(row.labels.0.len(), 1);
                            assert_eq!(&*row.labels.0[0].name, b"instance");
                            assert!(matches!(&*row.labels.0[0].value, b"g0000" | b"g0001"));
                            let times: &[i64] = if state == 5 {
                                &[3000]
                            } else {
                                &[3000, 4000, 5000]
                            };
                            assert_eq!(
                                row.points
                                    .iter()
                                    .map(|point| (point.time_ms, float_bits(point)))
                                    .collect::<Vec<_>>(),
                                times
                                    .iter()
                                    .map(|time| (*time, (value + value).to_bits()))
                                    .collect::<Vec<_>>()
                            );
                        }
                    }
                    let mixed_info =
                        state == 1 && !matches!(function, "count_over_time" | "present_over_time");
                    assert_eq!(report.annotations.len(), usize::from(mixed_info));
                    if mixed_info {
                        let annotation = report.annotations.iter().next().unwrap();
                        assert_eq!(
                            annotation.kind,
                            AnnotationKind::HistogramIgnoredInMixedRange
                        );
                        let span = annotation.span.unwrap();
                        assert_eq!(&source[span.start..span.end], "counter_total[3s]");
                        let message = r#"PromQL info: ignored histograms in a range containing both floats and histograms for metric name "counter_total""#;
                        assert_eq!(annotation.raw_message, message.as_bytes());
                        assert_eq!(
                            annotation.message,
                            format!("{message} (1:{})", span.start + 1).as_bytes()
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

fn typed_rate_family_sample<const STATE: u8>(index: usize) -> crate::testing::samples::Sample {
    let mut point = diagnostic_sample(index);
    point.time_ms = [500, 1500, 2500, 4500][index];
    point.value = if (STATE == 3 && index == 0) || (STATE == 4 && index == 2) || STATE == 5 {
        native_range_sample(index).value
    } else {
        crate::testing::samples::SampleValue::Float(match STATE {
            1 => [10.0, 20.0, 2.0, 4.0][index],
            2 => [2.0, 5.0, 11.0, 3.0][index],
            6 => [-10.0, -4.0, 3.0, -5.0][index],
            _ => [2.0, 5.0, 11.0, 17.0][index],
        })
    };
    point
}

#[test]
fn mapped_ranges_preserve_typed_endpoints_and_irregular_reset_values() {
    use crate::model::annotations::AnnotationKind;
    let mut pairs = 0;
    for function in ["delta", "irate", "idelta", "sum_over_time", "avg_over_time"] {
        for state in 0..if matches!(function, "sum_over_time" | "avg_over_time") {
            7
        } else {
            6
        } {
            let expected: Option<f64> = match (function, state) {
                (_, 4 | 5) | ("delta" | "sum_over_time" | "avg_over_time", 3) => None,
                ("sum_over_time", 0) => Some(35.0),
                ("sum_over_time", 1) => Some(36.0),
                ("sum_over_time", 2) => Some(21.0),
                ("sum_over_time", 6) => Some(-16.0),
                ("avg_over_time", 0) => Some(8.75),
                ("avg_over_time", 1) => Some(9.0),
                ("avg_over_time", 2) => Some(5.25),
                ("avg_over_time", 6) => Some(-4.0),
                ("delta", 0) => Some(16.875),
                ("delta", 1) => Some(-6.75),
                ("delta", 2) => Some(1.125),
                ("irate", 0 | 3) => Some(3.0),
                ("irate", 1) => Some(1.0),
                ("irate", 2) => Some(1.5),
                ("idelta", 0 | 3) => Some(6.0),
                ("idelta", 1) => Some(2.0),
                ("idelta", 2) => Some(-8.0),
                _ => unreachable!(),
            };
            for delayed in [false, true] {
                for page in [1, 17, 1024] {
                    let mut provider = mapped_group_provider(page, 1);
                    for row in &mut provider.series {
                        row.labels[0].1 = b"m".to_vec();
                        row.source.count = 4;
                        row.source.sample = match state {
                            0 => typed_rate_family_sample::<0>,
                            1 => typed_rate_family_sample::<1>,
                            2 => typed_rate_family_sample::<2>,
                            3 => typed_rate_family_sample::<3>,
                            4 => typed_rate_family_sample::<4>,
                            5 => typed_rate_family_sample::<5>,
                            _ => typed_rate_family_sample::<6>,
                        };
                    }
                    let engine = Engine::default();
                    let control = Control::default();
                    let query = engine
                        .compile(
                            format!("abs({function}(m[4500ms]))").as_bytes(),
                            options(delayed),
                            &control,
                        )
                        .unwrap();
                    let report = query.collect_reported(
                        &provider,
                        QueryRequest::Range {
                            start_ms: 4500,
                            end_ms: 4501,
                            step_ms: 1,
                        },
                        &control,
                    );
                    let result = report.result.as_ref().unwrap();
                    assert!(
                        !report
                            .annotations
                            .iter()
                            .any(|a| a.kind == AnnotationKind::PossibleNonCounter)
                    );
                    let mixed = state == 4
                        || (matches!(function, "delta" | "sum_over_time" | "avg_over_time")
                            && state == 3);
                    assert_eq!(
                        report
                            .annotations
                            .iter()
                            .any(|a| a.kind == AnnotationKind::MixedFloatsHistograms),
                        mixed
                    );
                    assert_eq!(result.series.len(), if expected.is_some() { 2 } else { 0 });
                    if let Some(expected) = expected {
                        for row in &*result.series {
                            assert_eq!(
                                row.points
                                    .iter()
                                    .map(|p| (p.time_ms, float_bits(p)))
                                    .collect::<Vec<_>>(),
                                [4500, 4501].map(|time| (time, expected.abs().to_bits()))
                            );
                        }
                    }
                    provider.assert_closed();
                    drop((report, query));
                    engine.accounting.snapshot().assert_memory_released();
                    pairs += 1;
                }
            }
        }
    }
    assert_eq!(pairs, 192);
}

#[test]
fn mapped_ranges_preserve_window_diagnostics_and_absent_native_results() {
    fn overlap(index: usize) -> crate::testing::samples::Sample {
        let mut sample = diagnostic_sample(index);
        sample.start_time_ms = [100, 500, 1500, 2500][index];
        sample
    }
    for function in [
        "rate",
        "increase",
        "sum_over_time",
        "avg_over_time",
        "min_over_time",
        "max_over_time",
        "count_over_time",
        "present_over_time",
        "stdvar_over_time",
        "stddev_over_time",
    ] {
        for page in [1, 17, 1024] {
            for delayed in [false, true] {
                for state in 0..6 {
                    let mut provider = mapped_group_provider(page, 2);
                    for row in &mut provider.series {
                        row.labels[0].1 = b"m".to_vec();
                        row.source.count = 4;
                        row.source.sample = match state {
                            1 => overlap,
                            2 => mixed_range_sample,
                            3 => native_range_sample,
                            _ => diagnostic_sample,
                        };
                    }
                    if state == 4 {
                        provider.series[0].source.count = 1;
                    }
                    if state == 5 {
                        provider.series[0].source.fail_page = Some(0);
                    }
                    let engine = Engine::default();
                    let control = Control::default();
                    let query = engine
                        .compile(
                            format!("sum by(instance)(abs({function}(m[4s])))").as_bytes(),
                            options(delayed),
                            &control,
                        )
                        .unwrap();
                    let report = query.collect_reported(
                        &provider,
                        QueryRequest::Range {
                            start_ms: 2000,
                            end_ms: 4000,
                            step_ms: 1000,
                        },
                        &control,
                    );
                    if state == 5 {
                        assert!(matches!(&report.result,
                                Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes))))
                                if &**bytes == b"injected page failure"));
                    } else {
                        assert!(report.result.is_ok());
                        if matches!(state, 0 | 1 | 4) {
                            assert_eq!(
                                report.annotations.iter().any(|entry| {
                                    entry.kind
                                    == crate::model::annotations::AnnotationKind::PossibleNonCounter
                                }),
                                matches!(function, "rate" | "increase")
                            );
                        }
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
fn comparison_maps_borrow_complete_labels_with_exact_membership_and_metadata() {
    fn sample<const KIND: u8>(index: usize) -> crate::testing::samples::Sample {
        let mut sample = crate::testing::test_storage::counter(index);
        sample.value = crate::testing::samples::SampleValue::Float(if index == 2 && KIND != 0 {
            f64::from_bits(if KIND == 1 {
                0x7ff8_0000_0000_0001
            } else {
                0x7ff0_0000_0000_0002
            })
        } else if index.is_multiple_of(2) {
            1.0
        } else {
            -1.0
        });
        sample
    }
    let mut pairs = 0;
    for operator in ["==", "!=", ">", "<", ">=", "<="] {
        for scalar_left in [false, true] {
            for boolean in [false, true] {
                for delayed in [false, true] {
                    for page in [1, 17, 1024] {
                        for kind in 0..3 {
                            let threshold = "scalar(vector(time()-3))";
                            let (left, right) = if scalar_left {
                                (threshold, "m_total")
                            } else {
                                ("m_total", threshold)
                            };
                            let modifier = if boolean { " bool" } else { "" };
                            let expression = format!("{left} {operator}{modifier} {right}");
                            let mut provider = comparison_set_provider(page);
                            for row in provider.series.iter_mut().take(4) {
                                row.source.sample = match kind {
                                    0 => sample::<0>,
                                    1 => sample::<1>,
                                    _ => sample::<2>,
                                };
                                row.labels.extend([
                                    (b"__type__".to_vec(), b"gauge".to_vec()),
                                    (b"__unit__".to_vec(), b"KiB".to_vec()),
                                ]);
                                row.labels.sort_by(|left, right| left.0.cmp(&right.0));
                            }
                            let engine = Engine::default();
                            let control = Control::default();
                            let query = engine
                                .compile(expression.as_bytes(), options(delayed), &control)
                                .unwrap();
                            let report = query.collect_reported(
                                &provider,
                                QueryRequest::Range {
                                    start_ms: 1000,
                                    end_ms: 5000,
                                    step_ms: 1000,
                                },
                                &control,
                            );
                            let result = report.result.as_ref().unwrap();
                            assert!(report.annotations.is_empty());
                            assert_eq!(result.series.len(), 4, "{expression} kind={kind}");
                            for (index, row) in result.series.iter().enumerate() {
                                let identity = index.to_string();
                                let mut labels = vec![
                                    (b"instance".as_slice(), identity.as_bytes()),
                                    (b"job".as_slice(), b"worker".as_slice()),
                                ];
                                if !boolean {
                                    labels
                                        .splice(
                                            0..0,
                                            [
                                                (b"__name__".as_slice(), b"m_total".as_slice()),
                                                (b"__type__".as_slice(), b"gauge".as_slice()),
                                                (b"__unit__".as_slice(), b"KiB".as_slice()),
                                            ],
                                        )
                                        .for_each(drop);
                                }
                                assert_eq!(
                                    row.labels
                                        .0
                                        .iter()
                                        .map(|label| (&*label.name, &*label.value))
                                        .collect::<Vec<_>>(),
                                    labels
                                );
                                let expected = (1..=5)
                                    .filter_map(|tick| {
                                        if tick == 3 && kind == 2 {
                                            return None;
                                        }
                                        let vector = if tick == 3 && kind == 1 {
                                            f64::from_bits(0x7ff8_0000_0000_0001)
                                        } else if tick % 2 == 1 {
                                            1.0
                                        } else {
                                            -1.0
                                        };
                                        let threshold = tick as f64 - 3.0;
                                        let (left, right) = if scalar_left {
                                            (threshold, vector)
                                        } else {
                                            (vector, threshold)
                                        };
                                        let keep = match operator {
                                            "==" => left == right,
                                            "!=" => left != right,
                                            ">" => left > right,
                                            "<" => left < right,
                                            ">=" => left >= right,
                                            "<=" => left <= right,
                                            _ => unreachable!(),
                                        };
                                        (boolean || keep).then_some((
                                            tick * 1000,
                                            if boolean {
                                                f64::from(keep).to_bits()
                                            } else {
                                                vector.to_bits()
                                            },
                                        ))
                                    })
                                    .collect::<Vec<_>>();
                                assert_eq!(
                                    row.points
                                        .iter()
                                        .map(|point| (point.time_ms, float_bits(point)))
                                        .collect::<Vec<_>>(),
                                    expected,
                                    "{expression} kind={kind} delayed={delayed} page={page}"
                                );
                            }
                            provider.assert_closed();
                            drop((report, query));
                            engine.accounting.snapshot().assert_memory_released();
                            pairs += 1;
                        }
                    }
                }
            }
        }
    }
    assert_eq!(pairs, 432);
}

#[test]
fn comparison_label_borrows_preserve_parameter_diagnostics_and_failures() {
    fn two(index: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(2.0),
        }
    }
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for mode in 0..3 {
                for (scalar_left, boolean) in
                    [(false, false), (true, false), (false, true), (true, true)]
                {
                    let parameter = if mode == 1 {
                        "scalar(sum(p))"
                    } else {
                        "scalar(min(p))"
                    };
                    let operator = if boolean { "!= bool" } else { "!=" };
                    let child = if scalar_left {
                        format!("{parameter} {operator} counter_total")
                    } else {
                        format!("counter_total {operator} {parameter}")
                    };
                    let mut provider = mapped_group_provider(page, 2);
                    let mut parameters = mapped_group_provider(page, 1);
                    for (index, row) in parameters.series.iter_mut().enumerate() {
                        row.labels[0].1 = b"p".to_vec();
                        row.source.sample = if index == 0 { two } else { native_range_sample };
                        if mode == 2 {
                            row.source.fail_page = Some(0);
                        }
                    }
                    provider.series.extend(parameters.series);
                    let engine = Engine::default();
                    let control = Control::default();
                    let query = engine
                        .compile(
                            format!("sum by(instance)({child})").as_bytes(),
                            options(delayed),
                            &control,
                        )
                        .unwrap();
                    let report = query.collect_reported(
                        &provider,
                        QueryRequest::Range {
                            start_ms: 3000,
                            end_ms: 5000,
                            step_ms: 1000,
                        },
                        &control,
                    );
                    if mode == 2 {
                        assert!(matches!(&report.result,
                                Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes))))
                                if &**bytes == b"injected page failure"));
                    } else {
                        assert_eq!(report.result.as_ref().unwrap().series.len(), 2);
                        let expected = if mode == 0 {
                            crate::model::annotations::AnnotationKind::HistogramIgnoredInAggregation(
                                TokenKind::MIN,
                            )
                        } else {
                            crate::model::annotations::AnnotationKind::MixedFloatsHistogramsAggregation
                        };
                        let severity = if mode == 0 {
                            crate::model::annotations::Severity::Info
                        } else {
                            crate::model::annotations::Severity::Warning
                        };
                        assert!(
                            report
                                .annotations
                                .iter()
                                .any(|annotation| annotation.kind == expected
                                    && annotation.severity == severity)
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
fn scalar_arithmetic_maps_borrow_complete_labels_on_both_sides() {
    let mut children = Vec::new();
    for operator in ["+", "-", "*", "/", "%", "^", "atan2"] {
        children.push(format!("counter_total {operator} 3"));
        children.push(format!("3 {operator} counter_total"));
    }
    children.extend([
        "counter_total/(time()-4)".to_owned(),
        "(time()-4)/counter_total".to_owned(),
    ]);
    let mut complete = 0;
    for child in children {
        for delayed in [false, true] {
            let provider = mapped_group_provider(17, 2);
            let engine = Engine::default();
            let control = Control::default();
            let query = engine
                .compile(
                    format!("sum by(instance)({child})").as_bytes(),
                    options(delayed),
                    &control,
                )
                .unwrap();
            let report = query.collect_reported(
                &provider,
                QueryRequest::Range {
                    start_ms: 3000,
                    end_ms: 5000,
                    step_ms: 1000,
                },
                &control,
            );
            assert!(report.result.is_ok(), "{child}: {:?}", report.result);
            assert!(report.annotations.is_empty());
            provider.assert_closed();
            drop((report, query));
            engine.accounting.snapshot().assert_memory_released();
            complete += 1;
        }
    }
    assert_eq!(complete, 32);
}

#[test]
fn scalar_arithmetic_label_borrows_preserve_parameter_diagnostics_and_failures() {
    fn two(index: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(2.0),
        }
    }
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for mode in 0..3 {
                for scalar_left in [false, true] {
                    let parameter = if mode == 1 {
                        "scalar(sum(p))"
                    } else {
                        "scalar(min(p))"
                    };
                    let child = if scalar_left {
                        format!("{parameter} * counter_total")
                    } else {
                        format!("counter_total * {parameter}")
                    };
                    let mut provider = mapped_group_provider(page, 2);
                    let mut parameters = mapped_group_provider(page, 1);
                    for (index, row) in parameters.series.iter_mut().enumerate() {
                        row.labels[0].1 = b"p".to_vec();
                        row.source.sample = if index == 0 { two } else { native_range_sample };
                        if mode == 2 {
                            row.source.fail_page = Some(0);
                        }
                    }
                    provider.series.extend(parameters.series);
                    let engine = Engine::default();
                    let control = Control::default();
                    let query = engine
                        .compile(
                            format!("sum by(instance)({child})").as_bytes(),
                            options(delayed),
                            &control,
                        )
                        .unwrap();
                    let report = query.collect_reported(
                        &provider,
                        QueryRequest::Range {
                            start_ms: 3000,
                            end_ms: 5000,
                            step_ms: 1000,
                        },
                        &control,
                    );
                    if mode == 2 {
                        assert!(matches!(&report.result,
                                Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes))))
                                if &**bytes == b"injected page failure"));
                    } else {
                        assert_eq!(report.result.as_ref().unwrap().series.len(), 2);
                        let expected = if mode == 0 {
                            crate::model::annotations::AnnotationKind::HistogramIgnoredInAggregation(
                                TokenKind::MIN,
                            )
                        } else {
                            crate::model::annotations::AnnotationKind::MixedFloatsHistogramsAggregation
                        };
                        let severity = if mode == 0 {
                            crate::model::annotations::Severity::Info
                        } else {
                            crate::model::annotations::Severity::Warning
                        };
                        assert!(
                            report
                                .annotations
                                .iter()
                                .any(|annotation| annotation.kind == expected
                                    && annotation.severity == severity)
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
fn float_maps_borrow_complete_labels_after_parameter_evaluation() {
    let mut functions: Vec<String> = [
        "abs",
        "ceil",
        "floor",
        "exp",
        "sqrt",
        "ln",
        "log2",
        "log10",
        "sin",
        "cos",
        "tan",
        "asin",
        "acos",
        "atan",
        "sinh",
        "cosh",
        "tanh",
        "asinh",
        "acosh",
        "atanh",
        "rad",
        "deg",
        "sgn",
        "days_in_month",
        "day_of_month",
        "day_of_week",
        "day_of_year",
        "hour",
        "minute",
        "month",
        "year",
        "round",
    ]
    .iter()
    .map(|name| format!("{name}(counter_total)"))
    .collect();
    functions.extend([
        "round(counter_total,0.5)".to_owned(),
        "clamp(counter_total,0,100)".to_owned(),
        "clamp_min(counter_total,0)".to_owned(),
        "clamp_max(counter_total,100)".to_owned(),
    ]);
    let mut complete = 0;
    for child in functions {
        for delayed in [false, true] {
            let provider = mapped_group_provider(17, 2);
            let engine = Engine::default();
            let control = Control::default();
            let query = engine
                .compile(
                    format!("sum by(instance)({child})").as_bytes(),
                    options(delayed),
                    &control,
                )
                .unwrap();
            let report = query.collect_reported(
                &provider,
                QueryRequest::Range {
                    start_ms: 3000,
                    end_ms: 5000,
                    step_ms: 1000,
                },
                &control,
            );
            assert!(report.result.is_ok(), "{child}: {:?}", report.result);
            assert!(report.annotations.is_empty());
            provider.assert_closed();
            drop((report, query));
            engine.accounting.snapshot().assert_memory_released();
            complete += 1;
        }
    }
    assert_eq!(complete, 72);
}

#[test]
fn float_map_label_borrows_preserve_filtering_native_and_parameter_diagnostics() {
    fn stale_last(index: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(if index == 4 {
                f64::from_bits(0x7ff0000000000002)
            } else {
                (index + 1) as f64
            }),
        }
    }
    fn zero(index: usize) -> crate::testing::samples::Sample {
        crate::testing::samples::Sample {
            time_ms: (index as i64 + 1) * 1000,
            start_time_ms: 0,
            value: crate::testing::samples::SampleValue::Float(0.0),
        }
    }
    fn mixed(index: usize) -> crate::testing::samples::Sample {
        if index == 3 {
            native_range_sample(index)
        } else {
            let mut point = zero(index);
            point.value = crate::testing::samples::SampleValue::Float((index + 1) as f64);
            point
        }
    }
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for mode in 0..6 {
                let child = match mode {
                    0 | 1 => "clamp(counter_total,0,(time()-4)^2-.5)",
                    2 => "ceil(counter_total)",
                    3 => "clamp_min(counter_total,scalar(min(p)))",
                    4 => "clamp_min(counter_total,scalar(sum(p)))",
                    _ => "round(counter_total,scalar(min(p)))",
                };
                let mut provider = mapped_group_provider(page, 2);
                if mode == 1 {
                    for row in provider.series.iter_mut().step_by(2) {
                        row.source.sample = stale_last;
                    }
                } else if mode == 2 {
                    for row in provider.series.iter_mut().step_by(2) {
                        row.source.sample = mixed;
                    }
                } else if mode >= 3 {
                    let mut parameters = mapped_group_provider(page, 1);
                    for (index, row) in parameters.series.iter_mut().enumerate() {
                        row.labels[0].1 = b"p".to_vec();
                        row.source.sample = if index == 0 {
                            zero
                        } else {
                            native_range_sample
                        };
                        if mode == 5 {
                            row.source.fail_page = Some(0);
                        }
                    }
                    provider.series.extend(parameters.series);
                }
                let engine = Engine::default();
                let control = Control::default();
                let query = engine
                    .compile(
                        format!("sum by(instance)({child})").as_bytes(),
                        options(delayed),
                        &control,
                    )
                    .unwrap();
                let report = query.collect_reported(
                    &provider,
                    QueryRequest::Range {
                        start_ms: 3000,
                        end_ms: 5000,
                        step_ms: 1000,
                    },
                    &control,
                );
                if mode == 5 {
                    assert!(matches!(&report.result,
                            Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes))))
                            if &**bytes == b"injected page failure"));
                } else {
                    let result = report.result.as_ref().unwrap();
                    assert_eq!(result.series.len(), 2);
                    if mode <= 1 {
                        for row in &result.series {
                            let points: Vec<_> = row
                                .points
                                .iter()
                                .map(|p| (p.time_ms, float_bits(p)))
                                .collect();
                            assert_eq!(
                                points,
                                vec![
                                    (3000, 1.0f64.to_bits()),
                                    (5000, if mode == 1 { 0.5f64 } else { 1.0f64 }.to_bits())
                                ]
                            );
                        }
                    }
                    if mode == 2 {
                        for (index, row) in result.series.iter().enumerate() {
                            let expected = if index == 0 {
                                [6.0f64, 4.0, 10.0]
                            } else {
                                [9.0f64, 8.0, 15.0]
                            };
                            let actual: Vec<_> = row.points.iter().map(float_bits).collect();
                            assert_eq!(actual, expected.map(f64::to_bits));
                        }
                    }
                    if mode >= 3 {
                        let expected = if mode == 3 {
                            crate::model::annotations::AnnotationKind::HistogramIgnoredInAggregation(
                                TokenKind::MIN,
                            )
                        } else {
                            crate::model::annotations::AnnotationKind::MixedFloatsHistogramsAggregation
                        };
                        let severity = if mode == 3 {
                            crate::model::annotations::Severity::Info
                        } else {
                            crate::model::annotations::Severity::Warning
                        };
                        assert!(
                            report
                                .annotations
                                .iter()
                                .any(|annotation| annotation.kind == expected
                                    && annotation.severity == severity)
                        );
                    } else {
                        assert!(report.annotations.is_empty());
                    }
                }
                provider.assert_closed();
                drop((report, query));
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn selector_group_labels_borrow_only_direct_float_inputs() {
    let mut queries = 0;
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for (groups, multi) in [1, 4]
                .into_iter()
                .flat_map(|groups| [false, true].map(|multi| (groups, multi)))
            {
                for operator in [
                    "sum", "avg", "count", "min", "max", "group", "stdvar", "stddev",
                ] {
                    for child in [
                        "counter_total",
                        "abs(counter_total)",
                        "count_over_time(counter_total[3s])",
                        "rate(counter_total[3s])",
                        "increase(counter_total[3s])",
                        "delta(counter_total[3s])",
                        "irate(counter_total[3s])",
                        "idelta(counter_total[3s])",
                    ] {
                        for instant in [false, true] {
                            let mut provider = mapped_group_provider(page, groups);
                            if multi {
                                for row in &mut provider.series {
                                    row.labels.extend([
                                        (b"region".to_vec(), b"r".to_vec()),
                                        (b"zone".to_vec(), b"z".to_vec()),
                                    ]);
                                }
                            }
                            let engine = Engine::default();
                            let control = Control::default();
                            let grouping = if multi {
                                "instance,region,zone"
                            } else {
                                "instance"
                            };
                            let expression = format!("{operator} by({grouping})({child})");
                            let query = engine
                                .compile(expression.as_bytes(), options(delayed), &control)
                                .unwrap();
                            let request = if instant {
                                QueryRequest::Instant { time_ms: 3000 }
                            } else {
                                QueryRequest::Range {
                                    start_ms: 3000,
                                    end_ms: 5000,
                                    step_ms: 1000,
                                }
                            };
                            let report = query.collect_reported(&provider, request, &control);
                            let result = report.result.as_ref().unwrap();
                            assert!(report.annotations.is_empty());
                            assert_eq!(result.series.len(), groups);
                            let mut seen = vec![false; groups];
                            for row in result.series.iter() {
                                assert_eq!(row.labels.0.len(), if multi { 3 } else { 1 });
                                if multi {
                                    assert_eq!(&*row.labels.0[1].name, b"region");
                                    assert_eq!(&*row.labels.0[1].value, b"r");
                                    assert_eq!(&*row.labels.0[2].name, b"zone");
                                    assert_eq!(&*row.labels.0[2].value, b"z");
                                }
                                let group: usize = std::str::from_utf8(&row.labels.0[0].value[1..])
                                    .unwrap()
                                    .parse()
                                    .unwrap();
                                assert!(group < groups && !seen[group]);
                                seen[group] = true;
                                assert_eq!(&*row.labels.0[0].name, b"instance");
                                assert_eq!(
                                    &*row.labels.0[0].value,
                                    format!("g{group:04}").as_bytes()
                                );
                                assert_eq!(row.points.len(), if instant { 1 } else { 3 });
                                for (tick, point) in row.points.iter().enumerate() {
                                    let time = (tick + 3) as f64;
                                    let value = if child.starts_with("count_over_time") {
                                        3.0
                                    } else {
                                        (if child.starts_with("rate")
                                            || child.starts_with("irate")
                                            || child.starts_with("idelta")
                                        {
                                            1.0
                                        } else if child.starts_with("increase")
                                            || child.starts_with("delta")
                                        {
                                            3.0
                                        } else {
                                            time
                                        }) * if group.is_multiple_of(2) { 1.0 } else { 2.0 }
                                    };
                                    let expected: f64 = match operator {
                                        "sum" => 2.0 * value,
                                        "count" => 2.0,
                                        "group" => 1.0,
                                        "stdvar" | "stddev" => 0.0,
                                        _ => value,
                                    };
                                    assert_eq!(point.time_ms, (tick as i64 + 3) * 1000);
                                    assert_eq!(
                                        float_bits(point),
                                        expected.to_bits(),
                                        "{expression}"
                                    );
                                }
                            }
                            assert!(seen.into_iter().all(|present| present));
                            assert_eq!(
                                report.observations.memory[MemoryKind::Workspace as usize].current,
                                0
                            );
                            provider.assert_closed();
                            drop((report, query));
                            engine.accounting.snapshot().assert_memory_released();
                            queries += 1;
                        }
                    }
                }
            }
        }
    }
    assert_eq!(queries, 3072);
}

#[test]
fn count_over_time_group_sums_native_and_mixed_inputs() {
    fn sample<const KIND: u8>(index: usize) -> crate::testing::samples::Sample {
        let mut value = if KIND == 1 || KIND >= 2 && index.is_multiple_of(2) {
            native_range_sample(index)
        } else {
            second_value(index)
        };
        value.time_ms = index as i64 * 1000;
        if KIND == 3 && index == 2 {
            value.value =
                crate::testing::samples::SampleValue::Float(f64::from_bits(0x7ff0000000000002));
        }
        value
    }
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for kind in 0..5 {
                let mut provider = mapped_group_provider(page, 1);
                for row in &mut provider.series {
                    row.source.sample = match kind {
                        1 => sample::<1>,
                        2 => sample::<2>,
                        3 => sample::<3>,
                        _ => sample::<0>,
                    };
                }
                if kind == 4 {
                    provider.series[0].source.fail_page = Some(0);
                }
                let engine = Engine::default();
                let control = Control::default();
                let query = engine
                    .compile(
                        b"sum by(instance)(count_over_time(counter_total[3s]))",
                        options(delayed),
                        &control,
                    )
                    .unwrap();
                let report = query.collect_reported(
                    &provider,
                    QueryRequest::Range {
                        start_ms: 3000,
                        end_ms: 4000,
                        step_ms: 1000,
                    },
                    &control,
                );
                if kind == 4 {
                    assert!(matches!(&report.result,
                        Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes))))
                        if &**bytes == b"injected page failure"));
                } else {
                    let result = report.result.as_ref().unwrap();
                    assert!(report.annotations.is_empty());
                    assert_eq!(result.series.len(), 1);
                    let row = &result.series[0];
                    assert_eq!(row.labels.0.len(), 1);
                    assert_eq!(&*row.labels.0[0].name, b"instance");
                    assert_eq!(&*row.labels.0[0].value, b"g0000");
                    assert_eq!(row.points.len(), 2);
                    for (point, time) in row.points.iter().zip([3000, 4000]) {
                        assert_eq!(point.time_ms, time);
                        assert_eq!(
                            float_bits(point),
                            if kind == 3 { 4.0_f64 } else { 6.0_f64 }.to_bits()
                        );
                    }
                }
                provider.assert_closed();
                drop((report, query));
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn selector_sums_keep_multi_key_without_and_nameless_group_labels() {
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for (source, full) in [
                ("sum by(instance,member)(counter_total)", true),
                ("sum without(member)(counter_total)", false),
            ] {
                let provider = mapped_group_provider(page, 2);
                let engine = Engine::default();
                let control = Control::default();
                let query = engine
                    .compile(source.as_bytes(), options(delayed), &control)
                    .unwrap();
                let report = query.collect_reported(
                    &provider,
                    QueryRequest::Instant { time_ms: 3000 },
                    &control,
                );
                let result = report.result.as_ref().unwrap();
                assert!(report.annotations.is_empty());
                assert_eq!(result.series.len(), if full { 4 } else { 2 });
                let mut actual = Vec::new();
                for row in &*result.series {
                    assert_eq!(row.labels.0.len(), if full { 2 } else { 1 });
                    assert_eq!(&*row.labels.0[0].name, b"instance");
                    if full {
                        assert_eq!(&*row.labels.0[1].name, b"member");
                    }
                    assert_eq!(row.points.len(), 1);
                    assert_eq!(row.points[0].time_ms, 3000);
                    actual.push((
                        row.labels
                            .0
                            .iter()
                            .map(|label| label.value.to_vec())
                            .collect::<Vec<_>>(),
                        float_bits(&row.points[0]),
                    ));
                }
                let mut expected = Vec::new();
                for group in 0..2 {
                    for member in 0..if full { 2 } else { 1 } {
                        let mut labels = vec![format!("g{group:04}").into_bytes()];
                        if full {
                            labels.push(member.to_string().into_bytes());
                        }
                        let value: f64 =
                            (if group == 0 { 3.0 } else { 6.0 }) * if full { 1.0 } else { 2.0 };
                        expected.push((labels, value.to_bits()));
                    }
                }
                actual.sort();
                expected.sort();
                assert_eq!(actual, expected);
                provider.assert_closed();
                drop((report, query));
                engine.accounting.snapshot().assert_memory_released();
            }
            let mut provider = FixtureProvider::new(3, page, 1);
            provider.series[0].labels = vec![(b"job".to_vec(), b"worker".to_vec())];
            provider.series[0].source.sample = second_value;
            let engine = Engine::default();
            let control = Control::default();
            let query = engine
                .compile(
                    br#"sum by(job)({job="worker"})"#,
                    options(delayed),
                    &control,
                )
                .unwrap();
            let report = query.collect_reported(
                &provider,
                QueryRequest::Instant { time_ms: 3000 },
                &control,
            );
            let result = report.result.as_ref().unwrap();
            assert!(report.annotations.is_empty());
            assert_eq!(result.series.len(), 1);
            let row = &result.series[0];
            assert_eq!(row.labels.0.len(), 1);
            assert_eq!(&*row.labels.0[0].name, b"job");
            assert_eq!(&*row.labels.0[0].value, b"worker");
            assert_eq!(row.points.len(), 1);
            assert_eq!(row.points[0].time_ms, 3000);
            assert_eq!(float_bits(&row.points[0]), 2.0_f64.to_bits());
            provider.assert_closed();
            drop((report, query));
            engine.accounting.snapshot().assert_memory_released();
        }
    }
}

#[test]
fn selector_group_labels_keep_mixed_inputs_and_complete_annotations() {
    use crate::model::annotations::{AnnotationKind, Severity};
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for native_first in [false, true] {
                for (operator, child) in [
                    "sum", "avg", "count", "group", "min", "max", "stdvar", "stddev",
                ]
                .into_iter()
                .flat_map(|operator| {
                    [
                        "counter_total",
                        "rate(counter_total[3s])",
                        "increase(counter_total[3s])",
                    ]
                    .map(|child| (operator, child))
                }) {
                    let mut provider = FixtureProvider::new(3, page, 2);
                    provider.series[usize::from(!native_first)].source.sample = native_range_sample;
                    provider.series[usize::from(native_first)].source.sample = second_value;
                    let engine = Engine::default();
                    let control = Control::default();
                    let source = format!("{operator} by(job)({child})");
                    let query = engine
                        .compile(source.as_bytes(), options(delayed), &control)
                        .unwrap();
                    let report = query.collect_reported(
                        &provider,
                        QueryRequest::Instant { time_ms: 3000 },
                        &control,
                    );
                    let result = report.result.as_ref().unwrap();
                    let mixed = matches!(operator, "sum" | "avg");
                    let ignored = matches!(operator, "min" | "max" | "stdvar" | "stddev");
                    assert_eq!(result.series.len(), usize::from(!mixed));
                    assert_eq!(report.annotations.len(), usize::from(mixed || ignored));
                    if let Some(annotation) = report.annotations.iter().next() {
                        let expected = if mixed {
                            assert_eq!(
                                annotation.kind,
                                AnnotationKind::MixedFloatsHistogramsAggregation
                            );
                            assert_eq!(annotation.severity, Severity::Warning);
                            "PromQL warning: encountered a mix of histograms and floats for aggregation".to_owned()
                        } else {
                            assert!(matches!(
                                annotation.kind,
                                AnnotationKind::HistogramIgnoredInAggregation(_)
                            ));
                            assert_eq!(annotation.severity, Severity::Info);
                            format!("PromQL info: ignored histogram in {operator} aggregation")
                        };
                        assert_eq!(annotation.raw_message, expected.as_bytes());
                        let span = annotation.span.unwrap();
                        let start = source.find(child).unwrap();
                        assert_eq!((span.start, span.end), (start, start + child.len()));
                        assert_eq!(
                            annotation.message,
                            format!("{expected} (1:{})", start + 1).as_bytes()
                        );
                        assert_eq!(annotation.occurrences, 1);
                    }
                    if !mixed {
                        let row = &result.series[0];
                        assert_eq!(row.labels.0.len(), 1);
                        assert_eq!(&*row.labels.0[0].name, b"job");
                        assert_eq!(&*row.labels.0[0].value, b"worker");
                        assert_eq!(row.points.len(), 1);
                        assert_eq!(row.points[0].time_ms, 3000);
                        let value: f64 = match operator {
                            "count" => 2.0,
                            "group" => 1.0,
                            "stdvar" | "stddev" => 0.0,
                            _ => {
                                if child == "counter_total" {
                                    2.0
                                } else {
                                    0.0
                                }
                            }
                        };
                        assert_eq!(float_bits(&row.points[0]), value.to_bits());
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
fn selector_group_labels_preserve_typed_rate_endpoints_and_native_diagnostics() {
    use crate::model::annotations::AnnotationKind;
    let mut cases = 0;
    for function in ["delta", "irate", "idelta"] {
        for state in 0..7 {
            let expected: Option<f64> = match (function, state) {
                (_, 4..=6) | ("delta", 3) => None,
                ("delta", 0) => Some(16.875),
                ("delta", 1) => Some(-6.75),
                ("delta", 2) => Some(1.125),
                ("irate", 0 | 3) => Some(3.0),
                ("irate", 1) => Some(1.0),
                ("irate", 2) => Some(1.5),
                ("idelta", 0 | 3) => Some(6.0),
                ("idelta", 1) => Some(2.0),
                ("idelta", 2) => Some(-8.0),
                _ => unreachable!(),
            };
            for operator in ["sum", "count"] {
                for delayed in [false, true] {
                    for page in [1, 17, 1024] {
                        let mut provider = mapped_group_provider(page, 1);
                        for row in &mut provider.series {
                            row.labels[0].1 = b"m".to_vec();
                            row.source.count = 4;
                            row.source.sample = match state {
                                1 => typed_rate_family_sample::<1>,
                                2 => typed_rate_family_sample::<2>,
                                3 => typed_rate_family_sample::<3>,
                                4 => typed_rate_family_sample::<4>,
                                5 => typed_rate_family_sample::<5>,
                                _ => typed_rate_family_sample::<0>,
                            };
                        }
                        if state == 6 {
                            provider.series[0].source.fail_page = Some(0);
                        }
                        let engine = Engine::default();
                        let control = Control::default();
                        let source = format!("{operator} by(instance)({function}(m[4500ms]))");
                        let query = engine
                            .compile(source.as_bytes(), options(delayed), &control)
                            .unwrap();
                        let report = query.collect_reported(
                            &provider,
                            QueryRequest::Range {
                                start_ms: 4500,
                                end_ms: 4501,
                                step_ms: 1,
                            },
                            &control,
                        );
                        if state == 6 {
                            assert!(matches!(&report.result,
                                Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes))))
                                if &**bytes == b"injected page failure"));
                        } else {
                            let result = report.result.as_ref().unwrap();
                            let mixed = state == 4 || (function == "delta" && state == 3);
                            let gauge_warning = state == 5 && function != "irate";
                            assert_eq!(
                                report.annotations.len(),
                                usize::from(mixed) + usize::from(gauge_warning)
                            );
                            assert_eq!(
                                report
                                    .annotations
                                    .iter()
                                    .any(|a| a.kind == AnnotationKind::MixedFloatsHistograms),
                                mixed
                            );
                            assert_eq!(
                                report
                                    .annotations
                                    .iter()
                                    .any(|a| a.kind == AnnotationKind::NativeHistogramNotGauge),
                                gauge_warning
                            );
                            if gauge_warning {
                                let warning = report.annotations.iter().next().unwrap();
                                assert_eq!(warning.raw_message, b"PromQL warning: this native histogram metric is not a gauge: \"m\"");
                            }
                            assert_eq!(
                                result.series.len(),
                                usize::from(expected.is_some() || state == 5)
                            );
                            if let Some(row) = result.series.first() {
                                assert_eq!(row.labels.0.len(), 1);
                                assert_eq!(&*row.labels.0[0].name, b"instance");
                                assert_eq!(&*row.labels.0[0].value, b"g0000");
                                assert_eq!(row.points.len(), 2);
                                for (point, time) in row.points.iter().zip([4500, 4501]) {
                                    assert_eq!(point.time_ms, time);
                                    if operator == "count" {
                                        assert_eq!(float_bits(point), 2.0_f64.to_bits());
                                    } else if let Some(value) = expected {
                                        assert_eq!(float_bits(point), (value * 2.0).to_bits());
                                    } else {
                                        let OwnedValue::Histogram(value) = &point.value else {
                                            panic!("native sum")
                                        };
                                        let sum: f64 = match function {
                                            "delta" => 6.75,
                                            "irate" => 1.0,
                                            _ => 2.0,
                                        };
                                        assert_eq!(value.as_ref().sum.to_bits(), sum.to_bits());
                                        assert_eq!(
                                            value.as_ref().count.to_bits(),
                                            0.0_f64.to_bits()
                                        );
                                    }
                                }
                            }
                        }
                        provider.assert_closed();
                        drop((report, query));
                        engine.accounting.snapshot().assert_memory_released();
                        cases += 1;
                    }
                }
            }
        }
    }
    assert_eq!(cases, 252);
}

#[test]
fn selector_group_labels_keep_rate_operation_and_metadata_fallbacks() {
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for expression in [
                "sum by(instance)(rate(counter_total[3s] anchored))",
                "sum by(instance)(rate(counter_total[3s] smoothed))",
                "sum by(instance)(rate(counter_total[3s:1s]))",
                "sum by(instance)(abs(rate(counter_total[3s])))",
                "sum by(instance,member)(rate(counter_total[3s]))",
                "sum without(member)(rate(counter_total[3s]))",
                "sum by(__name__)(rate(counter_total[3s]))",
                "sum by(__name__,instance)(rate(counter_total[3s]))",
                "sum by(instance,__type__)(rate(counter_total[3s]))",
                "sum by(instance,__unit__)(increase(counter_total[3s]))",
                "sum by(instance,__name__)(count_over_time(counter_total[3s]))",
                "sum by(__type__,instance)(count_over_time(counter_total[3s]))",
                "sum by(instance,__unit__)(count_over_time(counter_total[3s]))",
                "sum by(__type__)(rate(counter_total[3s]))",
                "sum by(__unit__)(increase(counter_total[3s]))",
                "sum by(instance,member)(count_over_time(counter_total[3s]))",
                "sum without(member)(count_over_time(counter_total[3s]))",
                "sum by(__name__)(count_over_time(counter_total[3s]))",
                "sum by(__type__)(count_over_time(counter_total[3s]))",
                "sum by(__unit__)(count_over_time(counter_total[3s]))",
            ] {
                let provider = mapped_group_provider(page, 1);
                let engine = Engine::default();
                let control = Control::default();
                let mut settings = options(delayed);
                settings.parser.extended_range_selectors = true;
                let query = engine
                    .compile(expression.as_bytes(), settings, &control)
                    .unwrap();
                let report = query.collect_reported(
                    &provider,
                    QueryRequest::Instant { time_ms: 3000 },
                    &control,
                );
                let result = report.result.as_ref().unwrap();
                assert!(!result.series.is_empty(), "{expression}");
                assert!(report.annotations.is_empty(), "{expression}");
                for row in result.series.iter() {
                    assert_eq!(row.points.len(), 1);
                    assert_eq!(row.points[0].time_ms, 3000);
                }
                provider.assert_closed();
                drop((report, query));
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn mapped_groups_check_complete_results_before_linear_label_visits() {
    let mut observations = Vec::new();
    for delayed in [false, true] {
        for page in [1, 17] {
            for groups in [1, 4, 16, 64] {
                let provider = mapped_group_provider(page, groups);
                let engine = Engine::default();
                let control = Control::default();
                let query = engine
                    .compile(
                        b"(sum by(instance)(rate(counter_total[3s]))) > 1",
                        options(delayed),
                        &control,
                    )
                    .unwrap();
                let (report, reads) =
                    crate::testing::test_storage::observe_label_reads(&control, None, || {
                        query.collect_reported(
                            &provider,
                            QueryRequest::Range {
                                start_ms: 3000,
                                end_ms: 5000,
                                step_ms: 1000,
                            },
                            &control,
                        )
                    });
                let result = report.result.as_ref().unwrap();
                assert!(report.annotations.is_empty());
                assert_eq!(result.series.len(), groups);
                for (group, row) in result.series.iter().enumerate() {
                    assert_eq!(row.labels.0.len(), 1);
                    assert_eq!(&*row.labels.0[0].name, b"instance");
                    assert_eq!(&*row.labels.0[0].value, format!("g{group:04}").as_bytes());
                    assert_eq!(row.points.len(), 3);
                    for (tick, point) in row.points.iter().enumerate() {
                        assert_eq!(point.time_ms, (tick as i64 + 3) * 1000);
                        assert_eq!(
                            float_bits(point),
                            if group % 2 == 0 { 2.0_f64 } else { 4.0_f64 }.to_bits()
                        );
                    }
                }
                assert_eq!(report.observations.output_samples, (3 * groups) as u64);
                assert_eq!(
                    report.observations.memory[MemoryKind::Workspace as usize].current,
                    0
                );
                provider.assert_closed();
                observations.push((delayed, page, groups, reads));
                drop((report, query));
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
    // All complete outcomes and ownership checks precede the scaling assertion.
    for (delayed, page, groups, reads) in observations {
        assert!(
            reads <= 200 * groups * 2,
            "unrelated group label replay: delayed={delayed} page={page} groups={groups} reads={reads}"
        );
    }
}

#[test]
fn mapped_groups_keep_cold_selected_next_clock_and_output_failures() {
    for page in [1, 17, 1024] {
        for delayed in [false, true] {
            for expression in [
                "histogram_sum(sum by(instance)(counter_total))",
                "histogram_count(sum by(instance)(counter_total))",
                "histogram_avg(sum by(instance)(counter_total))",
                "histogram_stdvar(sum by(instance)(counter_total))",
                "histogram_stddev(sum by(instance)(counter_total))",
                "sum by(instance)(counter_total) > 0",
                "label_join(sum by(instance)(counter_total),\"row\",\"/\",\"instance\")",
                "label_replace(sum by(instance)(counter_total),\"row\",\"$1\",\"instance\",\"(.*)\")",
            ] {
                let engine = Engine::default();
                let compiled = engine
                    .compile(expression.as_bytes(), options(delayed), &Control::default())
                    .unwrap();
                let provider = || {
                    if expression.starts_with("histogram_std") {
                        native_variance_group_provider(page, 4)
                    } else if expression.starts_with("histogram_") {
                        native_mapped_group_provider(page, 4)
                    } else {
                        mapped_group_provider(page, 4)
                    }
                };
                let healthy = provider();
                let request = QueryRequest::Range {
                    start_ms: 1000,
                    end_ms: 2000,
                    step_ms: 1000,
                };
                let (answer, _) = compiled
                    .collect(&healthy, request, &Control::default())
                    .unwrap();
                assert_eq!(answer.series.len(), 4);
                let mut groups = Vec::new();
                for series in &answer.series {
                    let labels = if expression.starts_with("label_") {
                        2
                    } else {
                        1
                    };
                    assert_eq!(series.labels.0.len(), labels);
                    assert_eq!(&*series.labels.0[0].name, b"instance");
                    if labels == 2 {
                        assert_eq!(&*series.labels.0[1].name, b"row");
                        assert_eq!(series.labels.0[1].value, series.labels.0[0].value);
                    }
                    let group = std::str::from_utf8(&series.labels.0[0].value).unwrap()[1..]
                        .parse::<usize>()
                        .unwrap();
                    groups.push(group);
                    assert_eq!(series.points.len(), 2);
                    for (i, p) in series.points.iter().enumerate() {
                        let t = (i + 1) as f64;
                        let expected = if expression.starts_with("histogram_") {
                            native_group_field_expected(
                                expression.split('(').next().unwrap(),
                                false,
                                group,
                                t,
                            )
                        } else {
                            (if group % 2 == 0 { 2.0 } else { 4.0 }) * t
                        };
                        assert_eq!(p.time_ms, (i + 1) as i64 * 1000);
                        assert_eq!(float_bits(p), expected.to_bits());
                    }
                }
                groups.sort_unstable();
                assert_eq!(groups, [0, 1, 2, 3]);
                drop(answer);
                healthy.assert_closed();
                let mut failing = provider();
                failing.series[7].source.fail_page = Some(0);
                let report = compiled.collect_reported(&failing, request, &Control::default());
                assert!(
                    matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes)))) if &**bytes == b"injected page failure")
                );
                failing.assert_closed();
                drop(report);
                for cancel in [false, true] {
                    let input = provider();
                    let control = Control::default();
                    let mut sink = RecordingSink {
                        fail_after: (!cancel).then_some(1),
                        cancel: cancel.then(|| control.cancellation.clone()),
                        ..RecordingSink::default()
                    };
                    let report = compiled.execute_reported(
                        &input,
                        QueryRequest::Range {
                            start_ms: 1000,
                            end_ms: 2000,
                            step_ms: 1000,
                        },
                        &control,
                        &mut sink,
                    );
                    if cancel {
                        assert!(matches!(
                            &report.result,
                            Err(ExecutionError::Evaluation(EvaluationError::Interrupted(
                                Interrupted::Cancelled
                            )))
                        ));
                    } else {
                        assert!(
                            matches!(&report.result, Err(ExecutionError::Sink(bytes)) if &**bytes == b"sink failure")
                        );
                        report.assert_retained_callback_error_memory();
                    }
                    assert!(sink.begun && sink.aborted && !sink.committed);
                    input.assert_closed();
                }
                drop(compiled);
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}

#[test]
fn histogram_group_contributors_keep_cold_and_selected_failures() {
    let provider = |page| {
        let mut input = FixtureProvider::new(1, page, 8);
        for (index, series) in input.series.iter_mut().enumerate() {
            series.labels = vec![
                (b"__name__".to_vec(), b"counter_total".to_vec()),
                (b"instance".to_vec(), (index / 4).to_string().into_bytes()),
                (
                    b"le".to_vec(),
                    if index % 4 < 2 {
                        b"1".as_slice()
                    } else {
                        b"+Inf".as_slice()
                    }
                    .to_vec(),
                ),
                (b"member".to_vec(), (index % 2).to_string().into_bytes()),
            ];
            series.source.counters = Default::default();
        }
        input
    };
    let child = "sum by(instance,le)(counter_total)";
    for (expression, outputs) in [
        (format!("histogram_quantile(.5,{child})"), 2),
        (format!("histogram_fraction(.25,.75,{child})"), 2),
        (format!("histogram_quantiles({child},\"q\",.25,.75)"), 4),
    ] {
        for page in [1, 17, 1024] {
            for delayed in [false, true] {
                let engine = Engine::default();
                let control = Control::default();
                let mut settings = EngineOptions {
                    delayed_name_removal: delayed,
                    ..EngineOptions::default()
                };
                settings.parser.experimental_functions = true;
                let compiled = engine
                    .compile(expression.as_bytes(), settings, &control)
                    .unwrap();
                let healthy = provider(page);
                let request = QueryRequest::Instant { time_ms: 1000 };
                let (answer, _) = compiled.collect(&healthy, request, &control).unwrap();
                assert_eq!(answer.series.len(), outputs);
                for series in &answer.series {
                    let expected = series
                        .labels
                        .0
                        .iter()
                        .find(|label| &*label.name == b"q")
                        .map_or(0.5, |label| {
                            std::str::from_utf8(&label.value)
                                .unwrap()
                                .parse::<f64>()
                                .unwrap()
                        });
                    assert_eq!(series.points.len(), 1);
                    assert_eq!(series.points[0].time_ms, 1000);
                    assert_eq!(float_bits(&series.points[0]), expected.to_bits());
                }
                drop(answer);
                healthy.assert_closed();
                let mut failing = provider(page);
                failing.series[7].source.fail_page = Some(0);
                let report = compiled.collect_reported(&failing, request, &control);
                assert!(
                    matches!(&report.result, Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(bytes)))) if &**bytes == b"injected page failure")
                );
                failing.assert_closed();
                drop(report);
                for cancel in [false, true] {
                    let input = provider(page);
                    let execution = Control::default();
                    let mut sink = RecordingSink {
                        fail_after: (!cancel).then_some(1),
                        cancel: cancel.then(|| execution.cancellation.clone()),
                        ..RecordingSink::default()
                    };
                    let report = compiled.execute_reported(
                        &input,
                        QueryRequest::Instant { time_ms: 1000 },
                        &execution,
                        &mut sink,
                    );
                    if cancel {
                        assert!(matches!(
                            &report.result,
                            Err(ExecutionError::Evaluation(EvaluationError::Interrupted(
                                Interrupted::Cancelled
                            )))
                        ));
                    } else {
                        assert!(
                            matches!(&report.result, Err(ExecutionError::Sink(bytes)) if &**bytes == b"sink failure")
                        );
                        report.assert_retained_callback_error_memory();
                    }
                    assert!(sink.begun && sink.aborted && !sink.committed);
                    input.assert_closed();
                }
                drop(compiled);
                engine.accounting.snapshot().assert_memory_released();
            }
        }
    }
}
