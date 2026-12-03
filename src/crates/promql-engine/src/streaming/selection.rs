// SPDX-License-Identifier: GPL-3.0-or-later
//! A stored selector and its pointwise consumers on one prepared clock.

use super::*;
use crate::{
    pointwise::PointwiseFunction,
    query_scopes::Traversal,
    result::OwnedValue,
    statistics::ValueParts,
    storage::LabelsRef,
    streaming::selector::{
        SelectorPoint, SelectorSchedule, SelectorValue, open_clock_member, scan_projected,
    },
};

pub(in crate::execution) struct SelectionPlan {
    selector: NodeId,
    schedule: SelectorSchedule,
    invariant_output: Option<Grid>,
    offset_ms: i64,
    clock_values: bool,
    labels: LabelProjection,
    statistics_only: bool,
    maps: AccountedVec<Map>,
}

struct SelectionOutput<'a, S> {
    plan: &'a SelectionPlan,
    progress: PrimaryProgress<'a>,
    control: &'a Control,
    account: &'a QueryAccounting,
    sink: &'a mut S,
    map_failure: Option<MapFailure>,
    tick: Option<ProductiveTick>,
}

struct MapFailure {
    order: (usize, i64, usize),
    error: ExecutionError,
}

// The map owns a complete vector at this tick. Delayed cleanup owns the final output.
struct ProductiveTick {
    before_output: Option<LabelProjection>,
    during_output: bool,
    delayed: bool,
    values: AccountedVec<(usize, OwnedValue)>,
    floats: OwnedSamples,
}

impl<S: OutputSink> SelectionOutput<'_, S> {
    fn emit(
        &mut self,
        ordinal: usize,
        labels: LabelsRef<'_>,
        lookup_ms: i64,
        sample: SelectorPoint<'_>,
        units: u64,
    ) -> Result<(), ExecutionError> {
        self.progress.add(units);
        let time_ms = lookup_ms + self.plan.offset_ms;
        let Some(value) = self.plan.map(
            sample,
            time_ms,
            ordinal,
            &mut self.map_failure,
            self.control,
            self.account,
        )?
        else {
            return Ok(());
        };
        if let Some(tick) = &mut self.tick {
            let value = match value {
                SelectorValue::Borrowed(value) => OwnedValue::from_sample_checked(
                    value,
                    self.control,
                    self.account,
                    MemoryKind::Workspace,
                )?,
                SelectorValue::Owned(value) => value.value,
            };
            if matches!(value, OwnedValue::Float(_)) {
                tick.floats.add(1);
            }
            tick.values.push((ordinal, value));
            return Ok(());
        }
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

    fn finish<Q: QueryProvider>(self, catalog: &Catalog<'_, Q>) -> Result<(), ExecutionError> {
        if let Some(failure) = self.map_failure {
            return Err(failure.error);
        }
        let Some(mut tick) = self.tick else {
            return Ok(());
        };
        let (control, account) = (self.control, self.account);
        let selector = self.plan.selector;
        if let Some(projection) = tick.before_output {
            let mut seen = crate::evaluator::UniqueKinds::new(account);
            for &(ordinal, _) in &tick.values {
                control.check()?;
                let key = catalog
                    .with_series(selector, ordinal, |series| {
                        projected_hash(series, projection, control, account)
                    })
                    .expect("expanded selector series")?;
                seen.insert((key, 1), account, control)?;
            }
        }
        let mut cleaned = tick
            .during_output
            .then(|| crate::evaluator::UniqueKinds::new(account));
        let first = self.plan.schedule.start_ms + self.plan.offset_ms;
        let grid = self.plan.invariant_output.unwrap_or(Grid {
            start_ms: first,
            end_ms: first,
            interval_ms: self.plan.schedule.step_ms,
        });
        if self.plan.invariant_output.is_some() {
            let copies = grid.steps().expect("activated output grid");
            account.queryable_samples(crate::statistics::repeated_units(
                self.progress.units(),
                copies,
                account,
            ));
        }
        for (position, (ordinal, value)) in tick.values.into_iter().enumerate() {
            control.check()?;
            catalog
                .with_series(selector, ordinal, |series| {
                    let (_, labels) = projected_labels(series, self.plan.labels, control, account)?;
                    if let Some(seen) = &mut cleaned {
                        let key = crate::label_hash::full_views(
                            labels.iter().copied(),
                            control,
                            account,
                        )?;
                        seen.insert((key, 1), account, control)?;
                    }
                    let id = if tick.delayed { position } else { ordinal };
                    let mut clock = Traversal::new(grid, true);
                    while let Some((time_ms, _)) = clock.current() {
                        control.check()?;
                        scheduled_output::emit_point(
                            self.sink,
                            id,
                            &labels,
                            SampleRef {
                                time_ms,
                                start_time_ms: 0,
                                value: value.as_ref(),
                            },
                            control,
                            account,
                        )?;
                        account.output(1);
                        clock.advance();
                    }
                    Ok::<(), ExecutionError>(())
                })
                .expect("expanded selector series")?;
            if matches!(value, OwnedValue::Float(_)) {
                tick.floats.resize(tick.floats.units() - 1);
            }
        }
        Ok(())
    }
}

#[derive(Clone, Copy)]
enum Map {
    Negate,
    Function(PointwiseFunction),
}

impl Map {
    fn apply<'a>(
        self,
        value: SelectorValue<'a>,
        time_ms: i64,
        start_time_ms: i64,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Option<SelectorValue<'a>>, ExecutionError> {
        match self {
            Self::Negate => value.negate(control, account).map(Some),
            Self::Function(function) => {
                let argument = SampleRef {
                    time_ms,
                    start_time_ms,
                    value: value.as_ref(),
                };
                Ok(function
                    .apply(argument, account, control)?
                    .map(|number| SelectorValue::float(number, account)))
            }
        }
    }
}

impl SelectorValue<'_> {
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
        if !grid.forward_without_wrap()
            || grid
                .end_ms
                .checked_sub(grid.start_ms)
                .is_none_or(|span| span < 0)
        {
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
                    let fixed = prepared.timestamp(node, &selector.modifiers).is_some();
                    if selector.anchored
                        || selector.smoothed
                        || (!fixed && selector.modifiers.start_or_end.is_some())
                        || selector.modifiers.original_offset_expression.is_some()
                    {
                        return Ok(None);
                    }
                    let lookup = if fixed {
                        let source = Grid::from(prepared.scope_header(node, header));
                        if !prepared.flags().invariants[expression.root.0]
                            || source.start_ms != source.end_ms
                            || !grid.steps().is_ok_and(|steps| steps > 0)
                            || selector.modifiers.original_offset % 1_000_000 != 0
                            || maps.iter().any(|map| {
                                matches!(
                                    map,
                                    Map::Function(
                                        PointwiseFunction::Timestamp
                                            | PointwiseFunction::StartTimestamp { .. }
                                    )
                                )
                            })
                            || !crate::evaluator::supports_selector_schedule(
                                node,
                                selector,
                                prepared,
                                false,
                                lookback_ms,
                                source,
                            )
                        {
                            return Ok(None);
                        }
                        source
                    } else {
                        grid
                    };
                    let offset_ms =
                        prepared.adjusted_offset(node, &selector.modifiers, lookup.start_ms)
                            / 1_000_000;
                    let Some(start_ms) = lookup.start_ms.checked_sub(offset_ms) else {
                        return Ok(None);
                    };
                    let last =
                        lookup.end_ms - (lookup.end_ms - lookup.start_ms) % lookup.interval_ms;
                    let Some(end_ms) = last.checked_sub(offset_ms) else {
                        return Ok(None);
                    };
                    if start_ms.checked_sub(lookback_ms).is_none() {
                        return Ok(None);
                    }
                    let labels = if maps.is_empty() {
                        LabelProjection::All
                    } else if query.options.delayed_name_removal
                        || maps.iter().any(|map| match map {
                            Map::Negate => true,
                            Map::Function(f) => f.drops_metadata(),
                        })
                    {
                        LabelProjection::DropReserved
                    } else {
                        LabelProjection::DropName
                    };
                    return Ok(Some(Self {
                        selector: node,
                        schedule: SelectorSchedule {
                            start_ms,
                            end_ms,
                            step_ms: lookup.interval_ms,
                            lookback_ms,
                        },
                        invariant_output: fixed.then_some(grid),
                        offset_ms,
                        clock_values: query.timestamp_selectors[node.0],
                        labels,
                        statistics_only: selector.skip_histogram_buckets,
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
                            let Some(mut function) = PointwiseFunction::parse(name) else {
                                return Ok(None);
                            };
                            if let PointwiseFunction::Float(_, values) = &mut function {
                                if parameters.len() > values.len() {
                                    return Ok(None);
                                }
                                for (&parameter, value) in parameters.iter().zip(values) {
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
                            }
                            function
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
        let tick = self.productive_tick(query, prepared, catalog, control, account)?;
        let _inner = account.phase(crate::statistics::Phase::Inner);
        let mut output = SelectionOutput {
            plan: self,
            progress: PrimaryProgress::new(account, 0, self.invariant_output.is_none()),
            control,
            account,
            sink,
            map_failure: None,
            tick,
        };
        if self.clock_values {
            self.run_clocks(catalog, scope.data_bounds, &mut output)?;
            return output.finish(catalog);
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
                    // Staged values project their labels at publication.
                    let labels = if output.tick.is_some() {
                        AccountedVec::new(account, MemoryKind::Workspace)
                    } else {
                        projected_labels(series, self.labels, control, account)?.1
                    };
                    let input = crate::streaming::open_cursor(series, bounds, control, account)?;
                    scan_projected(
                        input,
                        schedule,
                        span,
                        self.statistics_only,
                        control,
                        account,
                        |time, sample, units| output.emit(ordinal, &labels, time, sample, units),
                    )
                })
                .expect("expanded selector series")?;
        }
        output.finish(catalog)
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
                let (_, labels) = projected_labels(series, self.labels, control, account)?;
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
                        output.emit(*ordinal, labels, time_ms, point.into(), units)
                    })?;
                }
                clock.advance();
            }
            Ok(())
        })
    }

    fn map<'a>(
        &self,
        sample: SelectorPoint<'a>,
        time_ms: i64,
        ordinal: usize,
        failure: &mut Option<MapFailure>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Option<SelectorValue<'a>>, ExecutionError> {
        let mut source_ms = if self.clock_values {
            sample.time_ms
        } else {
            time_ms
        };
        let mut start_time_ms = sample.start_time_ms;
        let mut value = sample.value;
        for (depth, map) in self.maps.iter().rev().enumerate() {
            control.check()?;
            account.work(1);
            // Each map's input is evaluated before the map. Errors within it follow tick and roster order.
            let order = (depth, time_ms, ordinal);
            if failure
                .as_ref()
                .is_some_and(|earlier| earlier.order <= order)
            {
                return Ok(None);
            }
            value = match map.apply(value, source_ms, start_time_ms, control, account) {
                Ok(Some(value)) => value,
                Ok(None) => return Ok(None),
                Err(
                    error @ ExecutionError::Evaluation(
                        EvaluationError::Runtime(_)
                        | EvaluationError::WrappedRuntime(_)
                        | EvaluationError::Storage(StorageError::Runtime { .. }),
                    ),
                ) => {
                    *failure = Some(MapFailure { order, error });
                    return Ok(None);
                }
                Err(error) => return Err(error),
            };
            source_ms = time_ms;
            start_time_ms = 0;
        }
        Ok(Some(value))
    }

    fn productive_tick<Q: QueryProvider>(
        &self,
        query: &CompiledQuery,
        prepared: &Prepared<'_>,
        catalog: &Catalog<'_, Q>,
        control: &Control,
        account: &QueryAccounting,
    ) -> Result<Option<ProductiveTick>, ExecutionError> {
        let delayed = query.options.delayed_name_removal;
        let fixed = self.invariant_output.is_some();
        let output_collision = (fixed || self.labels != LabelProjection::All || delayed)
            && projected_keys_collide(catalog, self.selector, self.labels, control, account)?;
        let header = prepared.evaluator_header();
        // rangeEval checks the original hash before delayed cleanup on an uncollapsed clock.
        let raw_collision = !fixed
            && delayed
            && !self.maps.is_empty()
            && header.start_ms != header.end_ms
            && projected_keys_collide(
                catalog,
                self.selector,
                LabelProjection::All,
                control,
                account,
            )?;
        if !output_collision && !raw_collision && !fixed {
            return Ok(None);
        }
        // A histogram map may drop only the name before an outer map drops all reserved labels.
        let inner_collision = fixed
            && !delayed
            && self.labels == LabelProjection::DropReserved
            && matches!(self.maps.last(), Some(Map::Function(f)) if !f.drops_metadata())
            && projected_keys_collide(
                catalog,
                self.selector,
                LabelProjection::DropName,
                control,
                account,
            )?;
        if inner_collision
            || (output_collision || raw_collision)
                && (fixed
                    || self.schedule.start_ms != self.schedule.end_ms
                    || !matches!(&*self.maps, [Map::Function(_)]))
        {
            return Err(EvaluationError::Unsupported(
                "streaming selector output keys require a productive merger",
            )
            .into());
        }
        let before_output = if delayed {
            raw_collision.then_some(LabelProjection::All)
        } else {
            output_collision.then_some(self.labels)
        };
        Ok(Some(ProductiveTick {
            before_output,
            during_output: delayed && output_collision,
            delayed,
            values: AccountedVec::new(account, MemoryKind::Workspace),
            floats: OwnedSamples::new(account, 0),
        }))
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
    fn a_fixed_value_map_reads_each_member_once_and_uses_the_request_output_clock() {
        let control = Control::default();
        let query = Engine::default()
            .compile(
                b"abs(counter_total @ 2 offset 500ms)",
                EngineOptions::default(),
                &control,
            )
            .unwrap();
        let request = QueryRequest::Range {
            start_ms: 6000,
            end_ms: 8399,
            step_ms: 750,
        };
        let provider = FixtureProvider::new(8, 1, 2);
        let mut sink = Sink::default();
        let report = query.execute_streaming_reported(&provider, request, &control, &mut sink);
        report.result.unwrap();
        assert!(sink.committed);
        let row = [6000, 6750, 7500, 8250].map(|t| (t, 1.0_f64.to_bits()));
        assert_eq!(sink.points, row.repeat(2));
        let samples = report.observations.statistics.samples;
        assert_eq!(
            (samples.samples_read, samples.total_queryable_samples),
            (2, 8)
        );
        assert_eq!(
            provider.series[0]
                .source
                .counters
                .opened
                .load(Ordering::Relaxed),
            2
        );
        provider.assert_closed();
        report.observations.assert_memory_released();
    }

    #[test]
    fn a_fixed_request_boundary_uses_the_requested_time_even_between_output_ticks() {
        fn sample(i: usize) -> Sample {
            Sample {
                time_ms: [1000, 2000, 3000, 4000, 4250][i],
                ..counter(i)
            }
        }
        let control = Control::default();
        let engine = Engine::default();
        let request = QueryRequest::Range {
            start_ms: 1000,
            end_ms: 4250,
            step_ms: 1000,
        };
        for (reference, expected) in [
            ("start()", 1.0_f64),
            ("end()", 5.0),
            ("end() offset 250ms", 4.0),
        ] {
            let query = engine
                .compile(
                    format!("abs(counter_total @ {reference})").as_bytes(),
                    EngineOptions::default(),
                    &control,
                )
                .unwrap();
            let mut provider = FixtureProvider::new(5, 1, 1);
            provider.series[0].source.sample = sample;
            let mut sink = Sink::default();
            let report = query.execute_streaming_reported(&provider, request, &control, &mut sink);
            report.result.unwrap();
            assert_eq!(
                sink.points,
                [1000, 2000, 3000, 4000].map(|t| (t, expected.to_bits()))
            );
            assert_eq!(
                report
                    .observations
                    .statistics
                    .samples
                    .total_queryable_samples,
                4
            );
            assert_eq!(
                provider.series[0]
                    .source
                    .counters
                    .opened
                    .load(Ordering::Relaxed),
                1
            );
            provider.assert_closed();
            report.observations.assert_memory_released();
        }
    }

    #[test]
    fn a_fixed_histogram_has_the_same_retained_cost_for_four_and_four_hundred_ticks() {
        use crate::histogram::{FloatHistogram, Span};
        use crate::value::SampleValue;
        fn histogram(i: usize) -> Sample {
            Sample {
                value: SampleValue::FloatHistogram(FloatHistogram {
                    schema: 0,
                    count: 6.0,
                    sum: 9.0,
                    positive_spans: Some(
                        vec![Span {
                            offset: 0,
                            length: 3,
                        }]
                        .into(),
                    ),
                    positive_buckets: Some(vec![1.0, 2.0, 3.0].into()),
                    ..Default::default()
                }),
                ..counter(i)
            }
        }
        struct HistogramSink(i64);
        impl OutputSink for HistogramSink {
            fn begin(&mut self, _: OutputHeader) -> Result<(), AccountedVec<u8>> {
                Ok(())
            }
            fn chunk(&mut self, chunk: OutputChunk<'_>) -> Result<(), AccountedVec<u8>> {
                if let OutputChunk::Series { labels, points, .. } = chunk {
                    assert!(labels.iter().any(|label| label.name == b"__name__"));
                    for point in points {
                        assert_eq!(point.time_ms, 9000 + self.0 * 1000);
                        let SampleValueRef::FloatHistogram(h) = point.value else {
                            panic!("expected histogram")
                        };
                        assert_eq!(h.positive_buckets, Some(&[1.0, 2.0, 3.0][..]));
                        self.0 += 1;
                    }
                }
                Ok(())
            }
            fn commit(&mut self, _: &QueryObservations) -> Result<(), AccountedVec<u8>> {
                Ok(())
            }
            fn abort(&mut self) {
                panic!("fixed histogram aborted")
            }
        }
        let control = Control::default();
        let query = Engine::default()
            .compile(b"counter_total @ 1", EngineOptions::default(), &control)
            .unwrap();
        let peaks = [4, 400].map(|ticks| {
            let mut provider = FixtureProvider::new(1, 1, 1);
            provider.series[0].source.sample = histogram;
            // The chosen sample is exact. A fault on the following page must remain unreachable.
            provider.series[0].source.fail_page = Some(1);
            let mut sink = HistogramSink(0);
            let request = QueryRequest::Range {
                start_ms: 9000,
                end_ms: 9000 + (ticks - 1) * 1000,
                step_ms: 1000,
            };
            let report = query.execute_streaming_reported(&provider, request, &control, &mut sink);
            report.result.unwrap();
            assert_eq!(sink.0, ticks);
            let samples = report.observations.statistics.samples;
            assert_eq!(samples.samples_read, 13);
            assert_eq!(samples.total_queryable_samples, 13 * ticks as u64);
            assert_eq!(report.observations.samples_fetched, 1);
            provider.assert_closed();
            report.observations.assert_memory_released();
            (
                samples.peak_samples,
                report.observations.memory[MemoryKind::Workspace as usize].peak,
            )
        });
        assert_eq!(peaks[0], peaks[1]);
    }

    #[test]
    fn a_single_map_only_checks_productive_label_hashes_at_their_owner() {
        let control = Control::default();
        let engine = Engine::default();
        let [first, second] = crate::test_storage::FULL_LABEL_HASH_COLLISION_VALUES;
        let requests = [
            QueryRequest::Instant { time_ms: 1000 },
            QueryRequest::Range {
                start_ms: 1000,
                end_ms: 1000,
                step_ms: 1000,
            },
            QueryRequest::Range {
                start_ms: 1000,
                end_ms: 1001,
                step_ms: 1000,
            },
        ];
        for delayed in [false, true] {
            let query = engine
                .compile(
                    b"abs({__name__=~\"a|b\"})",
                    EngineOptions {
                        delayed_name_removal: delayed,
                        ..Default::default()
                    },
                    &control,
                )
                .unwrap();
            for request in requests {
                for identical_input in [false, true] {
                    let mut provider = FixtureProvider::new(1, 1, 2);
                    for (i, row) in provider.series.iter_mut().enumerate() {
                        let (name, label) = if i == 0 || identical_input {
                            (b"a", first)
                        } else {
                            (b"b", second)
                        };
                        row.labels = vec![
                            (b"__name__".to_vec(), name.to_vec()),
                            (b"a".to_vec(), label.to_vec()),
                        ];
                    }
                    let mut sink = Sink::default();
                    let report =
                        query.execute_streaming_reported(&provider, request, &control, &mut sink);
                    assert!(matches!(
                        report.result,
                        Err(ExecutionError::Evaluation(EvaluationError::Invalid(
                            "vector cannot contain metrics with the same labelset"
                        )))
                    ));
                    let uncollapsed = matches!(request, QueryRequest::Range { start_ms, end_ms, .. } if start_ms != end_ms);
                    assert_eq!(
                        sink.points.len(),
                        usize::from(delayed && !(uncollapsed && identical_input))
                    );
                    assert!(sink.aborted && !sink.committed);

                    // The second label hash still collides when its sample is stale.
                    provider.series[1].source.sample = |i| Sample {
                        value: crate::value::SampleValue::Float(f64::from_bits(
                            crate::value::STALE_NAN_BITS,
                        )),
                        ..counter(i)
                    };
                    let mut sink = Sink::default();
                    let report =
                        query.execute_streaming_reported(&provider, request, &control, &mut sink);
                    report.result.unwrap();
                    assert_eq!(sink.points, [(1000, 1.0_f64.to_bits())]);
                    assert!(sink.committed && !sink.aborted);
                    provider.assert_closed();
                }
            }
        }
    }

    #[test]
    fn a_late_provider_failure_precedes_a_productive_map_collision() {
        let control = Control::default();
        for delayed in [false, true] {
            let query = Engine::default()
                .compile(
                    b"timestamp(counter_total)",
                    EngineOptions {
                        delayed_name_removal: delayed,
                        ..Default::default()
                    },
                    &control,
                )
                .unwrap();
            let mut provider = FixtureProvider::new(1, 1, 3);
            provider.series[1].labels = provider.series[0].labels.clone();
            provider.series[2].source.fail_page = Some(0);
            let mut sink = Sink::default();
            let report = query.execute_streaming_reported(
                &provider,
                QueryRequest::Instant { time_ms: 1000 },
                &control,
                &mut sink,
            );
            assert!(matches!(
                report.result,
                Err(ExecutionError::Evaluation(EvaluationError::Storage(
                    StorageError::Provider(_)
                )))
            ));
            assert!(sink.aborted && sink.points.is_empty());
            provider.assert_closed();
            report.assert_retained_callback_error_memory();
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

    #[test]
    fn a_sparse_value_selector_seeks_only_when_the_borrowed_page_ends_before_its_target() {
        use std::sync::atomic::AtomicUsize;
        static SEEKS: AtomicUsize = AtomicUsize::new(0);
        fn sample(i: usize) -> Sample {
            Sample {
                time_ms: [1000, 2000, 4000, 5000][i],
                ..counter(i)
            }
        }
        fn seek(time: i64) -> usize {
            assert_eq!(time, 4500);
            SEEKS.fetch_add(1, Ordering::Relaxed);
            3
        }
        let control = Control::default();
        let query = Engine::default()
            .compile(
                b"abs(counter_total)",
                EngineOptions {
                    lookback_ms: 500,
                    ..Default::default()
                },
                &control,
            )
            .unwrap();
        for page_size in [1, 17, 1024] {
            let mut provider = FixtureProvider::new(4, page_size, 1);
            let source = &mut provider.series[0].source;
            source.sample = sample;
            source.seek_index = Some(seek);
            SEEKS.store(0, Ordering::Relaxed);
            let report = query.collect_streaming_reported(
                &provider,
                QueryRequest::Range {
                    start_ms: 1000,
                    end_ms: 5000,
                    step_ms: 4000,
                },
                &control,
            );
            let result = report.result.unwrap();
            let points = &result.series[0].points;
            assert_eq!(
                points.iter().map(|p| p.time_ms).collect::<Vec<_>>(),
                [1000, 5000]
            );
            assert_eq!(SEEKS.load(Ordering::Relaxed), usize::from(page_size == 1));
            provider.assert_closed();
        }
    }

    #[test]
    fn histogram_map_errors_follow_the_completed_input_and_the_evaluation_clock() {
        use crate::histogram::{CUSTOM_BUCKETS_SCHEMA, FloatHistogram, Span};
        use crate::value::SampleValue;
        fn histogram<const BAD_AT: usize, const INDEX: i32>(i: usize) -> Sample {
            Sample {
                time_ms: (i as i64 + 1) * 1000,
                start_time_ms: 0,
                value: SampleValue::FloatHistogram(FloatHistogram {
                    schema: CUSTOM_BUCKETS_SCHEMA,
                    count: 1.0,
                    sum: 1.0,
                    positive_spans: Some(
                        vec![Span {
                            offset: if i == BAD_AT { INDEX } else { 0 },
                            length: 1,
                        }]
                        .into(),
                    ),
                    positive_buckets: Some(vec![1.0].into()),
                    custom_values: Some(vec![1.0].into()),
                    ..Default::default()
                }),
            }
        }
        let control = Control::default();
        for expression in [
            "histogram_stdvar(counter_total)",
            "abs(histogram_stddev(counter_total))",
        ] {
            let query = Engine::default()
                .compile(expression.as_bytes(), EngineOptions::default(), &control)
                .unwrap();
            for failed_member in [None, Some(0), Some(1)] {
                let mut provider = FixtureProvider::new(3, 1, 2);
                // The first roster member fails arithmetic at 2s, the other at 1s.
                provider.series[0].source.sample = histogram::<1, 3>;
                provider.series[1].source.sample = histogram::<0, 2>;
                if let Some(i) = failed_member {
                    provider.series[i].source.fail_page = Some(2);
                }
                let report = query.collect_streaming_reported(
                    &provider,
                    QueryRequest::Range {
                        start_ms: 1000,
                        end_ms: 3000,
                        step_ms: 1000,
                    },
                    &control,
                );
                match (&report.result, failed_member) {
                    (
                        Err(ExecutionError::Evaluation(EvaluationError::Storage(
                            StorageError::Provider(message),
                        ))),
                        Some(_),
                    ) => assert_eq!(&**message, b"injected page failure"),
                    (Err(ExecutionError::Evaluation(EvaluationError::Runtime(message))), None) => {
                        assert_eq!(
                            &**message,
                            b"index 2 out of bounds for custom bounds of length 1"
                        )
                    }
                    other => panic!("unexpected histogram error priority: {other:?}"),
                }
                provider.assert_closed();
            }
        }
    }
}
