// SPDX-License-Identifier: GPL-3.0-or-later
//! Emit a stored matrix selector on the prepared instant clock.

use super::*;
use crate::{
    base::statistics::{add_units, weight},
    eval::matrix_reader::window_value,
    eval::series::{MatrixInterval, Read, open_matrix, read_matrix},
    functions::range::extended::ForwardRange,
    functions::range::float::{RateInput, RateKind, RateWindow},
    model::result::OwnedValue,
};

pub(in crate::eval::execution) struct MatrixPlan {
    root: NodeId,
    selector: NodeId,
    lower_ms: i64,
    end_ms: i64,
    extension: Option<ExtendedMatrix>,
}

#[derive(Clone, Copy)]
struct ExtendedMatrix {
    window: RateWindow,
    smoothed: bool,
}

impl MatrixPlan {
    pub(super) fn prepare(
        query: &CompiledQuery,
        prepared: &Prepared<'_>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Option<Self>, ExecutionError> {
        if query.value_type() != ValueType::Matrix || prepared.header.step_ms != 0 {
            return Ok(None);
        }
        let arena = &query.expression.arena;
        let root = arena.unparenthesized(query.expression.root, control, account)?;
        let Expr::Matrix {
            selector, range, ..
        } = arena[root].expression
        else {
            return Ok(None);
        };
        let Expr::Selector(source) = &arena[selector].expression else {
            unreachable!("typed matrix selector")
        };
        if source.skip_histogram_buckets {
            return Ok(None);
        }
        let tick = prepared.header.start_ms;
        let offset = prepared.adjusted_offset(selector, &source.modifiers, tick);
        let end_ms = tick.wrapping_sub(offset / 1_000_000);
        let range_ns = prepared.range(root, range);
        let width_ms = range_ns / 1_000_000;
        let lower_ms = end_ms.wrapping_sub(width_ms);
        let extension = if source.anchored || source.smoothed {
            let smoothed = source.smoothed && !source.anchored;
            let lookback_ms = prepared.lookback_ms(query.options.lookback_ms);
            // Raw matrix selection rounds the range and each lookback separately.
            let (Some(start), Some(end)) = (
                end_ms
                    .checked_sub(width_ms)
                    .and_then(|start| start.checked_sub(lookback_ms)),
                end_ms.checked_add(if smoothed { lookback_ms } else { 0 }),
            ) else {
                return Ok(None);
            };
            if range_ns < 0 || lookback_ms < 0 || end.checked_sub(start).is_none() {
                return Ok(None);
            }
            Some(ExtendedMatrix {
                smoothed,
                window: RateWindow {
                    start_ms: start,
                    end_ms: end,
                    range_ns,
                    start_timestamps: false,
                },
            })
        } else {
            None
        };
        Ok(Some(Self {
            root,
            selector,
            lower_ms,
            end_ms,
            extension,
        }))
    }

    #[allow(clippy::too_many_arguments)]
    pub(super) fn run<Q: QueryProvider, S: OutputSink>(
        &self,
        _query: &CompiledQuery,
        catalog: &Catalog<'_, Q>,
        scope: EvaluationScope<'_>,
        control: &Control,
        account: &QueryAccounting,
        sink: &mut S,
        annotations: &mut Annotations,
    ) -> Result<(), ExecutionError> {
        let prepared = scope.prepared;
        if prepared
            .activate(prepared.evaluator_header(), control, account)?
            .is_none()
        {
            return Ok(());
        }
        let _inner = account.phase(crate::base::statistics::Phase::Inner);
        let notes = match catalog.expand(self.selector, control, account) {
            Ok(notes) => notes,
            Err(error) => {
                *annotations = error.annotations.finish();
                return Err(error.error.into());
            }
        };
        let progress = PrimaryProgress::new(account, 0, true);
        let mut source_row = crate::eval::series::Row::new(control, account);
        source_row.begin()?;
        for ordinal in 0..catalog.len(self.selector) {
            catalog
                .with_series(
                    self.selector,
                    ordinal,
                    |series| -> Result<(), ExecutionError> {
                        control.check()?;
                        let labels = series.label_views_checked(account, control)?;
                        let mut statistics_pending = true;
                        let mut check_statistics = || -> Result<(), ExecutionError> {
                            if statistics_pending {
                                prepared.sample_statistics_time(
                                    self.root,
                                    prepared.header.start_ms,
                                    control,
                                    account,
                                )?;
                                statistics_pending = false;
                            }
                            Ok(())
                        };
                        if let Some(extension) = self.extension {
                            let units = extension.visit(
                                series,
                                self,
                                scope,
                                &mut source_row,
                                check_statistics,
                                |time, value| {
                                    emit_point(
                                        sink,
                                        ordinal,
                                        &labels,
                                        time,
                                        SampleValueRef::Float(value),
                                        control,
                                        account,
                                    )
                                },
                            )?;
                            progress.add(units);
                            return Ok(());
                        }
                        let mut units = 0;
                        read_matrix(
                            series,
                            scope.data_bounds,
                            self.lower_ms,
                            self.end_ms,
                            &source_row,
                            |sample| {
                                if sample.value.is_stale() {
                                    return Ok(());
                                }
                                let value = window_value(sample.value, sample.time_ms, self.end_ms);
                                let sample_units = weight(value);
                                add_units(&mut units, sample_units, account);
                                check_statistics()?;
                                emit_point(
                                    sink,
                                    ordinal,
                                    &labels,
                                    sample.time_ms,
                                    value,
                                    control,
                                    account,
                                )
                            },
                        )?;
                        progress.add(units);
                        check_statistics()?;
                        Ok(())
                    },
                )
                .expect("expanded matrix series")?;
        }
        source_row.end();
        *annotations = notes.finish();
        Ok(())
    }
}

impl ExtendedMatrix {
    #[allow(clippy::too_many_arguments)]
    fn visit(
        self,
        series: &impl Series,
        plan: &MatrixPlan,
        scope: EvaluationScope<'_>,
        row: &mut crate::eval::series::Row,
        mut check_statistics: impl FnMut() -> Result<(), ExecutionError>,
        mut emit: impl FnMut(i64, f64) -> Result<(), ExecutionError>,
    ) -> Result<u64, ExecutionError> {
        let control = row.control;
        let account = row.account;
        let input = RateInput {
            window: self.window,
            range_start_ms: plan.lower_ms,
            range_end_ms: plan.end_ms,
            data_bounds: Some(scope.data_bounds),
        };
        let interval = MatrixInterval::new(self.window.start_ms, self.window.end_ms);
        let Some(mut reader) = open_matrix(series, scope.data_bounds, interval, control, account)?
        else {
            check_statistics()?;
            return Ok(0);
        };
        // Raw matrices interpolate gauges and never apply counter corrections.
        let mut range = ForwardRange::new(input, RateKind::Delta, self.smoothed, account);
        reader.visit(Read::Forward, row, |sample| {
            if !sample.value.is_stale() {
                let value = window_value(sample.value, sample.time_ms, self.window.end_ms);
                row.samples_read(weight(value));
            }
            range.receive_matrix(sample);
            Ok(())
        })?;
        let output = range.matrix();
        let points = output.checked(self.smoothed, scope.prepared, control, account)?;
        check_statistics()?;
        let mut logical = 0;
        if let Some(points) = points {
            emit(plan.lower_ms, points.left)?;
            let expected = points.interior.end - points.interior.start;
            if expected > 0
                && reader.replay_floats_between(plan.lower_ms, plan.end_ms, row, &mut emit)?
                    != expected
            {
                return Err(StorageError::Invalid("provider replay changed sample count").into());
            }
            emit(plan.end_ms, points.right)?;
            logical = expected + 2;
        }
        reader.release(row)?;
        Ok(logical)
    }
}

fn emit_point(
    sink: &mut impl OutputSink,
    ordinal: usize,
    labels: crate::storage::LabelsRef<'_>,
    time_ms: i64,
    value: SampleValueRef<'_>,
    control: &Control,
    account: &QueryAccounting,
) -> Result<(), ExecutionError> {
    // Matrix points carry no source start time. Float histograms already have the wire kind.
    let converted = if let SampleValueRef::IntegerHistogram(_) = value {
        Some(OwnedValue::from_sample_checked(
            value,
            control,
            account,
            MemoryKind::Workspace,
        )?)
    } else {
        None
    };
    // A float occupies one by-value output slot while the collector can own its copy.
    let _float = crate::base::statistics::hold_float(account, value);
    emit_series_point(
        sink,
        ordinal,
        labels,
        SampleRef {
            time_ms,
            start_time_ms: 0,
            value: converted.as_ref().map_or(value, OwnedValue::as_ref),
        },
        control,
        account,
    )?;
    account.output(1);
    Ok(())
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::testing::samples::{IntegerHistogram, Sample, SampleValue};
    use crate::{
        histogram::{CUSTOM_BUCKETS_SCHEMA, FloatHistogram, Span},
        model::value::STALE_NAN_BITS,
        plan::time::{PreciseQueryRequest, Timestamp},
        testing::test_storage::FixtureProvider,
    };
    use std::sync::atomic::Ordering;

    fn instant(time_ms: i64) -> QueryRequest {
        QueryRequest::Instant { time_ms }
    }

    fn compile(source: &[u8]) -> CompiledQuery {
        Engine::default()
            .compile(source, EngineOptions::default(), &Control::default())
            .unwrap()
    }

    #[test]
    fn extended_matrix_brackets_enclose_the_original_interior_on_one_handle() {
        fn sample(index: usize) -> Sample {
            let (time_ms, value) = [(-1500, 10.0), (-500, 5.0), (500, 2.0), (1500, 4.0)][index];
            Sample {
                time_ms,
                start_time_ms: 0,
                value: SampleValue::Float(value),
            }
        }

        let engine = Engine::default();
        let control = Control::default();
        let mut settings = EngineOptions::default();
        settings.parser.extended_range_selectors = true;
        settings.lookback_ms = 1500;
        for (modifier, left, right, read) in [("anchored", 10.0, 5.0, 2), ("smoothed", 7.5, 3.5, 4)]
        {
            let query = engine
                .compile(
                    format!("counter_total[1s] {modifier}").as_bytes(),
                    settings,
                    &control,
                )
                .unwrap();
            let mut provider = FixtureProvider::new(4, 1, 1);
            provider.series[0].source.sample = sample;
            let report = query.collect_reported(&provider, instant(0), &control);
            let result = report.result.unwrap();
            let [row] = &result.series[..] else {
                panic!("expected one matrix series")
            };
            let expected: [(i64, f64); 3] = [(-1000, left), (-500, 5.0), (0, right)];
            assert_eq!(row.points.len(), expected.len());
            for (p, (time, value)) in row.points.iter().zip(expected) {
                assert_eq!(p.time_ms, time);
                assert!(matches!(p.value, OwnedValue::Float(v) if v.to_bits() == value.to_bits()));
            }
            let stats = report.observations.statistics.samples;
            assert_eq!(
                (stats.total_queryable_samples, stats.samples_read),
                (3, read)
            );
            assert_eq!(series_opens(&provider), 1);
            provider.assert_closed();
            drop((result, query));
            engine.accounting.snapshot().assert_memory_released();
        }
    }

    #[test]
    fn mixed_matrix_keeps_original_labels_timestamps_and_histogram_fields() {
        fn sample(index: usize) -> Sample {
            let span = Span {
                offset: 0,
                length: 2,
            };
            let time_ms = [1000, 1100, 1500, 2000, 2500, 2750, 3000][index];
            let value = match time_ms {
                1000 => SampleValue::Float(99.),
                1100 => SampleValue::Float(-0.),
                1500 => SampleValue::Float(f64::from_bits(STALE_NAN_BITS)),
                2000 => SampleValue::IntegerHistogram(IntegerHistogram {
                    count: 3,
                    positive_spans: Some(vec![span]),
                    positive_buckets: Some(vec![1, 1]),
                    ..Default::default()
                }),
                2500 | 3000 => SampleValue::FloatHistogram(FloatHistogram {
                    schema: CUSTOM_BUCKETS_SCHEMA,
                    zero_threshold: 0.125,
                    zero_count: 1.,
                    positive_spans: Some(vec![span].into()),
                    positive_buckets: Some(vec![1., 2.].into()),
                    negative_spans: Some(vec![span].into()),
                    negative_buckets: Some(vec![1., 1.].into()),
                    custom_values: Some(vec![0., 1.].into()),
                    ..Default::default()
                }),
                _ => SampleValue::Float(f64::from_bits(0xfff8_0000_0000_0035)),
            };
            Sample {
                time_ms,
                start_time_ms: 17,
                value,
            }
        }

        let query = compile(b"counter_total[2s]");
        for page in [1, 17, 1024] {
            let mut provider = FixtureProvider::new(7, page, 1);
            let series = &mut provider.series[0];
            series.source.sample = sample;
            series
                .labels
                .insert(1, (b"__type__".to_vec(), b"counter".to_vec()));
            series
                .labels
                .insert(2, (b"__unit__".to_vec(), b"seconds".to_vec()));

            let report = query.collect_reported(&provider, instant(3000), &Control::default());
            let result = report.result.unwrap();
            let [row] = &result.series[..] else {
                panic!("expected one matrix series")
            };
            assert_eq!(
                row.labels
                    .0
                    .iter()
                    .map(|label| (&*label.name, &*label.value))
                    .collect::<Vec<_>>(),
                [
                    (b"__name__".as_slice(), b"counter_total".as_slice()),
                    (b"__type__", b"counter"),
                    (b"__unit__", b"seconds"),
                    (b"instance", b"0"),
                    (b"job", b"worker")
                ]
            );
            assert_eq!(
                row.points
                    .iter()
                    .map(|point| point.time_ms)
                    .collect::<Vec<_>>(),
                [1100, 2000, 2500, 2750, 3000]
            );
            for (index, bits) in [(0, (-0.0f64).to_bits()), (3, 0xfff8_0000_0000_0035)] {
                assert!(
                    matches!(row.points[index].value, OwnedValue::Float(v) if v.to_bits() == bits)
                );
            }
            let OwnedValue::Histogram(integer) = &row.points[1].value else {
                panic!("expected converted integer histogram")
            };
            assert_eq!(integer.as_ref().positive_buckets, Some(&[1., 2.][..]));
            for (index, historical) in [(2, true), (4, false)] {
                let OwnedValue::Histogram(histogram) = &row.points[index].value else {
                    panic!("expected retained float histogram")
                };
                let histogram = histogram.as_ref();
                assert_eq!(histogram.schema, CUSTOM_BUCKETS_SCHEMA);
                assert_eq!(histogram.custom_values, Some(&[0., 1.][..]));
                assert_eq!(
                    histogram.negative_buckets,
                    (!historical).then_some(&[1., 1.][..])
                );
                assert_eq!(
                    histogram.zero_threshold,
                    if historical { 0. } else { 0.125 }
                );
                assert_eq!(histogram.zero_count, if historical { 0. } else { 1. });
            }
            let stats = report.observations.statistics.samples;
            assert_eq!(stats.samples_read, 42);
            assert_eq!(stats.total_queryable_samples, 42);
            // Reset sees the excluded 1000 ms value. The forward cursor then
            // delivers six positions, including the stale marker at 1500 ms.
            assert_eq!(report.observations.samples_fetched, 7);
            assert_eq!(report.observations.output_samples, 5);
            assert_eq!(series_opens(&provider), 1);
            provider.assert_closed();
        }
    }

    #[test]
    fn exact_endpoint_stops_the_cursor_and_missing_endpoint_requires_completion() {
        fn absent(index: usize) -> Sample {
            Sample {
                time_ms: [1000, 1500][index],
                start_time_ms: 0,
                value: SampleValue::Float(1.),
            }
        }
        fn present(index: usize) -> Sample {
            Sample {
                time_ms: [1000, 2000][index],
                ..absent(index)
            }
        }
        fn stale(index: usize) -> Sample {
            Sample {
                value: SampleValue::Float(if index == 0 {
                    1.
                } else {
                    f64::from_bits(STALE_NAN_BITS)
                }),
                ..present(index)
            }
        }
        let query = compile(b"counter_total[2s]");
        for page in [1, 17, 1024] {
            for (sample, points) in [
                (absent as fn(usize) -> Sample, None),
                (present, Some(2)),
                (stale, Some(1)),
            ] {
                let mut provider = FixtureProvider::new(2, page, 1);
                provider.series[0].source.sample = sample;
                provider.series[0].source.fail_position = Some(2usize.div_ceil(page));
                let account = EngineAccounting::default().query();
                let mut sink = Collector::new(&account);
                let report = query.execute_reported(
                    &provider,
                    instant(2000),
                    &Control::default(),
                    &mut sink,
                );
                let stats = report.observations.statistics.samples;
                assert_eq!(series_opens(&provider), 1);
                provider.assert_closed();
                if let Some(points) = points {
                    report.result.unwrap();
                    let result = sink.take().unwrap();
                    assert_eq!(result.series[0].points.len(), points);
                    assert_eq!(stats.samples_read, points as u64);
                    assert_eq!(stats.total_queryable_samples, points as u64);
                } else {
                    assert!(matches!(
                        report.result,
                        Err(ExecutionError::Evaluation(EvaluationError::Storage(StorageError::Provider(ref error))))
                            if &error[..] == b"injected page failure"
                    ));
                    assert!(sink.take().is_none());
                    assert_eq!(stats.samples_read, 2);
                    assert_eq!(stats.total_queryable_samples, 0);
                }
                account.snapshot().assert_memory_released();
            }
        }
    }

    #[test]
    fn an_empty_or_stale_matrix_has_no_output_rows() {
        let control = Control::default();
        for (source, count, opens) in [
            // A range below one millisecond selects no time, so the provider opens no cursor.
            (b"counter_total[0.0005]".as_slice(), 1, 0),
            (b"counter_total[2s]", 0, 1),
            (b"counter_total[2s]", 1, 1),
            (b"missing[2s]", 1, 0),
        ] {
            let query = compile(source);
            let mut provider = FixtureProvider::new(count, 1, 1);
            provider.series[0].source.sample = |_| Sample {
                time_ms: 2000,
                start_time_ms: 0,
                value: SampleValue::Float(f64::from_bits(STALE_NAN_BITS)),
            };
            let report = query.collect_reported(&provider, instant(2000), &control);
            assert!(report.result.unwrap().series.is_empty());
            let stats = report.observations.statistics.samples;
            assert_eq!(stats.samples_read, 0);
            assert_eq!(stats.total_queryable_samples, 0);
            assert_eq!(series_opens(&provider), opens);
            provider.assert_closed();
        }
    }

    #[test]
    fn precise_clock_and_boundary_queries_keep_source_times() {
        fn sample(index: usize) -> Sample {
            Sample {
                time_ms: index as i64 - 3,
                start_time_ms: 0,
                value: SampleValue::Float(index as f64),
            }
        }
        let control = Control::default();
        let mut provider = FixtureProvider::new(5, 1, 1);
        provider.series[0].source.sample = sample;
        let plain = compile(b"counter_total[3ms]");
        let fixed = compile(b"counter_total[3ms] @ start()");
        let precise = PreciseQueryRequest::Instant {
            time: Timestamp::from_unix_parts(-1, 999_999_999),
            lookback_ns: 300_000_000_000,
        };
        let precise_plain = plain.collect_precise_reported(&provider, precise, &control);
        let precise_fixed = fixed.collect_precise_reported(&provider, precise, &control);
        let wrapped = plain.collect_reported(&provider, instant(i64::MAX), &control);
        // The evaluator truncates negative submilliseconds toward zero, while storage uses
        // the statement's floor clock. The wrapped evaluator clock has no storage overlap.
        for (report, timestamps) in [
            (precise_plain, &[-2, -1][..]),
            (precise_fixed, &[-3, -2, -1][..]),
            (wrapped, &[][..]),
        ] {
            let result = report.result.unwrap();
            assert_eq!(
                result
                    .series
                    .iter()
                    .flat_map(|row| row.points.iter())
                    .map(|point| point.time_ms)
                    .collect::<Vec<_>>(),
                timestamps
            );
            assert_eq!(
                report.observations.statistics.samples.samples_read,
                timestamps.len() as u64
            );
        }
        provider.assert_closed();
    }

    fn series_opens(provider: &FixtureProvider) -> usize {
        provider.series[0]
            .source
            .counters
            .opened
            .load(Ordering::Relaxed)
    }
}
