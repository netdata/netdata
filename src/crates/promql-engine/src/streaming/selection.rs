// SPDX-License-Identifier: GPL-3.0-or-later
//! A stored selector and its pointwise consumers on one prepared clock.

use super::*;
use crate::{
    pointwise::PointwiseFunction,
    query_scopes::Traversal,
    result::OwnedValue,
    statistics::ValueParts,
    storage::LabelsRef,
    streaming::selector::{SelectorProjection, SelectorSchedule, open_clock_member, scan_series},
};

pub(in crate::execution) struct SelectionPlan {
    selector: NodeId,
    schedule: SelectorSchedule,
    offset_ms: i64,
    clock_values: bool,
    maps: AccountedVec<Map>,
}

struct SelectionOutput<'a, S> {
    plan: &'a SelectionPlan,
    progress: PrimaryProgress<'a>,
    control: &'a Control,
    account: &'a QueryAccounting,
    sink: &'a mut S,
}

impl<S: OutputSink> SelectionOutput<'_, S> {
    fn emit(
        &mut self,
        ordinal: usize,
        labels: LabelsRef<'_>,
        lookup_ms: i64,
        sample: SampleRef<'_>,
        units: u64,
    ) -> Result<(), ExecutionError> {
        self.progress.add(units);
        let time_ms = lookup_ms + self.plan.offset_ms;
        let Some(value) = self.plan.map(sample, time_ms, self.control, self.account)? else {
            return Ok(());
        };
        scheduled_output::emit_point(
            self.sink,
            ordinal,
            labels,
            SampleRef {
                time_ms,
                start_time_ms: 0,
                value: value.as_ref(),
            },
            self.control,
            self.account,
        )?;
        self.account.output(1);
        Ok(())
    }
}

#[derive(Clone, Copy)]
enum Map {
    Negate,
    Function(PointwiseFunction),
}

enum Value<'a> {
    Borrowed(SampleValueRef<'a>),
    Owned(ValueParts),
}

impl Value<'_> {
    fn as_ref(&self) -> SampleValueRef<'_> {
        match self {
            Self::Borrowed(value) => *value,
            Self::Owned(value) => value.value.as_ref(),
        }
    }

    fn negate(self, control: &Control, account: &QueryAccounting) -> Result<Self, ExecutionError> {
        if let SampleValueRef::Float(value) = self.as_ref() {
            return Ok(Self::float(crate::numerical::source_neg(value), account));
        }
        let value = match self {
            Self::Borrowed(value) => {
                OwnedValue::from_sample_checked(value, control, account, MemoryKind::Workspace)?
            }
            Self::Owned(value) => value.value,
        };
        let OwnedValue::Histogram(mut value) = value else {
            unreachable!("typed histogram negation");
        };
        value.normalize_copy_fields();
        value
            .mul_checked(-1.0, control, account)
            .map_err(EvaluationError::from)?;
        Ok(Self::Owned(ValueParts::new(
            OwnedValue::Histogram(value),
            account,
        )))
    }

    fn float(value: f64, account: &QueryAccounting) -> Self {
        Self::Owned(ValueParts::new(OwnedValue::Float(value), account))
    }
}

impl SelectionPlan {
    pub(super) fn prepare(
        query: &CompiledQuery,
        prepared: &Prepared<'_>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Option<Self>, ExecutionError> {
        if query.value_type() != ValueType::Vector {
            return Ok(None);
        }
        let header = prepared.evaluator_header();
        let grid = Grid::from(header);
        if !grid.forward_without_wrap() || grid.start_ms > grid.end_ms {
            return Ok(None);
        }
        let lookback_ms = prepared.lookback_ms(query.options.lookback_ms);
        if lookback_ms < 0 {
            return Ok(None);
        }
        let expression = &query.expression;
        let arena = &expression.arena;
        let mut node = expression.root;
        let mut maps = AccountedVec::new(account, MemoryKind::Workspace);
        loop {
            control.check()?;
            account.work(1);
            match &arena[node].expression {
                Expr::Selector(selector) => {
                    if selector.anchored
                        || selector.smoothed
                        || selector.skip_histogram_buckets
                        || selector.modifiers.timestamp.is_some()
                        || selector.modifiers.start_or_end.is_some()
                        || selector.modifiers.original_offset_expression.is_some()
                    {
                        return Ok(None);
                    }
                    let offset_ms =
                        prepared.adjusted_offset(node, &selector.modifiers, grid.start_ms)
                            / 1_000_000;
                    let Some(start_ms) = grid.start_ms.checked_sub(offset_ms) else {
                        return Ok(None);
                    };
                    let last = grid.end_ms - (grid.end_ms - grid.start_ms) % grid.interval_ms;
                    let Some(end_ms) = last.checked_sub(offset_ms) else {
                        return Ok(None);
                    };
                    if start_ms.checked_sub(lookback_ms).is_none() {
                        return Ok(None);
                    }
                    return Ok(Some(Self {
                        selector: node,
                        schedule: SelectorSchedule {
                            start_ms,
                            end_ms,
                            step_ms: grid.interval_ms,
                            lookback_ms,
                        },
                        offset_ms,
                        clock_values: query.timestamp_selectors[node.0],
                        maps,
                    }));
                }
                Expr::Paren(inner)
                | Expr::Unary {
                    operator: TokenKind::ADD,
                    expression: inner,
                } => {
                    node = *inner;
                }
                Expr::Unary {
                    operator: TokenKind::SUB,
                    expression: inner,
                } => {
                    maps.push(Map::Negate);
                    node = *inner;
                }
                Expr::Call {
                    function: Some(function),
                    arguments,
                } => {
                    let Some((&argument, parameters)) = arguments.split_first() else {
                        return Ok(None);
                    };
                    let argument = prepared
                        .preprocessing
                        .child(expression, node, argument, control, account)?;
                    let map = match function.name {
                        "timestamp" => PointwiseFunction::Timestamp,
                        "start_timestamp" => PointwiseFunction::StartTimestamp {
                            propagate: query.options.start_timestamps
                                && matches!(arena[argument].expression, Expr::Selector(_)),
                        },
                        name if function.arguments.first() == Some(&ValueType::Vector) => {
                            let Some(function) = FloatFunction::parse(name) else {
                                return Ok(None);
                            };
                            let mut values = FloatFunction::DEFAULT_PARAMETERS;
                            if parameters.len() > values.len() {
                                return Ok(None);
                            }
                            for (&parameter, value) in parameters.iter().zip(&mut values) {
                                let parameter = prepared
                                    .preprocessing
                                    .child(expression, node, parameter, control, account)?;
                                let Expr::Number { value: literal, .. } =
                                    arena[parameter].expression
                                else {
                                    return Ok(None);
                                };
                                *value = literal;
                            }
                            PointwiseFunction::Float(function, values)
                        }
                        _ => return Ok(None),
                    };
                    maps.push(Map::Function(map));
                    node = argument;
                }
                _ => return Ok(None),
            }
        }
    }

    #[allow(clippy::too_many_arguments)]
    pub(super) fn run<Q: QueryProvider, S: OutputSink>(
        &self,
        query: &CompiledQuery,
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
        let schedule = self.schedule;
        let mut width = schedule.lookback_ms.max(1);
        catalog
            .query()
            .set_forward_range(schedule.start_ms, schedule.step_ms, width);
        *annotations = match catalog.expand(self.selector, control, account) {
            Ok(notes) => notes.finish(),
            Err(error) => {
                *annotations = error.annotations.finish();
                return Err(error.error.into());
            }
        };
        let drops_labels = !self.maps.is_empty();
        if drops_labels || query.options.delayed_name_removal {
            self.check_output_keys(catalog, drops_labels, control, account)?;
        }
        let _inner = account.phase(crate::statistics::Phase::Inner);
        let mut output = SelectionOutput {
            plan: self,
            progress: PrimaryProgress::new(account, 0, true),
            control,
            account,
            sink,
        };
        if self.clock_values {
            return self.run_clocks(catalog, scope.data_bounds, &mut output);
        }
        for ordinal in 0..catalog.len(self.selector) {
            control.check()?;
            account.work(1);
            catalog
                .with_series(self.selector, ordinal, |series| {
                    let span = series.native_selector_span();
                    let bounds = span.read_bounds(scope.data_bounds, schedule.lookback_ms);
                    if bounds.start_ms > bounds.end_ms.min(schedule.end_ms) {
                        return Ok::<(), ExecutionError>(());
                    }
                    let scan_width = span.scan_width(schedule.lookback_ms).max(1);
                    if scan_width != width {
                        catalog.query().set_forward_range(
                            schedule.start_ms,
                            schedule.step_ms,
                            scan_width,
                        );
                        width = scan_width;
                    }
                    let (_, labels) = projected_labels(series, drops_labels, control, account)?;
                    scan_series(
                        series,
                        bounds,
                        schedule,
                        SelectorProjection::Value,
                        control,
                        account,
                        |time, sample, units| output.emit(ordinal, &labels, time, sample, units),
                    )
                })
                .expect("expanded selector series")?;
        }
        Ok(())
    }

    fn run_clocks<Q: QueryProvider, S: OutputSink>(
        &self,
        catalog: &Catalog<'_, Q>,
        data_bounds: TimeBounds,
        output: &mut SelectionOutput<'_, S>,
    ) -> Result<(), ExecutionError> {
        let schedule = self.schedule;
        let (control, account) = (output.control, output.account);
        catalog.with_roster(self.selector, |roster| {
            if roster.len() > 1 {
                // Native forward cursors share a delivery batch. Clock members need independent cursors.
                catalog.query().set_forward_range(0, 0, 0);
            }
            let mut members = AccountedVec::new(account, MemoryKind::Workspace);
            for (ordinal, descriptor) in roster.iter().enumerate() {
                control.check()?;
                account.work(1);
                let series = &descriptor.value;
                let span = series.native_selector_span();
                let bounds = span.read_bounds(data_bounds, schedule.lookback_ms);
                if bounds.start_ms > bounds.end_ms {
                    continue;
                }
                if roster.len() == 1 {
                    catalog.query().set_forward_range(
                        schedule.start_ms,
                        schedule.step_ms,
                        span.scan_width(schedule.lookback_ms).max(1),
                    );
                }
                let (_, labels) = projected_labels(series, true, control, account)?;
                let member = open_clock_member(series, bounds, schedule, control, account)?;
                members.push((ordinal, labels, member));
            }
            if members.is_empty() {
                return Ok(());
            }
            let grid = Grid {
                start_ms: schedule.start_ms,
                end_ms: schedule.end_ms,
                interval_ms: schedule.step_ms,
            };
            let mut clock = Traversal::new(grid, true);
            while let Some((tick, _)) = clock.current() {
                control.check()?;
                account.work(1);
                for (ordinal, labels, member) in &mut *members {
                    member.visit(tick, control, |time_ms, point, units| {
                        output.emit(*ordinal, labels, time_ms, point, units)
                    })?;
                }
                clock.advance();
            }
            Ok(())
        })
    }

    fn map<'a>(
        &self,
        sample: SampleRef<'a>,
        time_ms: i64,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Option<Value<'a>>, ExecutionError> {
        let mut value = Value::Borrowed(sample.value);
        let mut source_ms = if self.clock_values {
            sample.time_ms
        } else {
            time_ms
        };
        let mut start_time_ms = sample.start_time_ms;
        for map in self.maps.iter().rev() {
            control.check()?;
            account.work(1);
            value = match *map {
                Map::Negate => value.negate(control, account)?,
                Map::Function(function) => {
                    let argument = SampleRef {
                        time_ms: source_ms,
                        start_time_ms,
                        value: value.as_ref(),
                    };
                    let Some(value) = function.apply(argument, account, control)? else {
                        return Ok(None);
                    };
                    Value::float(value, account)
                }
            };
            source_ms = time_ms;
            start_time_ms = 0;
        }
        Ok(Some(value))
    }

    fn check_output_keys<Q: QueryProvider>(
        &self,
        catalog: &Catalog<'_, Q>,
        drops_labels: bool,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<(), ExecutionError> {
        let rows = catalog.len(self.selector);
        if rows < 2 {
            return Ok(());
        }
        let mut keys = AccountedVec::new(account, MemoryKind::Workspace);
        for index in 0..rows {
            let key = catalog
                .with_series(self.selector, index, |series| {
                    crate::label_hash::grouping_filtered(
                        (0..series.label_count()).map(|i| series.label(i)),
                        control,
                        account,
                        |label| Ok(!drops_labels || !crate::evaluator::metadata(label.name)),
                    )
                })
                .expect("expanded selector series")?;
            keys.push((key, index));
        }
        crate::evaluator_order::sort(&mut keys, control, account, Ord::cmp)?;
        // Metadata can reveal possible mergers but cannot determine productive overlap.
        for bucket in keys.chunk_by(|a, b| a.0 == b.0) {
            for (position, &(_, ordinal)) in bucket.iter().enumerate().skip(1) {
                for &(_, other) in &bucket[..position] {
                    let same = catalog
                        .with_series(self.selector, ordinal, |left| {
                            catalog
                                .with_series(self.selector, other, |right| {
                                    same_output_labels(left, right, drops_labels, control, account)
                                })
                                .expect("expanded selector series")
                        })
                        .expect("expanded selector series")?;
                    if same {
                        return Err(EvaluationError::Unsupported(
                            "streaming selector output keys require a productive merger",
                        )
                        .into());
                    }
                }
            }
        }
        Ok(())
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::{
        test_storage::{FixtureProvider, counter},
        value::Sample,
    };
    use std::sync::atomic::Ordering;

    #[derive(Default)]
    struct Sink {
        points: Vec<(i64, u64)>,
        committed: bool,
        aborted: bool,
    }

    impl OutputSink for Sink {
        fn begin(&mut self, _: OutputHeader) -> Result<(), AccountedVec<u8>> {
            Ok(())
        }

        fn chunk(&mut self, chunk: OutputChunk<'_>) -> Result<(), AccountedVec<u8>> {
            if let OutputChunk::Series { labels, points, .. } = chunk {
                assert!(labels.iter().all(|label| label.name != b"__name__"));
                for point in points {
                    let SampleValueRef::Float(value) = point.value else {
                        panic!("expected clock output");
                    };
                    self.points.push((point.time_ms, value.to_bits()));
                }
            }
            Ok(())
        }

        fn commit(&mut self, _: &QueryObservations) -> Result<(), AccountedVec<u8>> {
            self.committed = true;
            Ok(())
        }

        fn abort(&mut self) {
            self.aborted = true;
        }
    }

    #[test]
    fn a_late_selector_error_aborts_emitted_clock_values_after_releasing_the_cursor() {
        let control = Control::default();
        let engine = Engine::default();
        for (expression, first_value) in [
            ("timestamp(counter_total)", 1.0_f64),
            ("timestamp(abs(counter_total))", 1.5_f64),
        ] {
            let query = engine
                .compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let request = QueryRequest::Range {
                start_ms: 1500,
                end_ms: 4500,
                step_ms: 1000,
            };
            let mut provider = FixtureProvider::new(4, 1, 1);
            provider.series[0].source.fail_page = Some(2);
            let mut sink = Sink::default();
            let report = query.execute_streaming_reported(&provider, request, &control, &mut sink);
            assert!(matches!(
                report.result,
                Err(ExecutionError::Evaluation(EvaluationError::Storage(
                    StorageError::Provider(_)
                )))
            ));
            assert_eq!(sink.points, [(1500, first_value.to_bits())], "{expression}");
            assert!(!sink.committed);
            assert!(sink.aborted);
            assert_eq!(report.observations.output_samples, 1);
            assert_eq!(report.observations.statistics.samples.samples_read, 1);
            assert_eq!(
                provider.series[0]
                    .source
                    .counters
                    .opened
                    .load(Ordering::Relaxed),
                1
            );
            provider.assert_closed();
            report.assert_retained_callback_error_memory();
        }
    }

    #[test]
    fn direct_clocks_reach_earlier_member_faults_before_reading_later_ticks() {
        let control = Control::default();
        let query = Engine::default()
            .compile(
                b"timestamp(counter_total)",
                EngineOptions::default(),
                &control,
            )
            .unwrap();
        let request = QueryRequest::Range {
            start_ms: 1000,
            end_ms: 4000,
            step_ms: 1000,
        };
        let mut provider = FixtureProvider::new(4, 1, 2);
        for (row, fail_page) in provider.series.iter_mut().zip([3, 0]) {
            row.source.counters = Default::default();
            row.source.fail_page = Some(fail_page);
        }
        let mut sink = Sink::default();
        let report = query.execute_streaming_reported(&provider, request, &control, &mut sink);
        assert!(matches!(
            report.result,
            Err(ExecutionError::Evaluation(EvaluationError::Storage(
                StorageError::Provider(_)
            )))
        ));
        assert_eq!(sink.points, [(1000, 1.0f64.to_bits())]);
        assert!(!sink.committed);
        assert!(sink.aborted);
        assert_eq!(report.observations.samples_fetched, 1);
        for row in &provider.series {
            assert_eq!(row.source.counters.next_calls.load(Ordering::Relaxed), 1);
        }
        provider.assert_closed();
        report.assert_retained_callback_error_memory();
    }

    #[test]
    fn direct_clocks_reuse_sparse_predecessors_and_stop_after_the_final_hit() {
        fn sparse(index: usize) -> Sample {
            Sample {
                time_ms: [1000, 4000, 5000][index],
                ..counter(index)
            }
        }
        let control = Control::default();
        let query = Engine::default()
            .compile(
                b"timestamp(counter_total)",
                EngineOptions::default(),
                &control,
            )
            .unwrap();
        let request = QueryRequest::Range {
            start_ms: 1000,
            end_ms: 4000,
            step_ms: 1000,
        };
        let mut provider = FixtureProvider::new(3, 1, 2);
        for row in &mut provider.series {
            row.source.sample = sparse;
            row.source.fail_page = Some(3);
        }
        let mut sink = Sink::default();
        let report = query.execute_streaming_reported(&provider, request, &control, &mut sink);
        report.result.unwrap();
        assert!(sink.committed);
        assert!(!sink.aborted);
        let first = 1.0f64.to_bits();
        let last = 4.0f64.to_bits();
        assert_eq!(
            sink.points,
            [
                (1000, first),
                (1000, first),
                (2000, first),
                (2000, first),
                (3000, first),
                (3000, first),
                (4000, last),
                (4000, last),
            ]
        );
        let samples = report.observations.statistics.samples;
        assert_eq!(samples.samples_read, 4);
        assert_eq!(samples.total_queryable_samples, 8);
        // The clipped ordinary provider page supplies the lookahead and is read again at its own tick.
        assert_eq!(report.observations.samples_fetched, 6);
        provider.assert_closed();
        report.observations.assert_memory_released();
    }

    #[test]
    fn a_final_typed_hit_does_not_poll_the_provider_after_its_endpoint() {
        let control = Control::default();
        let engine = Engine::default();
        let request = QueryRequest::Range {
            start_ms: 1000,
            end_ms: 4000,
            step_ms: 1000,
        };
        for expression in [
            "counter_total",
            "abs(counter_total)",
            "timestamp(abs(counter_total))",
        ] {
            let query = engine
                .compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            let mut provider = FixtureProvider::new(4, 1, 1);
            provider.series[0].source.fail_page = Some(4);
            let report = query.collect_streaming_reported(&provider, request, &control);
            let result = report.result.unwrap();
            assert_eq!(result.series.len(), 1);
            assert_eq!(result.series[0].points.len(), 4);
            assert_eq!(report.observations.samples_fetched, 4);
            provider.assert_closed();
        }
    }
}
